package gin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nbd-wtf/go-nostr"
	"github.com/stretchr/testify/require"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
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

// failingReads is a server whose object store knows every file's size but
// fails each read.
type failingReads struct{ core.Services }

type failingReadsBlobs struct{ core.BlobStorage }

type failingContent struct{ io.ReadSeekCloser }

func (failingContent) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func (s failingReads) Blob() core.BlobStorage { return failingReadsBlobs{s.Services.Blob()} }

func (b failingReadsBlobs) OpenStream(ctx context.Context, hash string) (*core.BlobStream, error) {
	st, err := b.BlobStorage.OpenStream(ctx, hash)
	if err == nil {
		st.Content = failingContent{st.Content}
	}
	return st, err
}

func TestFailedReadIsNotAnEmptySuccess(t *testing.T) {
	env := newAdminEnv(t)
	engine, database := env.serverWith(func(s core.Services) core.Services { return failingReads{s} })
	e := &preserveEnv{t: t, r: engine, db: database, store: env.store, alice: nostr.GeneratePrivateKey()}
	hash := e.uploadAs(e.alice, bytes.Repeat([]byte("words "), 1000))
	for _, hdr := range []map[string]string{nil, {"Range": "bytes=5-9"}} {
		w := e.get("/"+hash, hdr)
		require.Equal(t, http.StatusServiceUnavailable, w.Code)
		require.NotEmpty(t, w.Header().Get("Retry-After"))
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		for _, h := range []string{"Content-Range", "ETag", "Last-Modified", "Content-Length"} {
			require.Empty(t, w.Header().Get(h), h)
		}
		require.NotEmpty(t, w.Body.String())
	}
	// Nothing to read, nothing to fail.
	w := e.get("/"+hash, map[string]string{"If-None-Match": `"` + hash + `"`})
	require.Equal(t, http.StatusNotModified, w.Code)
}

// An object shorter than its record is never sent as if it were whole.
func TestShortObjectIsUnavailable(t *testing.T) {
	e := newPreserveEnv(t)
	hash := e.uploadAs(e.alice, bytes.Repeat([]byte("words "), 1000))
	cut := 0
	require.NoError(t, filepath.WalkDir(e.store, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(path, hash) {
			cut++
			return os.Truncate(path, 100)
		}
		return err
	}))
	require.Equal(t, 1, cut)
	// The database still holds the whole file: that copy is sent.
	w := e.get("/"+hash, nil)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, 6000, w.Body.Len())
	_, err := e.db.Exec(`UPDATE blobs SET blob = x'' WHERE hash = ?`, hash)
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, e.get("/"+hash, nil).Code)
}
