package gin

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// refuseProxied answers 404 to anything that came in through the public route:
// the edge and the router add these headers to every request they pass on. It
// is not what keeps the inside pages inside (their own port is), only a second
// lock. The metrics say, among other things, that an abuse report was filed or
// acted on; an uploader must not be able to read that.
func refuseProxied(ctx *gin.Context) {
	for _, h := range []string{"X-Forwarded-For", "X-Real-Ip", "Forwarded", "X-Forwarded-Host"} {
		if ctx.GetHeader(h) != "" {
			ctx.AbortWithStatus(http.StatusNotFound)
			return
		}
	}
}
