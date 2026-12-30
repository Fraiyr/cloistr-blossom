package gin

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// signRouterAs mounts the sign handler with the caller's key already set, as
// the auth middleware would leave it.
func signRouterAs(t *testing.T, pubkey string, mirror core.MediaMirrorService, moderation core.ModerationService) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	svc := stubServices{mirror: mirror, moderation: moderation}
	r.POST("/media/mirror/sign", func(c *gin.Context) { c.Set(ctxPubkey, pubkey); c.Next() },
		signMirrorURLs(svc, zap.NewNop()))
	return r
}

func postSign(r *gin.Engine) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/media/mirror/sign", strings.NewReader(`{"urls":["https://a.example/1.png"]}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

// A blocked key may not make the server fetch anything for it, the same rule
// as for uploads; and if the blocklist cannot be read, signing waits.
func TestSignRefusesBlockedKeys(t *testing.T) {
	mirror := &stubMirror{enabled: true, signed: []core.SignedMirrorURL{{Source: "https://a.example/1.png", URL: "/media/mirror?u=x&s=y"}}}

	w := postSign(signRouterAs(t, "bad", mirror, &fakeBlocklist{blocked: map[string]bool{"bad": true}}))
	if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "/media/mirror?") {
		t.Errorf("blocked key: status %d body %s, want 403 and no links", w.Code, w.Body.String())
	}

	w = postSign(signRouterAs(t, "good", mirror, &fakeBlocklist{err: errors.New("db down")}))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("blocklist unavailable: status %d, want 503", w.Code)
	}

	w = postSign(signRouterAs(t, "good", mirror, &fakeBlocklist{blocked: map[string]bool{"bad": true}}))
	if w.Code != http.StatusOK {
		t.Errorf("unblocked key: status %d body %s, want 200", w.Code, w.Body.String())
	}
}

// Over the server-wide fetch cap: 503 with a code of its own and a short
// Retry-After, so the client retries the same link soon instead of treating
// the image as broken for fifteen minutes.
func TestMirrorBusyAsksForAShortRetry(t *testing.T) {
	r := mirrorRouter(t, &stubMirror{
		enabled: true,
		err:     core.NewMirrorError(core.MirrorStatusUnreachable, core.MirrorReasonBusy, ""),
	})
	w := doGet(t, r, "?u=abc&s=def")
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503", w.Code)
	}
	if !strings.Contains(w.Body.String(), CodeMirrorBusy) {
		t.Errorf("body %s, want code %s", w.Body.String(), CodeMirrorBusy)
	}
	if got := w.Header().Get("Retry-After"); got != "60" {
		t.Errorf("Retry-After %q, want 60", got)
	}
}
