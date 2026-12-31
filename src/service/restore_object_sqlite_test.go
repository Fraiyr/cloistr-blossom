package service

import (
	"context"
	"database/sql"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/encryption"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

func readObject(t *testing.T, store storage.StorageBackend, hash string) []byte {
	t.Helper()
	r, err := store.Get(context.Background(), hash)
	require.NoError(t, err)
	defer r.Close()
	b, err := io.ReadAll(r)
	require.NoError(t, err)
	return b
}

// Uploading a file again must bring back an object that got lost. Otherwise
// the person is told "saved" and still cannot read the file.
func requireUploadRestoresObject(t *testing.T, database *sql.DB, store storage.StorageBackend, blobs core.BlobStorage, mode core.EncryptionMode, content []byte) {
	t.Helper()
	ctx := context.Background()
	hash := hashOf(content)
	save := func(who string) error {
		_, _, err := blobs.SaveWithDedup(ctx, who, hash, "", int64(len(content)), "text/plain", content, 1, mode)
		return err
	}
	row := func() (s string) {
		require.NoError(t, database.QueryRow(`SELECT encryption_mode || coalesce(encrypted_dek, '') || coalesce(encryption_nonce, '') || cast(size AS TEXT) FROM blobs WHERE hash = $1`, hash).Scan(&s))
		return s
	}
	require.NoError(t, save(rmAlice))
	original, before := readObject(t, store, hash), row()

	for _, databaseHasBytes := range []bool{true, false} {
		if !databaseHasBytes {
			_, err := database.Exec(`UPDATE blobs SET blob = $1 WHERE hash = $2`, []byte{}, hash)
			require.NoError(t, err)
		}
		for _, who := range []string{rmAlice, rmBob} { // the owner, then somebody else
			require.NoError(t, store.Delete(ctx, hash))
			require.NoError(t, save(who))
			require.Equal(t, original, readObject(t, store, hash), "byte for byte the original object")
			require.Equal(t, before, row(), "the record stays as it was")
			got, err := blobs.GetFromHash(ctx, hash)
			require.NoError(t, err)
			require.Equal(t, content, got.Blob)
		}
	}
}

func TestUploadAgain_RestoresAMissingObject(t *testing.T) {
	for _, mode := range []core.EncryptionMode{core.EncryptionModeNone, core.EncryptionModeE2E, core.EncryptionModeServer} {
		t.Run(string(mode), func(t *testing.T) {
			database, queries, store, blobs := removalEnv(t)
			if mode == core.EncryptionModeServer {
				enc, err := encryption.NewEncryptor(testKeyA)
				require.NoError(t, err)
				blobs, err = NewBlobService(database, queries, store, enc, "http://test.invalid", zap.NewNop())
				require.NoError(t, err)
			}
			requireUploadRestoresObject(t, database, store, blobs, mode, []byte("uploaded again as "+string(mode)))
		})
	}
}

// Nobody may be told "saved" when it cannot be read afterwards, and nobody
// becomes its owner by that.
func TestUploadAgain_FailsWhenTheObjectCannotBeRestored(t *testing.T) {
	database, queries, local, blobs := removalEnv(t)
	ctx := context.Background()
	content := []byte("cannot be put back")
	hash := hashOf(content)
	save := func(b core.BlobStorage, content []byte) error {
		_, _, err := b.SaveWithDedup(ctx, rmBob, hash, "", int64(len(content)), "text/plain", content, 1, core.EncryptionModeNone)
		return err
	}
	_, _, err := blobs.SaveWithDedup(ctx, rmAlice, hash, "", int64(len(content)), "text/plain", content, 1, core.EncryptionModeNone)
	require.NoError(t, err)
	_, err = database.Exec(`UPDATE blobs SET blob = $1`, []byte{})
	require.NoError(t, err)
	require.NoError(t, local.Delete(ctx, hash))

	full := &breakingStore{StorageBackend: failingPut{local}}
	broken, err := NewBlobService(database, queries, full, nil, "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	require.ErrorIs(t, save(broken, content), core.ErrBlobUnavailable)
	require.ErrorIs(t, save(blobs, []byte("other content here")), core.ErrBlobUnavailable, "content that is not the file")
	exists, err := local.Exists(ctx, hash)
	require.NoError(t, err)
	require.False(t, exists)
	owns, err := blobs.HasReference(ctx, rmBob, hash)
	require.NoError(t, err)
	require.False(t, owns)
	require.NoError(t, save(blobs, content))
}

type failingPut struct{ storage.StorageBackend }

func (failingPut) Put(context.Context, string, io.Reader, int64) error { return io.ErrClosedPipe }
