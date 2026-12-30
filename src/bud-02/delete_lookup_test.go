package bud02

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/nbd-wtf/go-nostr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/hashing"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/service"
)

// Deleting needs only the blob's record, never its content. Content already
// lost from the object store must not block the delete; an object store that
// cannot be reached must refuse it before anything changes, so the record is
// never dropped while its bytes stay behind unnoticed.

type objectStore struct {
	storage.StorageBackend
	lost, down bool
}

var errStoreDown = errors.New("dial tcp 127.0.0.1:9000: connect: connection refused")

func (s *objectStore) Get(ctx context.Context, h string) (io.ReadCloser, error) {
	if s.down {
		return nil, errStoreDown
	}
	if s.lost {
		return nil, storage.ErrBlobNotFound
	}
	return s.StorageBackend.Get(ctx, h)
}

func (s *objectStore) Exists(ctx context.Context, h string) (bool, error) {
	if s.down {
		return false, errStoreDown
	}
	if s.lost {
		return false, nil
	}
	return s.StorageBackend.Exists(ctx, h)
}

func (s *objectStore) Delete(ctx context.Context, h string) error {
	if s.down {
		return errStoreDown
	}
	return s.StorageBackend.Delete(ctx, h)
}

type deleteServices struct {
	core.Services
	blobs core.BlobStorage
	quota *lockedQuota
}

func (s deleteServices) Blob() core.BlobStorage   { return s.blobs }
func (s deleteServices) Quota() core.QuotaService { return s.quota }

const delHash = "00000000000000000000000000000000000000000000000000000000000000e5"

func deleteEnv(t *testing.T) (*objectStore, deleteServices, string) {
	t.Helper()
	d, err := db.NewDBWithConfig(db.DBConfig{Driver: "sqlite", DSN: t.TempDir() + "/x.sqlite3"}, "../../db/migrations")
	require.NoError(t, err)
	t.Cleanup(func() { d.Close() })
	local, err := storage.NewLocalStorage(t.TempDir())
	require.NoError(t, err)
	store := &objectStore{StorageBackend: local}
	blobs, err := service.NewBlobService(d, db.New(d), store, nil, "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	me, _ := nostr.GetPublicKey(nostr.GeneratePrivateKey())
	ctx := context.Background()
	_, _, err = blobs.SaveWithDedup(ctx, me, delHash, "", 5, "text/plain", []byte("hello"), 1, core.EncryptionModeNone)
	require.NoError(t, err)
	// Content only in the object store, as for rows with an empty content column.
	_, err = d.Exec(`UPDATE blobs SET blob = ? WHERE hash = ?`, []byte{}, delHash)
	require.NoError(t, err)
	q := &lockedQuota{countingQuota: countingQuota{usage: map[string]int64{me: 5}}}
	return store, deleteServices{blobs: blobs, quota: q}, me
}

func TestDelete_ContentLostStillDeletes(t *testing.T) {
	store, svc, me := deleteEnv(t)
	store.lost = true
	ctx := context.Background()

	require.NoError(t, DeleteBlob(ctx, svc, me, delHash, delHash))
	has, err := svc.blobs.HasReference(ctx, me, delHash)
	require.NoError(t, err)
	assert.False(t, has, "the record is gone")
	assert.Equal(t, int64(0), svc.quota.usage[me], "the space is no longer counted")
}

func TestDelete_ObjectStoreDownRefusesAndChangesNothing(t *testing.T) {
	store, svc, me := deleteEnv(t)
	store.down = true
	ctx := context.Background()

	err := DeleteBlob(ctx, svc, me, delHash, delHash)
	assert.ErrorIs(t, err, core.ErrBlobUnavailable)
	assert.NotErrorIs(t, err, core.ErrBlobNotFound)
	has, herr := svc.blobs.HasReference(ctx, me, delHash)
	require.NoError(t, herr)
	assert.True(t, has, "the record stays until the bytes can be removed with it")
	assert.Equal(t, int64(5), svc.quota.usage[me], "usage unchanged")

	store.down = false
	require.NoError(t, DeleteBlob(ctx, svc, me, delHash, delHash), "a retry once the store is back succeeds")
	exists, err := store.StorageBackend.Exists(ctx, delHash)
	require.NoError(t, err)
	assert.False(t, exists, "the bytes went with the record")
}

// The removed-hash check must refuse an upload when it cannot be answered,
// not let it through.

type removedCheckDown struct{ core.ModerationService }

func (removedCheckDown) IsHashRemoved(context.Context, string) (bool, error) {
	return false, errors.New("database is closed")
}

type removedCheckDownServices struct{ core.Services }

func (removedCheckDownServices) Moderation() core.ModerationService { return removedCheckDown{} }

func TestUpload_RemovedCheckFailureRefuses(t *testing.T) {
	dbFile := "./db-TestUpload_RemovedCheckFailureRefuses.sqlite3"
	t.Cleanup(func() { os.Remove(dbFile) })
	pk, _ := nostr.GetPublicKey(nostr.GeneratePrivateKey())
	conf := &config.Config{
		DbPath:      dbFile,
		CdnUrl:      "http://localhost:8000",
		AdminPubkey: pk,
		AccessControlRules: []config.AccessControlRule{
			{Action: string(core.ACRActionAllow), Pubkey: "ALL", Resource: string(core.ResourceUpload)},
		},
		AllowedMimeTypes:   []string{"*"},
		MaxUploadSizeBytes: 10 * 1024 * 1024,
	}
	svc := removedCheckDownServices{newTestServices(t, dbFile, conf)}
	data := []byte("some bytes")
	h, _ := hashing.Hash(data)

	_, err := UploadBlob(context.Background(), svc, conf.CdnUrl, h, pk, data, core.EncryptionModeNone, "")
	assert.ErrorIs(t, err, core.ErrBlobUnavailable, "upload error: %v", err)
	exists, eerr := svc.Blob().Exists(context.Background(), h)
	require.NoError(t, eerr)
	assert.False(t, exists, "nothing stored")
}
