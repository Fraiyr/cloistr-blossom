package gin

import (
	"net/http"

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
	release, ok = membudget.ReserveFile(n)
	if !ok {
		ctx.Header("Retry-After", "5")
		clerrors.New(clerrors.CodeServiceUnavailable, "the server is receiving many large files right now; please try again in a few seconds", http.StatusServiceUnavailable).Abort(ctx)
	}
	return release, ok
}
