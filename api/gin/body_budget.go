package gin

import (
	"io"
	"net/http"
	"time"

	clerrors "git.aegis-hq.xyz/coldforge/cloistr-common/errors"
	"github.com/gin-gonic/gin"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/membudget"
)

// reserveBody makes room in the memory budget for a request body that is
// read whole: its declared length, or limit when none is declared. On no room
// it answers 503 with Retry-After and reports false. The caller releases
// once the bytes are no longer held.
func reserveBody(ctx *gin.Context, limit int64) (release func(), ok bool) {
	n := ctx.Request.ContentLength
	if n < 0 || n > limit {
		n = limit
	}
	release, ok = membudget.ReserveUpload(n)
	if !ok {
		ctx.Header("Retry-After", "5")
		clerrors.New(clerrors.CodeServiceUnavailable, "the server is receiving many large files right now; please try again in a few seconds", http.StatusServiceUnavailable).Abort(ctx)
	}
	if ok {
		watchProgress(ctx)
	}
	return release, ok
}

// bodyIdle is how long a request body may send nothing before the read
// fails: a caller who announces much and sends a byte a second holds its
// reservation for at most this long past its last progress.
var bodyIdle = 30 * time.Second

// watchProgress makes every read of the request body push the connection's
// read deadline bodyIdle ahead, so the body must keep moving.
func watchProgress(ctx *gin.Context) {
	rc := http.NewResponseController(ctx.Writer)
	ctx.Request.Body = progressBody{ReadCloser: ctx.Request.Body, rc: rc}
}

type progressBody struct {
	io.ReadCloser
	rc *http.ResponseController
}

func (p progressBody) Read(b []byte) (int, error) {
	_ = p.rc.SetReadDeadline(time.Now().Add(bodyIdle)) // unsupported in tests only
	return p.ReadCloser.Read(b)
}
