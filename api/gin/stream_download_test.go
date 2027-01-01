package gin

import (
	"bytes"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func (e *preserveEnv) get(path string, hdr map[string]string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	return w
}

// A plain download is streamed from the store, whole or by Range.
func TestDownloadIsStreamedWithRange(t *testing.T) {
	e := newPreserveEnv(t)
	data := make([]byte, 3<<20)
	rand.New(rand.NewSource(7)).Read(data)
	hash := e.uploadAs(e.alice, data)

	w := e.get("/"+hash, nil)
	require.Equal(t, http.StatusOK, w.Code)
	require.True(t, bytes.Equal(data, w.Body.Bytes()))
	require.Equal(t, "3145728", w.Header().Get("Content-Length"))
	require.Equal(t, "bytes", w.Header().Get("Accept-Ranges"))
	require.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))

	w = e.get("/"+hash, map[string]string{"Range": "bytes=1000-1009"})
	require.Equal(t, http.StatusPartialContent, w.Code)
	require.Equal(t, data[1000:1010], w.Body.Bytes())
	require.Equal(t, "bytes 1000-1009/3145728", w.Header().Get("Content-Range"))

	w = e.get("/"+hash, map[string]string{"Range": "bytes=-5"})
	require.Equal(t, http.StatusPartialContent, w.Code)
	require.Equal(t, data[len(data)-5:], w.Body.Bytes())

	// Many ranges in one request: the whole file, one read.
	many := "bytes=0-0"
	for i := 1; i < 901; i++ {
		many += fmt.Sprintf(",%d-%d", i*2, i*2)
	}
	w = e.get("/"+hash, map[string]string{"Range": many})
	require.Equal(t, http.StatusOK, w.Code)
	require.True(t, bytes.Equal(data, w.Body.Bytes()))
}

// Streaming holds the copy buffer, not the file: 9 MB served with far less
// memory than the file (the old path held about twice the file).
func TestDownloadMemoryStaysSmall(t *testing.T) {
	e := newPreserveEnv(t)
	data := make([]byte, 9<<20)
	rand.New(rand.NewSource(1)).Read(data)
	hash := e.uploadAs(e.alice, data)
	data = nil
	runtime.GC()
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	req := httptest.NewRequest(http.MethodGet, "/"+hash, nil)
	sink := &countingWriter{header: http.Header{}}
	e.r.ServeHTTP(sink, req)
	runtime.ReadMemStats(&b)
	require.Equal(t, int64(9<<20), sink.n)
	require.Less(t, (b.TotalAlloc-a.TotalAlloc)>>20, uint64(3), "MB allocated during one 9 MB download")
}

// countingWriter discards the body, so the test measures the server only.
type countingWriter struct {
	header http.Header
	code   int
	n      int64
}

func (c *countingWriter) Header() http.Header { return c.header }
func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}
func (c *countingWriter) WriteHeader(code int) { c.code = code }
