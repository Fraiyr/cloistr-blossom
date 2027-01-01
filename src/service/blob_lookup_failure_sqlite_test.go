package service

import (
	"context"
	"errors"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"io"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// A lookup that fails must never be reported as "not there". Only a missing
// row, or the storage layer's own not-found, means the blob is gone; a
// database or object store that cannot be reached is a different answer.

// switchableStore wraps a real store and, when told to, answers every read the
// way an unreachable object store does, or as if the object were missing.
type switchableStore struct {
	storage.StorageBackend
	down    bool
	missing bool
}

var errConnRefused = errors.New("dial tcp 127.0.0.1:9000: connect: connection refused")

func (s *switchableStore) Get(ctx context.Context, hash string) (io.ReadCloser, error) {
	switch {
	case s.down:
		return nil, errConnRefused
	case s.missing:
		return nil, storage.ErrBlobNotFound
	}
	return s.StorageBackend.Get(ctx, hash)
}

const (
	lfOwner   = "00000000000000000000000000000000000000000000000000000000000000c3"
	lfHash    = "00000000000000000000000000000000000000000000000000000000000000e5"
	lfMissing = "00000000000000000000000000000000000000000000000000000000000000f6"
)

func lookupFailureEnv(t *testing.T) (*switchableStore, core.BlobStorage, func()) {
	t.Helper()
	database, err := db.NewDBWithConfig(
		db.DBConfig{Driver: "sqlite", DSN: t.TempDir() + "/lookup.sqlite3"},
		"../../db/migrations",
	)
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	local, err := storage.NewLocalStorage(t.TempDir())
	require.NoError(t, err)
	store := &switchableStore{StorageBackend: local}
	blobs, err := NewBlobService(database, db.New(database), store, nil, "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	_, _, err = blobs.SaveWithDedup(context.Background(), lfOwner, lfHash, "", 5, "text/plain", []byte("hello"), 1, core.EncryptionModeNone)
	require.NoError(t, err)
	// Keep the bytes only in the object store, as for rows whose content
	// column is empty, so reads have to go there.
	_, err = database.Exec(`UPDATE blobs SET blob = ? WHERE hash = ?`, []byte{}, lfHash)
	require.NoError(t, err)
	return store, blobs, func() { database.Close() }
}

func requireUnavailable(t *testing.T, err error, what string) {
	t.Helper()
	require.Error(t, err, what)
	assert.ErrorIs(t, err, core.ErrBlobUnavailable, what)
	assert.NotErrorIs(t, err, core.ErrBlobNotFound, what+": a failed read is not 'not found'")
}

func TestBlobLookup_MissingIsNotFound(t *testing.T) {
	_, blobs, _ := lookupFailureEnv(t)
	ctx := context.Background()

	_, err := blobs.GetDescriptor(ctx, lfMissing)
	assert.ErrorIs(t, err, core.ErrBlobNotFound)
	_, err = blobs.GetFromHash(ctx, lfMissing)
	assert.ErrorIs(t, err, core.ErrBlobNotFound)
	exists, err := blobs.Exists(ctx, lfMissing)
	assert.NoError(t, err, "a missing row is an answer, not a failure")
	assert.False(t, exists)
}

func TestBlobLookup_StorageDownIsUnavailable(t *testing.T) {
	store, blobs, _ := lookupFailureEnv(t)
	ctx := context.Background()
	store.down = true

	blob, err := blobs.GetFromHash(ctx, lfHash)
	requireUnavailable(t, err, "content read with storage down")
	assert.Nil(t, blob, "never hand back a blob with its bytes silently missing")

	// The descriptor comes from the database alone and still answers.
	desc, err := blobs.GetDescriptor(ctx, lfHash)
	require.NoError(t, err)
	assert.Equal(t, int64(5), desc.Size)
}

// A wrong bucket, or one restored to an earlier day, must not look to every
// client as if the files had been deleted.
func TestBlobLookup_ObjectMissingIsUnavailable(t *testing.T) {
	store, blobs, _ := lookupFailureEnv(t)
	ctx := context.Background()
	store.missing = true
	before := testutil.ToFloat64(metrics.ObjectsMissing)

	_, err := blobs.GetFromHash(ctx, lfHash)
	requireUnavailable(t, err, "content read with the object missing")
	assert.NotErrorIs(t, err, storage.ErrBlobNotFound)
	assert.Equal(t, before+1, testutil.ToFloat64(metrics.ObjectsMissing))

	_, err = blobs.GetDescriptor(ctx, lfHash)
	assert.NoError(t, err, "HEAD goes by the record")
	list, err := blobs.GetFromPubkey(ctx, lfOwner)
	require.NoError(t, err)
	assert.Len(t, list, 1, "and so does the owner's list")
}

// deletedDuringGet drops the record while the object is being asked for.
type deletedDuringGet struct {
	storage.StorageBackend
	drop func()
}

func (d *deletedDuringGet) Get(context.Context, string) (io.ReadCloser, error) {
	d.drop()
	return nil, storage.ErrBlobNotFound
}

func TestBlobLookup_DeletedMeanwhileIsNotFound(t *testing.T) {
	database, queries, local, blobs := removalEnv(t)
	ctx := context.Background()
	_, err := saveRm(ctx, blobs, rmAlice)
	require.NoError(t, err)
	_, err = database.Exec(`UPDATE blobs SET blob = $1`, []byte{})
	require.NoError(t, err)
	store := &deletedDuringGet{local, func() {
		_, err := blobs.DeleteReference(ctx, rmAlice, rmHash)
		require.NoError(t, err)
	}}
	racing, err := NewBlobService(database, queries, store, nil, "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	before := testutil.ToFloat64(metrics.ObjectsMissing)
	_, err = racing.GetFromHash(ctx, rmHash)
	assert.ErrorIs(t, err, core.ErrBlobNotFound)
	assert.Equal(t, before, testutil.ToFloat64(metrics.ObjectsMissing), "nothing is wrong here")
}

func TestBlobLookup_DatabaseDownIsUnavailable(t *testing.T) {
	_, blobs, closeDB := lookupFailureEnv(t)
	ctx := context.Background()
	closeDB()

	_, err := blobs.GetDescriptor(ctx, lfHash)
	requireUnavailable(t, err, "descriptor with the database down")
	_, err = blobs.GetFromHash(ctx, lfHash)
	requireUnavailable(t, err, "content with the database down")
	exists, err := blobs.Exists(ctx, lfHash)
	requireUnavailable(t, err, "exists with the database down")
	assert.False(t, exists)
	_, _, err = blobs.SaveWithDedup(ctx, lfOwner, lfHash, "", 5, "text/plain", []byte("hello"), 2, core.EncryptionModeNone)
	requireUnavailable(t, err, "upload's already-stored check with the database down")
}

// The same for what reads the object itself: IPFS pins, torrents, transcoding.
func TestOpenRawObject_OnlyAMissingRecordIsNotFound(t *testing.T) {
	store, blobs, closeDB := lookupFailureEnv(t)
	ctx := context.Background()
	open := func(hash string) error {
		r, err := openRawObject(ctx, blobs, store, zap.NewNop(), hash)
		if err == nil {
			r.Close()
		}
		return err
	}
	require.NoError(t, open(lfHash))
	require.ErrorIs(t, open(lfMissing), core.ErrBlobNotFound)

	store.missing = true
	before := testutil.ToFloat64(metrics.ObjectsMissing)
	requireUnavailable(t, open(lfHash), "object missing")
	require.Equal(t, before+1, testutil.ToFloat64(metrics.ObjectsMissing))
	store.missing, store.down = false, true
	requireUnavailable(t, open(lfHash), "object store down")
	torrents := NewTorrentService(blobs, store, nil, zap.NewNop())
	_, _, err := torrents.GenerateTorrent(ctx, lfHash, nil)
	requireUnavailable(t, err, "torrent with the object store down")
	closeDB()
	requireUnavailable(t, open(lfHash), "database down")
}
