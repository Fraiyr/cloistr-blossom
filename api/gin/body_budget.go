package gin

import (
	"errors"
	"io"
	"net/http"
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
)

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
	if openPerKey[key] >= maxOpenUploads || openPerAddr[addr] >= maxOpenUploads {
		openMu.Unlock()
		return nil, errTooManyUploads
	}
	openPerKey[key]++
	openPerAddr[addr]++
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
			if openPerKey[key]--; openPerKey[key] <= 0 {
				delete(openPerKey, key)
			}
			if openPerAddr[addr]--; openPerAddr[addr] <= 0 {
				delete(openPerAddr, addr)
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
