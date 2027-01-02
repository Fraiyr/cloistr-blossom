package gin

import (
	"net/http"
	"strconv"
	"time"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/metrics"
	"github.com/gin-gonic/gin"
)

// knownMethods: any other method is the caller's own text.
var knownMethods = map[string]bool{
	http.MethodGet: true, http.MethodHead: true, http.MethodPost: true, http.MethodPut: true,
	http.MethodPatch: true, http.MethodDelete: true, http.MethodOptions: true,
}

// MetricsMiddleware records request metrics for Prometheus.
func MetricsMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		path := c.FullPath()
		if path == "" {
			// Never the path itself: a caller could store any text, and any
			// number of series, in the metrics.
			path = "unmatched"
		}
		method := c.Request.Method
		if !knownMethods[method] {
			method = "other"
		}

		// Process request
		c.Next()

		// Record metrics
		status := strconv.Itoa(c.Writer.Status())
		duration := time.Since(start).Seconds()

		metrics.RequestsTotal.WithLabelValues(method, path, status).Inc()
		metrics.RequestDuration.WithLabelValues(method, path).Observe(duration)

		// Record errors
		if c.Writer.Status() >= 400 {
			errorType := "client_error"
			if c.Writer.Status() >= 500 {
				errorType = "server_error"
			}
			metrics.ErrorsTotal.WithLabelValues(errorType).Inc()
		}
	}
}
