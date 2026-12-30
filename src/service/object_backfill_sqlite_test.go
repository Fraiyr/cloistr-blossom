package service

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/encryption"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// Some production files exist only in the database's blobs table. The
// backfill copies them into the object store: adding only, verified before
// and after, safe to run twice.

type backfillEnv struct {
	database *sql.DB
	store    storage.StorageBackend
	enc      *encryption.Encryptor
	blobs    core.BlobStorage // with the key: server-side encryption
	plain    core.BlobStorage // without a key: stores bytes as sent
}

func newBackfillEnv(t *testing.T) *backfillEnv {
	t.Helper()
	database, err := db.NewDBWithConfig(db.DBConfig{Driver: "sqlite", DSN: t.TempDir() + "/backfill.sqlite3"}, "../../db/migrations")
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	store, err := storage.NewLocalStorage(t.TempDir())
	require.NoError(t, err)
	enc, err := encryption.NewEncryptor(testKeyA)
	require.NoError(t, err)
	blobs, err := NewBlobService(database, db.New(database), store, enc, "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	// With a key loaded the server encrypts by default, so plain files are
	// saved through a service without one.
	plain, err := NewBlobService(database, db.New(database), store, nil, "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	return &backfillEnv{database: database, store: store, enc: enc, blobs: blobs, plain: plain}
}

// dbOnly saves a file the normal way, then removes its object, leaving the
// database copy as the only one.
func (e *backfillEnv) dbOnly(t *testing.T, data []byte, mode core.EncryptionMode) string {
	t.Helper()
	hash := hashOf(data)
	svc := e.plain
	if mode == core.EncryptionModeServer {
		svc = e.blobs
	}
	_, err := svc.Save(context.Background(), rmAlice, hash, "", int64(len(data)), "text/plain", data, 1, mode)
	require.NoError(t, err)
	require.NoError(t, e.store.Delete(context.Background(), hash))
	return hash
}

func (e *backfillEnv) object(t *testing.T, hash string) []byte {
	t.Helper()
	r, err := e.store.Get(context.Background(), hash)
	require.NoError(t, err)
	defer r.Close()
	b, err := io.ReadAll(r)
	require.NoError(t, err)
	return b
}

func (e *backfillEnv) dbBytes(t *testing.T, hash string) []byte {
	t.Helper()
	var b []byte
	require.NoError(t, e.database.QueryRow(`SELECT blob FROM blobs WHERE hash = $1`, hash).Scan(&b))
	return b
}

func TestBackfillObjects_DryRunWritesNothing(t *testing.T) {
	e := newBackfillEnv(t)
	hash := e.dbOnly(t, []byte("only in the database"), core.EncryptionModeNone)

	r, err := BackfillObjects(context.Background(), e.database, e.store, e.enc, false)
	require.NoError(t, err)
	assert.Equal(t, 1, r.WouldCopy)
	assert.Equal(t, 0, r.Copied)
	exists, err := e.store.Exists(context.Background(), hash)
	require.NoError(t, err)
	assert.False(t, exists)
}

func TestBackfillObjects_CopiesAndIsSafeToRepeat(t *testing.T) {
	e := newBackfillEnv(t)
	plain := e.dbOnly(t, []byte("plain file only in the database"), core.EncryptionModeNone)
	secret := e.dbOnly(t, []byte("server-encrypted file only in the database"), core.EncryptionModeServer)
	kept := hashOf([]byte("already in both places"))
	_, err := e.plain.Save(context.Background(), rmAlice, kept, "", 22, "text/plain", []byte("already in both places"), 1, core.EncryptionModeNone)
	require.NoError(t, err)

	r, err := BackfillObjects(context.Background(), e.database, e.store, e.enc, true)
	require.NoError(t, err)
	assert.Equal(t, 3, r.Total)
	assert.Equal(t, 2, r.Copied)
	assert.Equal(t, 1, r.Present)
	assert.True(t, r.Clean(), "%+v", r)
	// The object is what Save would have written: ciphertext for server mode.
	assert.Equal(t, e.dbBytes(t, plain), e.object(t, plain))
	assert.Equal(t, e.dbBytes(t, secret), e.object(t, secret))
	// And the server still serves the file correctly from either copy.
	got, err := e.blobs.GetFromHash(context.Background(), secret)
	require.NoError(t, err)
	assert.Equal(t, []byte("server-encrypted file only in the database"), got.Blob)

	again, err := BackfillObjects(context.Background(), e.database, e.store, e.enc, true)
	require.NoError(t, err)
	assert.Equal(t, 0, again.Copied, "a second run copies nothing")
	assert.Equal(t, 3, again.Present)
	assert.True(t, again.Clean(), "%+v", again)
}

func TestBackfillObjects_NeverOverwritesAnObject(t *testing.T) {
	e := newBackfillEnv(t)
	hash := e.dbOnly(t, []byte("database copy"), core.EncryptionModeNone)
	other := []byte("a different object under the same name")
	require.NoError(t, e.store.Put(context.Background(), hash, bytes.NewReader(other), int64(len(other))))

	r, err := BackfillObjects(context.Background(), e.database, e.store, e.enc, true)
	require.NoError(t, err)
	assert.Equal(t, 1, r.Present)
	assert.Equal(t, 1, r.PresentDiffers, "reported, not repaired")
	assert.False(t, r.Clean())
	assert.Equal(t, other, e.object(t, hash), "the existing object is left as it was")
	assert.Equal(t, []byte("database copy"), e.dbBytes(t, hash), "the database copy is left as it was")
}

func TestBackfillObjects_SkipsWhatItCannotVerify(t *testing.T) {
	e := newBackfillEnv(t)
	bad := e.dbOnly(t, []byte("bytes that will not match"), core.EncryptionModeNone)
	_, err := e.database.Exec(`UPDATE blobs SET blob = ? WHERE hash = ?`, []byte("tampered"), bad)
	require.NoError(t, err)
	secret := e.dbOnly(t, []byte("encrypted, key not loaded"), core.EncryptionModeServer)
	empty := e.dbOnly(t, []byte("emptied"), core.EncryptionModeNone)
	_, err = e.database.Exec(`UPDATE blobs SET blob = ? WHERE hash = ?`, []byte{}, empty)
	require.NoError(t, err)

	// No encryptor: the server-encrypted file cannot be checked.
	r, err := BackfillObjects(context.Background(), e.database, e.store, nil, true)
	require.NoError(t, err)
	assert.Equal(t, 1, r.SourceMismatch)
	assert.Equal(t, 1, r.CannotVerify)
	assert.Equal(t, 1, r.Empty)
	assert.Equal(t, 0, r.Copied)
	assert.False(t, r.Clean())
	for _, h := range []string{bad, secret, empty} {
		exists, err := e.store.Exists(context.Background(), h)
		require.NoError(t, err)
		assert.False(t, exists)
	}
}

func TestBackfillObjects_ReportNamesNoFile(t *testing.T) {
	e := newBackfillEnv(t)
	hash := e.dbOnly(t, []byte("file whose object store check fails"), core.EncryptionModeNone)
	r, err := BackfillObjects(context.Background(), e.database, failingExists{e.store, hash}, e.enc, true)
	require.NoError(t, err)
	require.Len(t, r.Errors, 1)
	assert.NotContains(t, r.Errors[0], hash)
}

type failingExists struct {
	storage.StorageBackend
	hash string
}

func (f failingExists) Exists(context.Context, string) (bool, error) {
	return false, &storeErr{f.hash}
}

type storeErr struct{ hash string }

func (e *storeErr) Error() string { return "object store unreachable for " + e.hash }
