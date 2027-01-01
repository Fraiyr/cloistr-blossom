package gin

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// noStoreOnError marks every error answer (status 400 and up) with
// Cache-Control: no-store, so neither a browser nor a shared cache keeps an
// answer such as "not found" or "unavailable" after the cause has gone. The
// header is set as the status is written, after the handler has chosen it,
// and overrides any caching header the handler set for a success.
func noStoreOnError() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Writer = &noStoreWriter{ResponseWriter: c.Writer}
		c.Next()
	}
}

type noStoreWriter struct {
	gin.ResponseWriter
}

// Unwrap lets http.ResponseController reach the connection, for the time
// limit on a request body that stops moving (body_budget.go).
func (w *noStoreWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *noStoreWriter) WriteHeader(code int) {
	if code >= http.StatusBadRequest {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.ResponseWriter.WriteHeader(code)
}
