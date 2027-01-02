package gin

import (
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/service"
)

// accessLog writes one line per request: which kind of request it was, never
// whose or for which file. The route is the pattern it matched ("/:hash"), not
// the path, and of the caller's address only the network is kept; query,
// headers and user agent are not written at all.
//
// The media mirror's fetch route is left out entirely: even "this network
// fetched a picture at this time" for every image view would rebuild, in our
// own logs, the tracking that mirroring exists to prevent. The service logs its
// failures with a reason, and the media_mirror_* metrics count outcomes.
func accessLog(log *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		if c.FullPath() == service.MirrorRoutePath {
			return
		}
		fields := accessFields(c, start)
		if len(c.Errors) > 0 {
			log.Error("request", fields...)
			return
		}
		log.Info("request", fields...)
	}
}

func accessFields(c *gin.Context, start time.Time) []zap.Field {
	fields := []zap.Field{
		zap.Int("status", c.Writer.Status()),
		zap.String("method", c.Request.Method),
		zap.String("route", routeOf(c)),
		zap.String("client_net", c.ClientIP()),
		zap.Int("size", c.Writer.Size()),
		zap.Duration("latency", time.Since(start)),
	}
	if len(c.Errors) > 0 {
		fields = append(fields, zap.String("errors", c.Errors.String()))
	}
	return fields
}

// routeOf is the pattern the request matched, "none" when it matched none.
func routeOf(c *gin.Context) string {
	if p := c.FullPath(); p != "" {
		return p
	}
	return "none"
}
