package gin

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/nbd-wtf/go-nostr"
	"github.com/stretchr/testify/require"
)

// uploadAs stores data signed by sk, with a token naming its own hash.
func (e *preserveEnv) uploadAs(sk string, data []byte) string {
	e.t.Helper()
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	ev := nostr.Event{Kind: 24242, CreatedAt: nostr.Now(), Content: "upload", Tags: nostr.Tags{
		{"t", "upload"}, {"x", hash}, {"expiration", strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)},
	}}
	require.NoError(e.t, ev.Sign(sk))
	raw, err := json.Marshal(ev)
	require.NoError(e.t, err)
	req := httptest.NewRequest(http.MethodPut, "/upload", bytes.NewReader(data))
	req.Header.Set("Authorization", "Nostr "+base64.StdEncoding.EncodeToString(raw))
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	require.Equal(e.t, http.StatusOK, w.Code, w.Body.String())
	return hash
}

// cloistr-audit: a 107-byte PNG of 40,000 x 1 took 4.5 GB for a square
// thumbnail, through /thumb and through ?thumbnail=small.
func TestThumbnailOfAStripIsCheapOnEveryRoute(t *testing.T) {
	e := newPreserveEnv(t)
	for _, wh := range [][2]int{{16384, 1}, {1, 16384}} {
		m := image.NewPaletted(image.Rect(0, 0, wh[0], wh[1]), color.Palette{color.Black, color.White})
		var b bytes.Buffer
		require.NoError(t, png.Encode(&b, m))
		hash := e.uploadAs(e.alice, b.Bytes())
		for _, path := range []string{"/" + hash + "/thumb", "/" + hash + "?thumbnail=small"} {
			var a, z runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&a)
			w := e.call(http.MethodGet, path, nil)
			runtime.ReadMemStats(&z)
			require.Equal(t, http.StatusOK, w.Code, "%s: %s", path, w.Body.String())
			require.Less(t, (z.TotalAlloc-a.TotalAlloc)>>20, uint64(40), "%dx%d %s allocated too much", wh[0], wh[1], path)
		}
	}
}

// Over the side limit: /thumb says so plainly, a resize query gets the
// original file, and neither decodes it.
func TestAStripOverTheLimitIsNeverDecoded(t *testing.T) {
	e := newPreserveEnv(t)
	m := image.NewPaletted(image.Rect(0, 0, 40000, 1), color.Palette{color.Black, color.White})
	var b bytes.Buffer
	require.NoError(t, png.Encode(&b, m))
	hash := e.uploadAs(e.alice, b.Bytes())
	w := e.call(http.MethodGet, "/"+hash+"/thumb", nil)
	require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	w = e.call(http.MethodGet, "/"+hash+"?thumbnail=small", nil)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, b.Bytes(), w.Body.Bytes(), "the original file")
}
