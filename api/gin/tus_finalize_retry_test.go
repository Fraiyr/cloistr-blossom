package gin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// A finalize that answers 503 keeps the upload so the client can retry, but
// every byte is already stored, so the store's offset is at the end. A client
// retrying its last chunk at the old offset got 409 and could never finish.

// flakyBlocklist fails its failOn'th lookup and answers "not blocked"
// otherwise.
type flakyBlocklist struct {
	core.ModerationService
	calls  int
	failOn int
}

func (m *flakyBlocklist) IsBlocked(context.Context, string) (bool, error) {
	m.calls++
	if m.calls == m.failOn {
		return false, errors.New("blocklist unavailable")
	}
	return false, nil
}

func (s tusShared) replicaWithBlocklist(t *testing.T, mod core.ModerationService) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h, err := NewTusHandler(s.blobs, nil, mod, nil, nil, TusConfig{
		Store:      s.store,
		CDNBaseURL: "http://test.invalid",
	}, zap.NewNop())
	require.NoError(t, err)
	r := gin.New()
	auth := func(c *gin.Context) { c.Set(ctxPubkey, c.GetHeader("X-Test-Caller")) }
	RegisterTusRoutes(r, h, auth, zap.NewNop())
	return r
}

func TestTusFinalizeRetry_LastChunkRetryCompletes(t *testing.T) {
	shared := newTusShared(t)
	// Calls: create, first chunk, last chunk, then the finalize check fails.
	r := shared.replicaWithBlocklist(t, &flakyBlocklist{failOn: 4})
	data := []byte("hello, world")

	id := tusCreateOn(t, r, len(data))
	w := tusPatchOn(r, id, 0, data[:5])
	require.Equal(t, http.StatusNoContent, w.Code, "first chunk, body %s", w.Body)

	w = tusPatchOn(r, id, 5, data[5:])
	require.Equal(t, http.StatusServiceUnavailable, w.Code, "finalize fails once, body %s", w.Body)
	_, err := shared.blobs.GetFromHash(context.Background(), sha256Hex(data))
	require.Error(t, err, "nothing stored yet")

	w = tusPatchOn(r, id, 5, data[5:])
	require.Equal(t, http.StatusNoContent, w.Code, "retry of the last chunk, body %s", w.Body)
	assert.Equal(t, strconv.Itoa(len(data)), w.Header().Get("Upload-Offset"))

	blob, err := shared.blobs.GetFromHash(context.Background(), sha256Hex(data))
	require.NoError(t, err, "the retried upload is stored")
	assert.Equal(t, int64(len(data)), blob.Size)
	has, err := shared.blobs.HasReference(context.Background(), tusOwnerPK, sha256Hex(data))
	require.NoError(t, err)
	assert.True(t, has, "owned by the key that created the upload")
}

func TestTusFinalizeRetry_EmptyPatchAtEndCompletes(t *testing.T) {
	shared := newTusShared(t)
	r := shared.replicaWithBlocklist(t, &flakyBlocklist{failOn: 3})
	data := []byte("hello, world")

	id := tusCreateOn(t, r, len(data))
	w := tusPatchOn(r, id, 0, data)
	require.Equal(t, http.StatusServiceUnavailable, w.Code, "finalize fails once, body %s", w.Body)

	// A client that asks HEAD first resumes at the end with no bytes.
	w = tusPatchOn(r, id, len(data), nil)
	require.Equal(t, http.StatusNoContent, w.Code, "empty PATCH at the end, body %s", w.Body)

	_, err := shared.blobs.GetFromHash(context.Background(), sha256Hex(data))
	require.NoError(t, err, "the retried upload is stored")
}

func TestTusFinalizeRetry_RefusesDifferentBytes(t *testing.T) {
	shared := newTusShared(t)
	r := shared.replicaWithBlocklist(t, &flakyBlocklist{failOn: 4})
	data := []byte("hello, world")

	id := tusCreateOn(t, r, len(data))
	require.Equal(t, http.StatusNoContent, tusPatchOn(r, id, 0, data[:5]).Code)
	require.Equal(t, http.StatusServiceUnavailable, tusPatchOn(r, id, 5, data[5:]).Code)

	other := []byte(", WORLD")
	w := tusPatchOn(r, id, 5, other)
	assert.Equal(t, http.StatusConflict, w.Code, "a retry must resend the same bytes, body %s", w.Body)

	w = tusPatchOn(r, id, 5, data[5:8])
	assert.Equal(t, http.StatusConflict, w.Code, "a retry must reach the end, body %s", w.Body)

	_, err := shared.blobs.GetFromHash(context.Background(), sha256Hex(data))
	require.Error(t, err, "nothing stored")
}

func TestTusFinalizeRetry_UnfinishedUploadStillRejectsOldOffset(t *testing.T) {
	shared := newTusShared(t)
	r := shared.replica(t)
	data := []byte("hello, world")

	id := tusCreateOn(t, r, len(data))
	require.Equal(t, http.StatusNoContent, tusPatchOn(r, id, 0, data[:5]).Code)

	w := tusPatchOn(r, id, 0, data[:5])
	assert.Equal(t, http.StatusConflict, w.Code, "an upload not yet complete keeps strict offsets")
}

