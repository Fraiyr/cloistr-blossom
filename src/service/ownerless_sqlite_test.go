package service

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// An upload that stops halfway must not leave a file that is served to
// everyone, listed for nobody, and that its uploader cannot delete.

// breakingStore runs onPut after the bytes are written.
type breakingStore struct {
	storage.StorageBackend
	onPut func() error
	puts  int
	mu    sync.Mutex
}

func (s *breakingStore) Put(ctx context.Context, hash string, data io.Reader, size int64) error {
	s.mu.Lock()
	s.puts++
	s.mu.Unlock()
	if err := s.StorageBackend.Put(ctx, hash, data, size); err != nil {
		return err
	}
	if s.onPut != nil {
		return s.onPut()
	}
	return nil
}

func ownerlessEnv(t *testing.T) (*sql.DB, *db.Queries, *breakingStore, core.BlobStorage) {
	t.Helper()
	database, queries, store, _ := removalEnv(t)
	breaking := &breakingStore{StorageBackend: store}
	blobs, err := NewBlobService(database, queries, breaking, nil, "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	return database, queries, breaking, blobs
}

func saveRm(ctx context.Context, blobs core.BlobStorage, pubkey string) (bool, error) {
	_, added, err := blobs.SaveWithDedup(ctx, pubkey, rmHash, "", int64(len(rmData)), "text/plain", rmData, 1, core.EncryptionModeNone)
	return added, err
}

func countRows(t *testing.T, database *sql.DB, table string) (n int) {
	t.Helper()
	require.NoError(t, database.QueryRow("SELECT COUNT(*) FROM "+table).Scan(&n))
	return n
}

func requireNothingLeft(t *testing.T, database *sql.DB, store storage.StorageBackend, blobs core.BlobStorage) {
	t.Helper()
	ctx := context.Background()
	_, err := blobs.GetFromHash(ctx, rmHash)
	require.ErrorIs(t, err, core.ErrBlobNotFound, "nothing may be served")
	require.Zero(t, countRows(t, database, "blobs"), "no record may remain")
	require.Zero(t, countRows(t, database, "blob_references"), "no owner may remain")
	exists, err := store.Exists(ctx, rmHash)
	require.NoError(t, err)
	require.False(t, exists, "no bytes may remain")
}

// requireUploadAndDeleteWork is what the uploader does next.
func requireUploadAndDeleteWork(t *testing.T, database *sql.DB, store storage.StorageBackend, blobs core.BlobStorage) {
	t.Helper()
	ctx := context.Background()
	added, err := saveRm(ctx, blobs, rmAlice)
	require.NoError(t, err)
	require.True(t, added, "the uploader becomes the owner")
	got, err := blobs.GetFromHash(ctx, rmHash)
	require.NoError(t, err)
	require.Equal(t, rmData, got.Blob)
	owned, err := blobs.GetFromPubkey(ctx, rmAlice)
	require.NoError(t, err)
	require.Len(t, owned, 1, "the file is in the owner's list")
	_, err = blobs.DeleteReference(ctx, rmAlice, rmHash)
	require.NoError(t, err)
	requireNothingLeft(t, database, store, blobs)
}

func TestSave_FailureWritingBytesLeavesNothing(t *testing.T) {
	database, _, store, blobs := ownerlessEnv(t)
	store.onPut = func() error { return errors.New("connection reset after the write") }
	_, err := saveRm(context.Background(), blobs, rmAlice)
	require.Error(t, err)
	requireNothingLeft(t, database, store, blobs)
	store.onPut = nil
	requireUploadAndDeleteWork(t, database, store, blobs)
}

func TestSave_FailureWritingRecordLeavesNothing(t *testing.T) {
	database, _, store, blobs := ownerlessEnv(t)
	_, err := database.Exec(`CREATE TRIGGER no_record BEFORE INSERT ON blobs BEGIN SELECT RAISE(ABORT, 'no'); END;`)
	require.NoError(t, err)
	_, err = saveRm(context.Background(), blobs, rmAlice)
	require.Error(t, err)
	requireNothingLeft(t, database, store, blobs)
	_, err = database.Exec(`DROP TRIGGER no_record`)
	require.NoError(t, err)
	requireUploadAndDeleteWork(t, database, store, blobs)
}

func TestSave_FailureRecordingOwnerLeavesNothing(t *testing.T) {
	database, _, store, blobs := ownerlessEnv(t)
	_, err := database.Exec(`CREATE TRIGGER no_owner BEFORE INSERT ON blob_references BEGIN SELECT RAISE(ABORT, 'no'); END;`)
	require.NoError(t, err)
	_, err = saveRm(context.Background(), blobs, rmAlice)
	require.Error(t, err)
	requireNothingLeft(t, database, store, blobs)
	_, err = database.Exec(`DROP TRIGGER no_owner`)
	require.NoError(t, err)
	requireUploadAndDeleteWork(t, database, store, blobs)
}

func TestSave_ClientGoneMidwayLeavesNothing(t *testing.T) {
	database, _, store, blobs := ownerlessEnv(t)
	ctx, hangUp := context.WithCancel(context.Background())
	store.onPut = func() error { hangUp(); return nil }
	_, err := saveRm(ctx, blobs, rmAlice)
	require.Error(t, err)
	requireNothingLeft(t, database, store, blobs)
	store.onPut = nil
	requireUploadAndDeleteWork(t, database, store, blobs)
}

// The process dying cannot run any cleanup, so the bytes may stay in object
// storage; nothing may be served or recorded.
func TestSave_ProcessDyingMidwayServesNothing(t *testing.T) {
	database, _, store, blobs := ownerlessEnv(t)
	store.onPut = func() error { panic("process stopped") }
	require.Panics(t, func() { _, _ = saveRm(context.Background(), blobs, rmAlice) })
	_, err := blobs.GetFromHash(context.Background(), rmHash)
	require.ErrorIs(t, err, core.ErrBlobNotFound)
	require.Zero(t, countRows(t, database, "blobs"))
	store.onPut = nil
	requireUploadAndDeleteWork(t, database, store, blobs)
}

// Files an interrupted upload left behind before the fix.
func TestOwnerlessFile_IsNotServedAndCanBeTakenOver(t *testing.T) {
	database, queries, store, blobs := ownerlessEnv(t)
	ctx := context.Background()
	require.NoError(t, store.StorageBackend.Put(ctx, rmHash, bytes.NewReader(rmData), int64(len(rmData))))
	_, err := queries.InsertBlob(ctx, db.InsertBlobParams{
		Pubkey: rmAlice, Hash: rmHash, Type: "text/plain", Size: int64(len(rmData)), Blob: rmData,
		Created: 1, EncryptionMode: "none", RefCount: 1,
	})
	require.NoError(t, err)

	_, err = blobs.GetFromHash(ctx, rmHash)
	require.ErrorIs(t, err, core.ErrBlobNotFound)
	_, err = blobs.GetDescriptor(ctx, rmHash)
	require.ErrorIs(t, err, core.ErrBlobNotFound)
	exists, err := blobs.Exists(ctx, rmHash)
	require.NoError(t, err)
	require.False(t, exists)

	requireUploadAndDeleteWork(t, database, store, blobs)
}

func TestSave_SameBytesTwiceAtOnceKeepsBothOwnersAndOneObject(t *testing.T) {
	database, _, store, blobs := ownerlessEnv(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	for _, pk := range []string{rmAlice, rmBob} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			added, err := saveRm(ctx, blobs, pk)
			assert.NoError(t, err)
			assert.True(t, added)
		}()
	}
	wg.Wait()
	require.Equal(t, 1, countRows(t, database, "blobs"))
	require.Equal(t, 2, countRows(t, database, "blob_references"))
	require.Equal(t, 1, store.puts, "the second save must not overwrite the first one's bytes")
}
