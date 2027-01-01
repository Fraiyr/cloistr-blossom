package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
)

// A removed blob must not come back by any upload route. The check used to
// live in the plain upload route only, so resumable, chunked, batch, media
// and mirror saves stored removed bytes again. It now runs inside
// SaveWithDedup, which every route saves through.

func hashOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func markRemoved(t *testing.T, queries *db.Queries, hash string) {
	t.Helper()
	require.NoError(t, queries.AddRemovedBlob(context.Background(), db.AddRemovedBlobParams{
		Hash: hash, Reason: "test", RemovedBy: "test", CreatedAt: 1,
	}))
}

func requireNotStored(t *testing.T, blobs core.BlobStorage, hash string) {
	t.Helper()
	// Not Exists: that hides every removed hash, stored or not.
	_, err := blobs.GetStoredDescriptor(context.Background(), hash)
	require.ErrorIs(t, err, core.ErrBlobNotFound, "a removed blob must not be stored again")
}

func TestSaveWithDedup_RefusesRemovedHash(t *testing.T) {
	_, queries, _, blobs := removalEnv(t)
	data := []byte("bytes a moderator removed")
	hash := hashOf(data)
	markRemoved(t, queries, hash)

	_, _, err := blobs.SaveWithDedup(context.Background(), rmAlice, hash, "", int64(len(data)), "text/plain", data, 1, core.EncryptionModeNone)
	require.ErrorIs(t, err, core.ErrHashRemoved)
	requireNotStored(t, blobs, hash)
}

func TestSaveWithDedup_RemovedHashGainsNoNewOwner(t *testing.T) {
	_, queries, _, blobs := removalEnv(t)
	ctx := context.Background()
	_, _, err := blobs.SaveWithDedup(ctx, rmAlice, rmHash, "", int64(len(rmData)), "text/plain", rmData, 1, core.EncryptionModeNone)
	require.NoError(t, err)
	markRemoved(t, queries, rmHash)

	_, _, err = blobs.SaveWithDedup(ctx, rmBob, rmHash, "", int64(len(rmData)), "text/plain", rmData, 2, core.EncryptionModeNone)
	require.ErrorIs(t, err, core.ErrHashRemoved)
	has, err := blobs.HasReference(ctx, rmBob, rmHash)
	require.NoError(t, err)
	assert.False(t, has, "a removed blob must not gain an owner through deduplication")
}

func TestSaveWithDedup_RefusesWhileRemovedListUnreadable(t *testing.T) {
	database, _, _, blobs := removalEnv(t)
	data := []byte("bytes saved while the removed list is unreadable")
	hash := hashOf(data)
	_, err := database.Exec(`DROP TABLE removed_blobs`)
	require.NoError(t, err)

	_, _, err = blobs.SaveWithDedup(context.Background(), rmAlice, hash, "", int64(len(data)), "text/plain", data, 1, core.EncryptionModeNone)
	require.ErrorIs(t, err, core.ErrBlobUnavailable, "unknown is not allowed")
	requireNotStored(t, blobs, hash)
}

func TestBatchUpload_RefusesRemovedHash(t *testing.T) {
	_, queries, store, blobs := removalEnv(t)
	svc, err := NewBatchService(blobs, store, nil, nil, nil, core.DefaultBatchConfig(), "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	data := []byte("batch bytes a moderator removed")
	hash := hashOf(data)
	markRemoved(t, queries, hash)

	resp, err := svc.Upload(context.Background(), &core.BatchUploadRequest{
		Pubkey: rmAlice,
		Files:  []core.BatchUploadFile{{Filename: "a.txt", MimeType: "text/plain", Size: int64(len(data)), Reader: bytes.NewReader(data)}},
	})
	require.NoError(t, err)
	assert.Equal(t, 0, resp.SuccessCount)
	assert.False(t, resp.Results[0].Success)
	assert.Contains(t, resp.Results[0].Error, core.ErrHashRemoved.Error())
	requireNotStored(t, blobs, hash)
}

func TestChunkedUpload_RefusesRemovedHash(t *testing.T) {
	database, queries, _, blobs := removalEnv(t)
	svc, err := NewChunkedUploadService(database, queries, nil, blobs, nil, nil,
		&config.ChunkedUploadConfig{DefaultChunkSize: 1024, MinChunkSize: 1, MaxChunkSize: 1024, TempDir: filepath.Join(t.TempDir(), "chunks")},
		"http://localhost", zap.NewNop())
	require.NoError(t, err)
	ctx := context.Background()
	data := []byte("chunked bytes a moderator removed")
	hash := hashOf(data)
	markRemoved(t, queries, hash)

	sess, err := svc.CreateSession(ctx, &core.CreateSessionRequest{Pubkey: rmAlice, TotalSize: int64(len(data)), MimeType: "text/plain"})
	require.NoError(t, err)
	_, err = svc.UploadChunk(ctx, sess.Session.ID, 0, data)
	require.NoError(t, err)
	// As in TestChunkedUpload_AppliesTierLimits: record the chunk directly.
	_, err = database.Exec(`UPDATE upload_sessions SET chunks_received = 1 WHERE id = ?`, sess.Session.ID)
	require.NoError(t, err)

	_, err = svc.CompleteUpload(ctx, sess.Session.ID, "")
	require.ErrorIs(t, err, core.ErrHashRemoved)
	requireNotStored(t, blobs, hash)
}

func TestMirror_RefusesRemovedHash(t *testing.T) {
	body := pngOfSize(t, 16, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(body)
	}))
	defer srv.Close()
	svc, queries := newMirrorHarness(t, nil)
	hash := hashOf(body)
	markRemoved(t, queries, hash)

	_, err := svc.get(t, srv.URL+"/removed.png")
	require.Error(t, err, "a removed image must not be served by the mirror")
	requireNotStored(t, svc.blobs, hash)
	// Nor a shrunk copy of it, which has a hash of its own.
	var stored int
	require.NoError(t, svc.blobs.(*blobService).db.QueryRow(`SELECT COUNT(*) FROM blobs`).Scan(&stored))
	require.Zero(t, stored, "nothing made from a removed file may be stored")
}
