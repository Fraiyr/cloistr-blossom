package gin

import (
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// SetupInsideRoutes serves the pages meant for the cluster's own operators, on
// a port of their own (internal_addr) that no public route leads to. They are
// not on the public port at all: whether a request came from outside is not
// decided by looking for a header. They still name no key, no hash and no
// single report, except /pins, which lists files that are public anyway.
func SetupInsideRoutes(services core.Services, log *zap.Logger) *gin.Engine {
	r := gin.New()
	r.Use(recoveryMiddleware(log))
	// A second lock, should a route ever lead here by mistake.
	r.Use(refuseProxied)
	r.GET("/metrics", gin.WrapH(promhttp.Handler()))
	r.GET("/pins", listPins(services))
	if services.Notifications() != nil {
		r.GET("/ws/status", NewWebSocketHandler(services.Notifications(), log).wsStatus())
	}
	return r
}
