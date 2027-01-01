package gin

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

type insideServices struct{ core.Services }

func (insideServices) Notifications() core.NotificationService { return nil }

// insideGet asks the inside port. The metrics are the process's own.
func insideGet(path string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	SetupInsideRoutes(insideServices{}, zap.NewNop()).ServeHTTP(w, req)
	return w
}

func TestInsidePages_AreOnTheirOwnPortOnly(t *testing.T) {
	r, _ := newAdminEnv(t).server()
	for _, path := range []string{"/metrics", "/pins", "/ws/status"} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(method, path, nil)) // no header at all: a caller inside
			require.Contains(t, []int{http.StatusBadRequest, http.StatusNotFound}, w.Code, "%s %s", method, path)
			require.NotContains(t, w.Body.String(), "csam")
		}
	}
	w := insideGet("/metrics", nil)
	require.Equal(t, http.StatusOK, w.Code)
	// The alert rules ask for these exact names.
	require.Contains(t, w.Body.String(), "\ncloistr_blossom_csam_reports_pending ")
	require.Contains(t, w.Body.String(), "\ncloistr_blossom_csam_reports_refreshed_timestamp_seconds ")
	for _, h := range []string{"X-Forwarded-For", "X-Real-IP", "Forwarded", "X-Forwarded-Host"} {
		require.Equal(t, http.StatusNotFound, insideGet("/metrics", map[string]string{h: "203.0.113.7"}).Code, h)
	}
}

// What a caller writes in an address or as a method never reaches the metrics.
func TestMetrics_CarryNoTextOfTheCaller(t *testing.T) {
	r, _ := newAdminEnv(t).server()
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/no/such/callertext/page", nil),
		httptest.NewRequest("CALLERTEXT", "/upload", nil),
	} {
		r.ServeHTTP(httptest.NewRecorder(), req)
	}
	body := insideGet("/metrics", nil).Body.String()
	require.NotContains(t, body, "callertext")
	require.NotContains(t, body, "CALLERTEXT")
	require.Contains(t, body, `path="unmatched"`)
}
