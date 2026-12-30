package service

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// From cloistr-audit's review: people go on using the server while the tool
// runs.

// betweenCheckAndWrite runs a hook just before the tool's Put.
type betweenCheckAndWrite struct {
	storage.StorageBackend
	hook func()
}

func (b *betweenCheckAndWrite) Put(ctx context.Context, h string, d io.Reader, n int64) error {
	if f := b.hook; f != nil {
		b.hook = nil
		f()
	}
	return b.StorageBackend.Put(ctx, h, d, n)
}

// The later switch: the row stays, its bytes are emptied, the object is all
// that is left. The live read path must open the copied object.
func TestBackfill_CopiesCanBeReadOnceTheDatabaseBytesAreEmptied(t *testing.T) {
	e := newBackfillEnv(t)
	ctx := context.Background()
	want := map[string][]byte{}
	for _, m := range []core.EncryptionMode{core.EncryptionModeNone, core.EncryptionModeServer, core.EncryptionModeE2E} {
		data := []byte("file stored as " + string(m))
		want[e.dbOnly(t, data, m)] = data
	}
	var before, after string
	sum := `SELECT group_concat(hash || hex(blob) || encryption_mode || coalesce(encrypted_dek,'') || coalesce(encryption_nonce,'') || ref_count) FROM blobs`
	require.NoError(t, e.database.QueryRow(sum).Scan(&before))
	r, err := BackfillObjects(ctx, e.database, e.store, e.enc, true)
	require.NoError(t, err)
	require.Equal(t, 3, r.Copied)
	require.NoError(t, e.database.QueryRow(sum).Scan(&after))
	assert.Equal(t, before, after, "rows untouched")
	_, err = e.database.Exec(`UPDATE blobs SET blob = $1`, []byte{})
	require.NoError(t, err)
	for h, data := range want {
		got, err := e.blobs.GetFromHash(ctx, h)
		require.NoError(t, err)
		assert.Equal(t, data, got.Blob)
	}
}

// during starts what a user does while the tool is about to write, and gives
// it time to get through if nothing holds it.
func during(do func() error) (hook func(), done chan error) {
	done = make(chan error, 1)
	return func() {
		go func() { done <- do() }()
		time.Sleep(200 * time.Millisecond)
	}, done
}

func TestBackfill_FileDeletedDuringTheCopyLeavesNoObject(t *testing.T) {
	e := newBackfillEnv(t)
	ctx := context.Background()
	hash := e.dbOnly(t, []byte("deleted during the run"), core.EncryptionModeNone)
	hook, done := during(func() error { _, err := e.plain.DeleteReference(ctx, rmAlice, hash); return err })
	r, err := BackfillObjects(ctx, e.database, &betweenCheckAndWrite{e.store, hook}, e.enc, true)
	require.NoError(t, err)
	require.NoError(t, <-done)
	require.True(t, r.Clean())
	left, err := e.store.Exists(ctx, hash)
	require.NoError(t, err)
	require.False(t, left, "a deleted file must not come back as an object")
}

// The new upload has a new key; the old ciphertext must not replace it.
func TestBackfill_FileReplacedDuringTheCopyKeepsItsNewObject(t *testing.T) {
	e := newBackfillEnv(t)
	ctx := context.Background()
	data := []byte("deleted and uploaded again")
	hash := e.dbOnly(t, data, core.EncryptionModeServer)
	hook, done := during(func() error {
		if _, err := e.blobs.DeleteReference(ctx, rmAlice, hash); err != nil {
			return err
		}
		_, _, err := e.blobs.SaveWithDedup(ctx, rmAlice, hash, "", int64(len(data)), "text/plain", data, 1, core.EncryptionModeServer)
		return err
	})
	r, err := BackfillObjects(ctx, e.database, &betweenCheckAndWrite{e.store, hook}, e.enc, true)
	require.NoError(t, err)
	require.NoError(t, <-done)
	require.True(t, r.Clean())
	require.Equal(t, e.dbBytes(t, hash), e.object(t, hash))
	_, err = e.database.Exec(`UPDATE blobs SET blob = $1`, []byte{})
	require.NoError(t, err)
	got, err := e.blobs.GetFromHash(ctx, hash)
	require.NoError(t, err)
	require.Equal(t, data, got.Blob)
}

type hangingStore struct{ storage.StorageBackend }

func (hangingStore) Put(ctx context.Context, _ string, _ io.Reader, _ int64) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestBackfill_HangingStoreLetsGoOfTheRow(t *testing.T) {
	defer func(d time.Duration) { backfillFileTimeout = d }(backfillFileTimeout)
	backfillFileTimeout = 100 * time.Millisecond
	e := newBackfillEnv(t)
	hash := e.dbOnly(t, []byte("the store hangs"), core.EncryptionModeNone)
	r, err := BackfillObjects(context.Background(), e.database, hangingStore{e.store}, e.enc, true)
	require.NoError(t, err)
	require.Len(t, r.Errors, 1)
	require.Zero(t, r.Copied)
	_, err = e.plain.DeleteReference(context.Background(), rmAlice, hash)
	require.NoError(t, err, "the owner can delete right away")
}
