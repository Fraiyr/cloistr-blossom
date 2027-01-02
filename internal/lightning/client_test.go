package lightning

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
)

// What the node says in a refusal can name a person; errors are logged, so
// they carry its status only.
func TestErrorsHoldOnlyTheStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/getinfo" {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		http.Error(w, "invoice for Alice Example refused", http.StatusTeapot)
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(u.Port())
	require.NoError(t, err)
	c, err := NewClient(&config.LightningConfig{Enabled: true, Insecure: true, LNDHost: u.Hostname(), RESTPort: port, MacaroonHex: "00"}, zap.NewNop())
	require.NoError(t, err)
	_, _, err = c.CreateInvoice(context.Background(), 1, "")
	require.ErrorContains(t, err, "418")
	require.NotContains(t, err.Error(), "Alice")
	_, _, err = c.LookupInvoice(context.Background(), strings.Repeat("ab", 32))
	require.ErrorContains(t, err, "418")
	require.NotContains(t, err.Error(), "Alice")
}
