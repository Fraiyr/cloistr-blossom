package db

import (
	"context"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

func TestMigration_GivesOwnerlessFilesBackToTheirUploader(t *testing.T) {
	cfg := DBConfig{Driver: "sqlite", DSN: t.TempDir() + "/owners.sqlite3"}
	database, err := NewDBWithConfig(cfg, "migrations")
	require.NoError(t, err)
	ctx := context.Background()
	q := New(database)
	for hash, uploader := range map[string]string{"left": "alice", "owned": "alice", "nokey": "", "removed": "alice"} {
		_, err := q.InsertBlob(ctx, InsertBlobParams{Pubkey: uploader, Hash: hash, Type: "text/plain", Size: 1, Blob: []byte("x"), Created: 7, EncryptionMode: "none", RefCount: 1})
		require.NoError(t, err)
	}
	// bob owns this one; its uploader gave it up and must not get it back.
	_, err = q.CreateBlobReference(ctx, CreateBlobReferenceParams{Pubkey: "bob", Hash: "owned", Created: 8})
	require.NoError(t, err)
	require.NoError(t, q.AddRemovedBlob(ctx, AddRemovedBlobParams{Hash: "removed", Reason: "test", RemovedBy: "test", CreatedAt: 1}))

	// As on a server that has not run this migration yet.
	res, err := database.Exec(`DELETE FROM gorp_migrations WHERE id = '21_restore_missing_owners.sql'`)
	require.NoError(t, err)
	n, err := res.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.NoError(t, database.Close())
	database, err = NewDBWithConfig(cfg, "migrations")
	require.NoError(t, err)
	defer database.Close()
	q = New(database)

	owners := func(hash string) (out []string) {
		refs, err := q.GetBlobReferencesByHash(ctx, hash)
		require.NoError(t, err)
		for _, r := range refs {
			out = append(out, r.Pubkey)
		}
		return out
	}
	require.Equal(t, []string{"alice"}, owners("left"))
	require.Equal(t, []string{"bob"}, owners("owned"))
	require.Empty(t, owners("nokey"))
	require.Empty(t, owners("removed"))
	mine, err := q.GetBlobsFromPubkey(ctx, "alice")
	require.NoError(t, err)
	require.Len(t, mine, 1, "the file is back in the uploader's list")
	require.EqualValues(t, 7, mine[0].Created)
}
