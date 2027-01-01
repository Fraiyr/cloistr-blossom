package gin

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/netip"
	"os"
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

// countedAddr is the address uploads are counted under. An IPv6 customer has
// a whole /64 to send from, so that is counted as one.
func countedAddr(addr string) string {
	a, err := netip.ParseAddr(addr)
	if err != nil || a.Unmap().Is4() {
		return addr
	}
	return netip.PrefixFrom(a.WithZone(""), 64).Masked().String()
}

// errTooManyUploads: the key or the address already has maxOpenUploads
// uploads in progress.
var errTooManyUploads = errors.New("too many uploads in progress from this key or address; finish one first")

// errBodyTooLarge: the body is longer than the largest upload accepted.
var errBodyTooLarge = errors.New("upload exceeds the maximum upload size")

// startBody prepares a request body that is read whole, of at most limit
// bytes (0: no limit): it counts the upload against the caller's key and
// address, and wraps the body so that room in the uploads' budget is taken in
// steps as bytes arrive and a body that stops moving is cut off. release
// gives everything back.
func startBody(ctx *gin.Context, limit int64) (release func(), err error) {
	key, addr := ctx.GetString("pk"), countedAddr(ctx.ClientIP())
	openMu.Lock()
	countKey, countAddr := !unlimitedKeys[strings.ToLower(key)], !addrUnlimited(ctx.ClientIP())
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
	// The most this body can need: its announced length, else the limit.
	most := limit
	if n := ctx.Request.ContentLength; n >= 0 && (limit <= 0 || n < limit) {
		most = n
	} else if limit <= 0 {
		most = math.MaxInt64
	}
	body := &budgetBody{
		ReadCloser: ctx.Request.Body,
		clock:      newBodyClock(ctx),
		limit:      limit,
		room:       membudget.StartUpload(most),
	}
	if ctx.Request.Body != http.NoBody {
		// net/http clears the time limit when a body ends, but an empty one
		// never ends: the limit would stay and cut the request off while it
		// is being worked on.
		ctx.Request.Body = body
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			body.room.Release()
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
func reserveBody(ctx *gin.Context, limit int64) (release func(), ok bool) {
	release, err := startBody(ctx, limit)
	if err != nil {
		ctx.Header("Retry-After", "5")
		clerrors.New(clerrors.CodeRateLimitExceeded, err.Error(), http.StatusTooManyRequests).Abort(ctx)
		return nil, false
	}
	return release, true
}

// abortBodyError answers a failed read of an upload body: 503 with
// Retry-After when the budget had no room, 408 when the body stopped moving,
// else 400.
func abortBodyError(ctx *gin.Context, err error) {
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		clerrors.New(clerrors.CodeInvalidInput, "the upload stopped sending data", http.StatusRequestTimeout).Abort(ctx)
		return
	case errors.Is(err, errBodyTooLarge):
		clerrors.BadRequest(clerrors.CodeInvalidInput, err.Error()).Abort(ctx)
		return
	case errors.Is(err, errNoBodyClock):
		clerrors.InternalError(clerrors.CodeInternalError, "the upload could not be read").Abort(ctx)
		return
	}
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

// errNoBodyClock: the time limit could not be set on a real connection, which
// means a middleware wraps the response writer without an Unwrap method.
var errNoBodyClock = errors.New("the request body's time limit could not be set")

// bodyClock cuts a request body off that sends nothing for bodyIdle, or is
// not through after maxRequestRead in all.
type bodyClock struct {
	rc   *http.ResponseController
	end  time.Time
	real bool // served by net/http, not by a test's recorder
}

func newBodyClock(ctx *gin.Context) bodyClock {
	return bodyClock{
		rc:   http.NewResponseController(ctx.Writer),
		end:  time.Now().Add(maxRequestRead),
		real: ctx.Request.Context().Value(http.ServerContextKey) != nil,
	}
}

// read does one read of body under the time limit.
func (c bodyClock) read(body io.Reader, p []byte) (int, error) {
	next := time.Now().Add(bodyIdle)
	if next.After(c.end) {
		next = c.end
	}
	if err := c.set(next); err != nil {
		return 0, err
	}
	// net/http clears the limit itself once the body is through, so it never
	// ends a request whose file is being stored.
	return body.Read(p)
}

func (c bodyClock) set(t time.Time) error {
	err := c.rc.SetReadDeadline(t)
	if err == nil || (!c.real && errors.Is(err, http.ErrNotSupported)) {
		return nil
	}
	return fmt.Errorf("%w: %w", errNoBodyClock, err)
}

// budgetBody takes room as bytes arrive and keeps the body moving.
type budgetBody struct {
	io.ReadCloser
	clock bodyClock
	limit int64
	got   int64
	room  *membudget.Upload
}

func (b *budgetBody) Read(p []byte) (int, error) {
	n, err := b.clock.read(b.ReadCloser, p)
	b.got += int64(n)
	if b.limit > 0 && b.got > b.limit {
		return n, errBodyTooLarge
	}
	if !b.room.Grow(b.got) {
		return n, membudget.ErrBusy
	}
	if errors.Is(err, io.EOF) {
		b.room.Done()
	}
	return n, err
}

// watchProgress keeps a body moving without a budget of its own (the batch
// upload form: its files reserve one by one).
func watchProgress(ctx *gin.Context) {
	if ctx.Request.Body != http.NoBody { // see startBody
		ctx.Request.Body = progressBody{ReadCloser: ctx.Request.Body, clock: newBodyClock(ctx)}
	}
}

type progressBody struct {
	io.ReadCloser
	clock bodyClock
}

func (p progressBody) Read(b []byte) (int, error) {
	return p.clock.read(p.ReadCloser, b)
}
