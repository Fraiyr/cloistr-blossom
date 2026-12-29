package gin

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/service"
)

// When the database or the object store cannot be reached, the file server
// must say "try again", not "this file is gone": apps act on a 404 by
// offering to forget the file. Only a missing row, or the store's own
// not-found, is a 404. Every error answer carries Cache-Control: no-store so
// no cache keeps an outage answer after the outage ends.

type flakyStore struct {
	storage.StorageBackend
	down bool
}

func (s *flakyStore) Get(ctx context.Context, hash string) (io.ReadCloser, error) {
	if s.down {
		return nil, errors.New("dial tcp 127.0.0.1:9000: connect: connection refused")
	}
	return s.StorageBackend.Get(ctx, hash)
}

type lookupServices struct {
	core.Services
	blobs core.BlobStorage
}

func (s lookupServices) Blob() core.BlobStorage             { return s.blobs }
func (s lookupServices) CDN() core.CDNService               { return noRedirectCDN{} }
func (s lookupServices) Federation() core.FederationService { return nil }
func (s lookupServices) Quota() core.QuotaService           { return lookupQuota{} }

type lookupQuota struct{ core.QuotaService }

func (lookupQuota) DecrementUsage(context.Context, string, int64) error { return nil }

const (
	lookupOwner   = "00000000000000000000000000000000000000000000000000000000000000c3"
	lookupMissing = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
)

var lookupData = []byte("stored bytes")

type lookupEnv struct {
	router *gin.Engine
	store  *flakyStore
	db     *sql.DB
	hash   string
}

func newLookupEnv(t *testing.T) lookupEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	database, err := db.NewDBWithConfig(
		db.DBConfig{Driver: "sqlite", DSN: t.TempDir() + "/lookup.sqlite3"},
		"../../db/migrations",
	)
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	local, err := storage.NewLocalStorage(t.TempDir())
	require.NoError(t, err)
	store := &flakyStore{StorageBackend: local}
	blobs, err := service.NewBlobService(database, db.New(database), store, nil, "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	hash := sha256Hex(lookupData)
	_, _, err = blobs.SaveWithDedup(context.Background(), lookupOwner, hash, "", int64(len(lookupData)), "text/plain", lookupData, 1, core.EncryptionModeNone)
	require.NoError(t, err)
	// Keep the bytes only in the object store, as for rows whose content
	// column is empty, so GET has to read them from there.
	_, err = database.Exec(`UPDATE blobs SET blob = ? WHERE hash = ?`, []byte{}, hash)
	require.NoError(t, err)

	svc := lookupServices{blobs: blobs}
	r := gin.New()
	r.Use(noStoreOnError())
	asOwner := func(ctx *gin.Context) {
		ctx.Set("pk", lookupOwner)
		ctx.Set("x", ctx.Param("hash"))
	}
	r.GET("/:hash", getBlob(svc))
	r.HEAD("/:hash", hasBlob(svc))
	r.DELETE("/:hash", asOwner, deleteBlob(svc))
	r.GET("/list/:pubkey", func(ctx *gin.Context) { ctx.Set("pk", lookupOwner) }, listBlobs(svc))
	return lookupEnv{router: r, store: store, db: database, hash: hash}
}

func (e lookupEnv) do(method, target string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, httptest.NewRequest(method, target, nil))
	return w
}

func assertTryAgain(t *testing.T, w *httptest.ResponseRecorder, what string) {
	t.Helper()
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, "%s: body %s", what, w.Body)
	assert.NotEmpty(t, w.Header().Get("Retry-After"), what+": Retry-After")
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"), what+": Cache-Control")
}

func assertGone(t *testing.T, w *httptest.ResponseRecorder, what string) {
	t.Helper()
	assert.Equal(t, http.StatusNotFound, w.Code, "%s: body %s", what, w.Body)
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"), what+": Cache-Control")
}

func TestLookup_WorkingStoreAnswersNormally(t *testing.T) {
	env := newLookupEnv(t)

	w := env.do(http.MethodGet, "/"+env.hash)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, lookupData, w.Body.Bytes())
	assert.Empty(t, w.Header().Get("Cache-Control"), "a success is not marked no-store")
	assert.Equal(t, http.StatusOK, env.do(http.MethodHead, "/"+env.hash).Code)

	assertGone(t, env.do(http.MethodGet, "/"+lookupMissing), "GET of a blob that was never stored")
	assertGone(t, env.do(http.MethodHead, "/"+lookupMissing), "HEAD of a blob that was never stored")
	assertGone(t, env.do(http.MethodDelete, "/"+lookupMissing), "DELETE of a blob that was never stored")
}

func TestLookup_ObjectStoreDown(t *testing.T) {
	env := newLookupEnv(t)
	env.store.down = true

	assertTryAgain(t, env.do(http.MethodGet, "/"+env.hash), "GET with the object store down")
	// HEAD reads only the database, which is up, so it still answers.
	assert.Equal(t, http.StatusOK, env.do(http.MethodHead, "/"+env.hash).Code)
}

func TestLookup_DatabaseDown(t *testing.T) {
	env := newLookupEnv(t)
	require.NoError(t, env.db.Close())

	assertTryAgain(t, env.do(http.MethodGet, "/"+env.hash), "GET with the database down")
	assertTryAgain(t, env.do(http.MethodHead, "/"+env.hash), "HEAD with the database down")
	assertTryAgain(t, env.do(http.MethodDelete, "/"+env.hash), "DELETE with the database down")
	assertTryAgain(t, env.do(http.MethodGet, "/list/"+lookupOwner), "list with the database down")
}
