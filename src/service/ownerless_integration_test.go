//go:build integration

package service

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
)

// The same guarantees on Postgres, where saves really run at the same time.
// All migrations run here, on their own schema.
func TestSave_NoFileWithoutOwner_Postgres(t *testing.T) {
	if integrationDB == nil {
		t.Skip("no Postgres")
	}
	ctx := context.Background()
	_, err := integrationDB.Exec(`CREATE SCHEMA ownerless_test`)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = integrationDB.Exec(`DROP SCHEMA ownerless_test CASCADE`) })
	database, err := db.NewDBWithConfig(db.DBConfig{Driver: "postgres", DSN: integrationDSN + " search_path=ownerless_test"}, "../../db/migrations")
	require.NoError(t, err)
	defer database.Close()
	local, err := storage.NewLocalStorage(t.TempDir())
	require.NoError(t, err)
	store := &breakingStore{StorageBackend: local}
	blobs, err := NewBlobService(database, db.New(database), store, nil, "http://test.invalid", zap.NewNop())
	require.NoError(t, err)

	t.Run("process dying midway", func(t *testing.T) {
		store.onPut = func() error { panic("process stopped") }
		require.Panics(t, func() { _, _ = saveRm(ctx, blobs, rmAlice) })
		store.onPut = nil
		require.Zero(t, countRows(t, database, "blobs"))
		requireUploadAndDeleteWork(t, database, store, blobs)
	})
	t.Run("client gone midway", func(t *testing.T) {
		cctx, hangUp := context.WithCancel(ctx)
		store.onPut = func() error { hangUp(); return nil }
		_, err := saveRm(cctx, blobs, rmAlice)
		require.Error(t, err)
		store.onPut = nil
		requireNothingLeft(t, database, store, blobs)
		requireUploadAndDeleteWork(t, database, store, blobs)
	})
	t.Run("same bytes at once, over and over", func(t *testing.T) {
		for i := 0; i < 40; i++ {
			store.puts = 0
			var wg sync.WaitGroup
			for _, pk := range []string{rmAlice, rmBob, "c3", "d4"} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					added, err := saveRm(ctx, blobs, pk)
					assert.NoError(t, err)
					assert.True(t, added)
				}()
			}
			wg.Wait()
			require.Equal(t, 1, store.puts)
			require.Equal(t, 4, countRows(t, database, "blob_references"))
			for _, pk := range []string{rmAlice, rmBob, "c3", "d4"} {
				_, err := blobs.DeleteReference(ctx, pk, rmHash)
				require.NoError(t, err)
			}
			requireNothingLeft(t, database, store, blobs)
		}
	})
	t.Run("a failed save leaves a rival's bytes alone", func(t *testing.T) {
		cctx, hangUp := context.WithCancel(ctx)
		rival := make(chan error, 1)
		store.onPut = func() error {
			store.onPut = nil
			go func() { _, err := saveRm(ctx, blobs, rmBob); rival <- err }()
			hangUp()
			return nil
		}
		_, err := saveRm(cctx, blobs, rmAlice)
		require.Error(t, err)
		require.NoError(t, <-rival)
		got, err := blobs.GetFromHash(ctx, rmHash)
		require.NoError(t, err)
		require.Equal(t, rmData, got.Blob)
		exists, err := local.Exists(ctx, rmHash)
		require.NoError(t, err)
		require.True(t, exists, "the rival's object must survive the cleanup")
	})
	t.Run("database-only files are copied and their rows let go", func(t *testing.T) {
		_, err := database.Exec(`TRUNCATE blobs, removed_blobs, reports CASCADE`)
		require.NoError(t, err)
		_, err = saveRm(ctx, blobs, rmAlice)
		require.NoError(t, err)
		// rmHash is not the real hash of rmData, so use a file whose hash is.
		data := []byte("kept in the database only")
		_, _, err = blobs.SaveWithDedup(ctx, rmAlice, hashOf(data), "", int64(len(data)), "text/plain", data, 1, "none")
		require.NoError(t, err)
		require.NoError(t, local.Delete(ctx, hashOf(data)))
		dry, err := BackfillObjects(ctx, database, local, nil, false)
		require.NoError(t, err)
		require.Equal(t, 1, dry.WouldCopy)
		require.Equal(t, 1, dry.Present)
		require.Empty(t, dry.Errors)
		done, err := BackfillObjects(ctx, database, local, nil, true)
		require.NoError(t, err)
		require.Equal(t, 1, done.Copied)
		require.True(t, done.Clean())
		again, err := BackfillObjects(ctx, database, local, nil, true)
		require.NoError(t, err)
		require.Zero(t, again.Copied)
		require.Equal(t, 2, again.Present)
		_, err = blobs.DeleteReference(ctx, rmAlice, hashOf(data))
		require.NoError(t, err)
	})
	t.Run("an upload restores a missing object", func(t *testing.T) {
		requireUploadRestoresObject(t, database, local, blobs, "none", []byte("on Postgres"))
	})
	t.Run("unfinished deletes are finished later", func(t *testing.T) {
		_, err := database.Exec(`TRUNCATE blobs, removed_blobs, reports, object_removals CASCADE`)
		require.NoError(t, err)
		requireUnfinishedDeletesAreFinished(t, database)
	})
	t.Run("deletes wait for an undecided report", func(t *testing.T) {
		_, err := database.Exec(`TRUNCATE blobs, removed_blobs, reports CASCADE`)
		require.NoError(t, err)
		requireDeletesWaitForTheReport(t, database, db.New(database), local, blobs)
	})
	t.Run("a delete taken back is noted", func(t *testing.T) {
		_, err := database.Exec(`TRUNCATE blobs, removed_blobs, reports CASCADE`)
		require.NoError(t, err)
		q := db.New(database)
		mod, err := NewModerationService(q, blobs, nil, zap.NewNop())
		require.NoError(t, err)
		_, err = saveRm(ctx, blobs, rmAlice)
		require.NoError(t, err)
		report, err := mod.CreateReport(ctx, "", rmHash, "", "csam", "")
		require.NoError(t, err)
		_, err = blobs.DeleteReference(ctx, rmAlice, rmHash)
		require.NoError(t, err)
		_, err = saveRm(ctx, blobs, rmAlice)
		require.NoError(t, err)
		got, err := mod.OwnerDeletions(ctx, report.ID)
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.NotZero(t, got[0].TakenBackAt)
	})
	t.Run("preserved file survives every deletion", func(t *testing.T) {
		_, err := database.Exec(`TRUNCATE blobs, removed_blobs, reports CASCADE`)
		require.NoError(t, err)
		requirePreservedSurvivesEverything(t, database, db.New(database), local, blobs)
	})
}
