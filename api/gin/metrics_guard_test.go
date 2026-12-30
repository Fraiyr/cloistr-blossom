package gin

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMetrics_OnlyForTheClusterItself(t *testing.T) {
	r, _ := newAdminEnv(t).server()
	get := func(header string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		if header != "" {
			req.Header.Set(header, "203.0.113.7")
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	w := get("")
	require.Equal(t, http.StatusOK, w.Code)
	// The alert rules ask for these exact names.
	require.Contains(t, w.Body.String(), "\ncloistr_blossom_csam_reports_pending ")
	require.Contains(t, w.Body.String(), "\ncloistr_blossom_csam_reports_refreshed_timestamp_seconds ")
	for _, h := range []string{"X-Forwarded-For", "X-Real-IP", "Forwarded", "X-Forwarded-Host"} {
		w := get(h)
		require.Equal(t, http.StatusNotFound, w.Code, h)
		require.NotContains(t, w.Body.String(), "csam", h)
	}
}
