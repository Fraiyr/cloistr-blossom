package gin

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	clerrors "git.aegis-hq.xyz/coldforge/cloistr-common/errors"
	"github.com/gin-gonic/gin"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/membudget"
)

// maxOpenUploads is how many unfinished uploads one key, and one address,
// may have at a time.
const maxOpenUploads = 3

var (
	openMu      sync.Mutex
	openPerKey  = map[string]int{}
	openPerAddr = map[string]int{}

	// Services exempt from the number (config uploads.*); set at start.
	unlimitedKeys     = map[string]bool{}
	unlimitedNetworks []netip.Prefix
)

// setUploadExemptions reads the services exempt from the number of
// unfinished uploads. A network that does not parse stops the start.
func setUploadExemptions(keys, networks []string) error {
	k := map[string]bool{}
	for _, key := range keys {
		k[strings.ToLower(strings.TrimSpace(key))] = true
	}
	var n []netip.Prefix
	for _, s := range networks {
		p, err := netip.ParsePrefix(strings.TrimSpace(s))
		if err != nil {
			return fmt.Errorf("uploads.unlimited_networks: %q: %w", s, err)
		}
		n = append(n, p.Masked())
	}
	openMu.Lock()
	unlimitedKeys, unlimitedNetworks = k, n
	openMu.Unlock()
	return nil
}

func addrUnlimited(addr string) bool {
	a, err := netip.ParseAddr(addr)
	if err != nil {
		return false
	}
	for _, p := range unlimitedNetworks {
		if p.Contains(a.Unmap()) {
			return true
		}
	}
	return false
}

// errTooManyUploads: the key or the address already has maxOpenUploads
// uploads in progress.
var errTooManyUploads = errors.New("too many uploads in progress from this key or address; finish one first")

// startBody prepares a request body that is read whole: it counts the upload
// against the caller's key and address, and wraps the body so that room in
// the uploads' budget is taken in steps as bytes arrive and a body that
// stops moving is cut off. release gives everything back.
func startBody(ctx *gin.Context) (release func(), err error) {
	key, addr := ctx.GetString("pk"), ctx.ClientIP()
	openMu.Lock()
	countKey, countAddr := !unlimitedKeys[strings.ToLower(key)], !addrUnlimited(addr)
	if (countKey && openPerKey[key] >= maxOpenUploads) || (countAddr && openPerAddr[addr] >= maxOpenUploads) {
		openMu.Unlock()
		return nil, errTooManyUploads
	}
	if countKey {
		openPerKey[key]++
	}
	if countAddr {
		openPerAddr[addr]++
	}
	openMu.Unlock()
	body := &budgetBody{
		ReadCloser: ctx.Request.Body,
		rc:         http.NewResponseController(ctx.Writer),
		small:      ctx.Request.ContentLength >= 0 && ctx.Request.ContentLength < membudget.SmallFile,
	}
	ctx.Request.Body = body
	var once sync.Once
	return func() {
		once.Do(func() {
			body.giveBack()
			openMu.Lock()
			if countKey {
				if openPerKey[key]--; openPerKey[key] <= 0 {
					delete(openPerKey, key)
				}
			}
			if countAddr {
				if openPerAddr[addr]--; openPerAddr[addr] <= 0 {
					delete(openPerAddr, addr)
				}
			}
			openMu.Unlock()
		})
	}, nil
}

// reserveBody is startBody for a handler: on refusal it answers (429 for too
// many uploads) and reports false. A read that finds no room fails with
// membudget.ErrBusy; abortBodyError answers that.
func reserveBody(ctx *gin.Context, _ int64) (release func(), ok bool) {
	release, err := startBody(ctx)
	if err != nil {
		ctx.Header("Retry-After", "5")
		clerrors.New(clerrors.CodeRateLimitExceeded, err.Error(), http.StatusTooManyRequests).Abort(ctx)
		return nil, false
	}
	return release, true
}

// abortBodyError answers a failed read of an upload body: 503 with
// Retry-After when the budget had no room, else 400.
func abortBodyError(ctx *gin.Context, err error) {
	if errors.Is(err, membudget.ErrBusy) {
		ctx.Header("Retry-After", "5")
		clerrors.New(clerrors.CodeServiceUnavailable, "the server is receiving many files right now; please try again in a few seconds", http.StatusServiceUnavailable).Abort(ctx)
		return
	}
	clerrors.BadRequest(clerrors.CodeInvalidInput, "failed to read request body").Abort(ctx)
}

// bodyIdle is how long a request body may send nothing before the read
// fails.
var bodyIdle = 30 * time.Second

// budgetBody takes room as bytes arrive and keeps the body moving.
type budgetBody struct {
	io.ReadCloser
	rc       *http.ResponseController
	small    bool
	got      int64
	reserved int64
	held     []func()
}

func (b *budgetBody) Read(p []byte) (int, error) {
	_ = b.rc.SetReadDeadline(time.Now().Add(bodyIdle)) // unsupported in tests only
	n, err := b.ReadCloser.Read(p)
	b.got += int64(n)
	for b.got > b.reserved {
		r, ok := membudget.ReserveUploadStep(b.small)
		if !ok {
			return n, membudget.ErrBusy
		}
		b.held = append(b.held, r)
		b.reserved += membudget.UploadStep
	}
	return n, err
}

func (b *budgetBody) giveBack() {
	for _, r := range b.held {
		r()
	}
	b.held = nil
}

// watchProgress keeps a body moving without a budget of its own (the batch
// upload form: its files reserve one by one).
func watchProgress(ctx *gin.Context) {
	rc := http.NewResponseController(ctx.Writer)
	ctx.Request.Body = progressBody{ReadCloser: ctx.Request.Body, rc: rc}
}

type progressBody struct {
	io.ReadCloser
	rc *http.ResponseController
}

func (p progressBody) Read(b []byte) (int, error) {
	_ = p.rc.SetReadDeadline(time.Now().Add(bodyIdle))
	return p.ReadCloser.Read(b)
}
