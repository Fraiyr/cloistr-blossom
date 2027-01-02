package gin

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nbd-wtf/go-nostr"
	"github.com/stretchr/testify/require"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/logging"
)

type lineBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lineBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lineBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The main flows, with every line they log searched for everybody and
// everything in them: no whole key, hash or address, no name, no token.
func TestLogLines_NameNobody(t *testing.T) {
	var lines lineBuffer
	log, err := logging.New(&lines, "debug")
	require.NoError(t, err)
	e := newPreserveEnvLogging(t, log)
	const who, addr = "Alicia Exampleton", "203.0.113.77"
	pk, err := nostr.GetPublicKey(e.alice)
	require.NoError(t, err)
	secrets := []string{who, "Exampleton", addr, pk, e.hash, e.token, "holiday-picture", "agent-of-alice"}
	send := func(method, path, auth string, body []byte, want int) {
		t.Helper()
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.RemoteAddr = addr + ":4711"
		req.Header.Set("User-Agent", "agent-of-alice")
		req.Header.Set("X-Filename", "holiday-picture.png")
		if auth != "" {
			req.Header.Set("Authorization", auth)
			secrets = append(secrets, strings.Fields(auth)[1])
		}
		w := httptest.NewRecorder()
		e.r.ServeHTTP(w, req)
		require.Equal(t, want, w.Code, method+" "+path+": "+w.Body.String())
	}

	send("PUT", "/upload", e.authFor(e.alice, "upload", e.hash), e.data, 200)
	send("GET", "/"+e.hash+".png?token=holiday-picture", "", nil, 200)
	send("HEAD", "/"+e.hash, "", nil, 200)
	send("GET", "/list/"+pk, e.authFor(e.alice, "list", e.hash), nil, 200)
	send("GET", "/no-such-page/holiday-picture", "", nil, 404)
	send("PUT", "/upload", "Nostr "+base64.StdEncoding.EncodeToString([]byte(`{"content":"`+who+`"}`)), e.data, 401)
	require.Equal(t, 201, e.sendReport(addr+":1", map[string][]string{"blob_hash": {e.hash}, "reason": {"abuse"}, "details": {who}, "contact": {who}}).Code)
	require.Equal(t, 200, e.sendEvent(addr+":1", nostr.Event{Kind: 1984, CreatedAt: nostr.Now(), Content: who, Tags: nostr.Tags{{"x", e.hash, "csam"}}}).Code)
	require.Equal(t, 200, e.call(http.MethodGet, "/admin/api/reports", nil).Code)
	send("DELETE", "/"+e.hash, e.authFor(e.alice, "delete", e.hash), nil, 200)
	time.Sleep(50 * time.Millisecond) // lines written after the answer

	out := lines.String()
	for _, line := range []string{`"route":"/upload"`, `"route":"/list/:pubkey"`, `"route":"none"`, `"client_net":"203.0.113.0/24"`, "csam report needs review", "signed report submitted"} {
		require.Contains(t, out, line, "the flows were logged")
	}
	for _, s := range secrets {
		for _, line := range strings.Split(out, "\n") {
			require.NotContains(t, line, s)
		}
	}
}

// A crash and net/http's own complaints go through the same door.
func TestLogLines_CrashAndServerComplaints(t *testing.T) {
	var lines lineBuffer
	log, err := logging.New(&lines, "info")
	require.NoError(t, err)
	r := gin.New()
	r.Use(accessLog(log), recoveryMiddleware(log))
	secret := strings.Repeat("ab", 32)
	r.GET("/file/:hash", func(c *gin.Context) { panic("no such file: " + c.Param("hash")) })
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/file/"+secret+"?token="+secret, nil))
	require.Equal(t, http.StatusInternalServerError, w.Code)
	require.Contains(t, lines.String(), "Recovery from panic")
	require.Contains(t, lines.String(), "log_lines_test.go", "the stack is there")
	require.NotContains(t, lines.String(), secret)

	srv := NewHTTPServer("", r, log)
	srv.ErrorLog.Printf("http: TLS handshake error from %s: EOF", "203.0.113.77:4711")
	require.Contains(t, lines.String(), "TLS handshake error")
	require.NotContains(t, lines.String(), "203.0.113.77")
}
