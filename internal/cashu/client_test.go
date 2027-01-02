package cashu

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
)

// See the same test in internal/lightning.
func TestErrorsHoldOnlyTheStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/info" {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		http.Error(w, "token of Alice Example refused", http.StatusTeapot)
	}))
	defer srv.Close()
	c, err := NewClient(&config.CashuConfig{Enabled: true, MintURLs: []string{srv.URL}}, zap.NewNop())
	require.NoError(t, err)
	_, err = c.VerifyToken(context.Background(), `{"token":[{"mint":"`+srv.URL+`","proofs":[{"amount":1}]}]}`)
	require.ErrorContains(t, err, "418")
	require.NotContains(t, err.Error(), "Alice")
}