// A client that gets 503 for its last chunk asks HEAD, and takes an offset at
// the end as "the file is there". It was not, and the parts were swept.
func TestTusHead_FinishesACompleteUpload(t *testing.T) {
	shared := newTusShared(t)
	mod := &fakeBlocklist{}
	r := shared.replicaWithBlocklist(t, mod)
	data := []byte("hello, world")
	stored := func() bool {
		_, err := shared.blobs.GetFromHash(context.Background(), sha256Hex(data))
		return err == nil
	}

	id := tusCreateOn(t, r, len(data))
	require.Equal(t, http.StatusNoContent, tusPatchOn(r, id, 0, data[:5]).Code)
	w := tusHeadOn(r, id)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "5", w.Header().Get("Upload-Offset"), "an unfinished upload is only reported")
	require.False(t, stored())

	// The last chunk is stored, and the finish cannot be made.
	_, err := shared.store.AppendChunk(context.Background(), id, 5, data[5:])
	require.NoError(t, err)
	mod.err = errors.New("blocklist unavailable")
	w = tusHeadOn(r, id)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.Empty(t, w.Header().Get("Upload-Offset"), "nothing that looks finished")
	require.False(t, stored())

	mod.err = nil
	w = tusHeadOn(r, id)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, strconv.Itoa(len(data)), w.Header().Get("Upload-Offset"))
	require.True(t, stored(), "finished means that the file is there")
}

// A whole file sent with the creation request is a file, not only parts.
func TestTusCreate_WithTheWholeFileMakesIt(t *testing.T) {
	shared := newTusShared(t)
	r := shared.replicaWithBlocklist(t, &fakeBlocklist{})
	data := []byte("sent at once")
	req := httptest.NewRequest(http.MethodPost, "/files", bytes.NewReader(data))
	req.Header.Set("X-Test-Caller", tusOwnerPK)
	req.Header.Set("Content-Type", "application/offset+octet-stream")
	req.Header.Set("Upload-Length", strconv.Itoa(len(data)))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	require.Equal(t, strconv.Itoa(len(data)), w.Header().Get("Upload-Offset"))
	_, err := shared.blobs.GetFromHash(context.Background(), sha256Hex(data))
	require.NoError(t, err)
}

// The checksum is that of the chunk it came with. Damaged bytes are not
// stored, so nobody who finishes the upload later can make a file of them.
func TestTusChecksum_IsCheckedPerChunkBeforeStoring(t *testing.T) {
	shared := newTusShared(t)
	r := shared.replicaWithBlocklist(t, &fakeBlocklist{})
	data := []byte("hello, world")
	sum := func(b []byte) string {
		d := sha256.Sum256(b)
		return "sha256 " + base64.StdEncoding.EncodeToString(d[:])
	}
	send := func(method, path string, body []byte, hdr map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("X-Test-Caller", tusOwnerPK)
		req.Header.Set("Content-Type", "application/offset+octet-stream")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	stored := func(b []byte) bool {
		_, err := shared.blobs.GetFromHash(context.Background(), sha256Hex(b))
		return err == nil
	}

	t.Run("in chunks", func(t *testing.T) {
		id := tusCreateOn(t, r, len(data))
		patch := func(offset string, body []byte, checksum string) int {
			return send(http.MethodPatch, "/files/"+id, body, map[string]string{"Upload-Offset": offset, "Upload-Checksum": checksum}).Code
		}
		require.Equal(t, http.StatusNoContent, patch("0", data[:5], sum(data[:5])))
		require.Equal(t, statusChecksumMismatch, patch("5", []byte("damaged"), sum(data[5:])))
		require.Equal(t, "5", tusHeadOn(r, id).Header().Get("Upload-Offset"), "the damaged chunk is not stored")
		require.Equal(t, http.StatusBadRequest, patch("5", data[5:], "md5 abc"))
		require.Equal(t, http.StatusNoContent, patch("5", data[5:], sum(data[5:])), "the last chunk's own checksum is right")
		require.True(t, stored(data))
	})
	t.Run("with the creation", func(t *testing.T) {
		whole := []byte("sent at once, with a checksum")
		create := func(body []byte) *httptest.ResponseRecorder {
			return send(http.MethodPost, "/files", body, map[string]string{"Upload-Length": strconv.Itoa(len(body)), "Upload-Checksum": sum(whole)})
		}
		damaged := []byte("sent at once, with a checksuN")
		w := create(damaged)
		require.Equal(t, statusChecksumMismatch, w.Code)
		require.Empty(t, w.Header().Get("Location"))
		require.False(t, stored(damaged))
		require.Equal(t, http.StatusCreated, create(whole).Code)
		require.True(t, stored(whole))
	})
}
