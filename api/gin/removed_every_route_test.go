package gin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/service"
)

// realBlobs is the real blob service on SQLite, with the given hash on the
// removed list.
func realBlobsWithRemoved(t *testing.T, removedHash string) core.BlobStorage {
	t.Helper()
	database, err := db.NewDBWithConfig(db.DBConfig{Driver: "sqlite", DSN: t.TempDir() + "/removed.sqlite3"}, "../../db/migrations")
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	queries := db.New(database)
	require.NoError(t, queries.AddRemovedBlob(context.Background(), db.AddRemovedBlobParams{
		Hash: removedHash, Reason: "test", RemovedBy: "test", CreatedAt: 1,
	}))
	store, err := storage.NewLocalStorage(t.TempDir())
	require.NoError(t, err)
	blobs, err := service.NewBlobService(database, queries, store, nil, "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	return blobs
}

func requireNotStoredAgain(t *testing.T, blobs core.BlobStorage, hash string) {
	t.Helper()
	// Not Exists: that hides every removed hash, stored or not.
	_, err := blobs.GetStoredDescriptor(context.Background(), hash)
	require.ErrorIs(t, err, core.ErrBlobNotFound, "a removed blob must not be stored again")
}

func TestTusUpload_RefusesRemovedHash(t *testing.T) {
	gin.SetMode(gin.TestMode)
	data := []byte("resumable bytes a moderator removed")
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	blobs := realBlobsWithRemoved(t, hash)
	store := newTusTestStore(t)
	seedTusUpload(t, store, "u1", data)
	h, err := NewTusHandler(blobs, nil, nil, nil, nil, TusConfig{Store: store}, zap.NewNop())
	require.NoError(t, err)

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPatch, "/files/u1", nil)
	pk := "0000000000000000000000000000000000000000000000000000000000000001"
	_, err = h.finalizeUpload(c, "u1", &core.TusUpload{ID: "u1", Pubkey: pk, Size: int64(len(data)), Metadata: map[string]string{"filetype": "text/plain"}}, "")
	require.ErrorIs(t, err, core.ErrHashRemoved)
	requireNotStoredAgain(t, blobs, hash)
}

// realBlobMedia is the /media test services with the real blob service.
type realBlobMedia struct {
	mediaTestServices
	real core.BlobStorage
}

func (s realBlobMedia) Blob() core.BlobStorage { return s.real }

func TestMediaUpload_RefusesRemovedHash(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// fixedMedia stores the processed result under testBlobHash.
	blobs := realBlobsWithRemoved(t, testBlobHash)
	svc := realBlobMedia{mediaTestServices: mediaTestServices{acr: &recordingACR{}}, real: blobs}

	r := gin.New()
	r.PUT("/media", func(c *gin.Context) { c.Set("pk", "0000000000000000000000000000000000000000000000000000000000000001") }, uploadMedia(svc, "http://localhost"))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/media", bytes.NewReader(pngBytes)))

	assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	requireNotStoredAgain(t, blobs, testBlobHash)
}

type unavailableThumbs struct{ core.MediaService }

func (unavailableThumbs) GetThumbnail(_ context.Context, hash string, _, _ int) (*core.MediaProcessResult, error) {
	return nil, fmt.Errorf("get blob: blob %s: %w: %w", hash, core.ErrBlobUnavailable, errors.New("connection refused"))
}

type thumbServices struct{ core.Services }

func (thumbServices) Media() core.MediaService { return unavailableThumbs{} }

// Blob has nothing to say about sizes here; the lookup fails in Media.
func (thumbServices) Blob() core.BlobStorage { return nil }

func TestThumbnail_FailedLookupIsNotNotFound(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/:hash/thumb", getThumbnail(thumbServices{}))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/"+testBlobHash+"/thumb", nil))

	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.NotEmpty(t, w.Header().Get("Retry-After"))
}

// removedOriginal puts one original hash on the removed list, or fails the
// lookup when err is set.
type removedOriginal struct {
	notBlocked
	hash string
	err  error
}

func (m removedOriginal) IsHashRemoved(_ context.Context, hash string) (bool, error) {
	return hash == m.hash, m.err
}

type removedOriginalMedia struct {
	mediaTestServices
	moderation removedOriginal
}

func (s removedOriginalMedia) Moderation() core.ModerationService { return s.moderation }

// Processing gives the stored file a new hash, so the save's own check
// cannot catch an original that was removed as uploaded.
func TestMediaUpload_RefusesRemovedOriginal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sum := sha256.Sum256(pngBytes)
	original := hex.EncodeToString(sum[:])
	serve := func(m removedOriginal) (*httptest.ResponseRecorder, *recordingBlobs) {
		blobs := &recordingBlobs{}
		svc := removedOriginalMedia{mediaTestServices{acr: &recordingACR{}, blobs: blobs}, m}
		r := gin.New()
		r.PUT("/media", func(c *gin.Context) { c.Set("pk", "0000000000000000000000000000000000000000000000000000000000000001") }, uploadMedia(svc, "http://localhost"))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/media", bytes.NewReader(pngBytes)))
		return w, blobs
	}

	w, blobs := serve(removedOriginal{hash: original})
	assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	assert.Empty(t, blobs.dedupSaves)

	w, blobs = serve(removedOriginal{err: errors.New("database down")})
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, "unknown is not allowed")
	assert.Empty(t, blobs.dedupSaves)
}
