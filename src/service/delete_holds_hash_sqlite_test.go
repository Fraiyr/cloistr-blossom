package service

import (
	"bytes"
	"context"
	"database/sql"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/encryption"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// beforeDelete runs a hook just before the first object is deleted.
type beforeDelete struct {
	storage.StorageBackend
	hook func()
}

func (b *beforeDelete) Delete(ctx context.Context, h string) error {
	if f := b.hook; f != nil {
		b.hook = nil
		f()
	}
	return b.StorageBackend.Delete(ctx, h)
}

// A file is deleted, and the same bytes are uploaded again after the record is
// gone but before the object is. The new upload must keep its object. Found by
// cloistr-audit; it was readable only through the database copy.
func TestDelete_LateObjectRemovalSparesANewUpload(t *testing.T) {
	ctx := context.Background()
	deletes := map[string]func(*testing.T, *sql.DB, *db.Queries, storage.StorageBackend, core.BlobStorage, string){
		"owner": func(t *testing.T, _ *sql.DB, _ *db.Queries, _ storage.StorageBackend, blobs core.BlobStorage, hash string) {
			last, err := blobs.DeleteReference(ctx, rmAlice, hash)
			require.NoError(t, err)
			require.True(t, last)
		},
		"moderator or admin": func(t *testing.T, _ *sql.DB, _ *db.Queries, _ storage.StorageBackend, blobs core.BlobStorage, hash string) {
			require.NoError(t, blobs.DeleteFromHash(ctx, hash))
		},
		"expiry": func(t *testing.T, database *sql.DB, q *db.Queries, store storage.StorageBackend, _ core.BlobStorage, hash string) {
			require.NoError(t, q.SetBlobExpiration(ctx, db.SetBlobExpirationParams{Hash: hash, ExpiresAt: sql.NullInt64{Int64: 1, Valid: true}}))
			s := &expirationService{rawDB: database, queries: q, storage: store, log: zap.NewNop()}
			n, err := s.cleanupExpiredLocked(ctx)
			require.NoError(t, err)
			require.Equal(t, 1, n)
		},
		"clean-up": func(t *testing.T, database *sql.DB, q *db.Queries, store storage.StorageBackend, _ core.BlobStorage, _ string) {
			_, err := database.Exec(`DELETE FROM blob_references`)
			require.NoError(t, err)
			s := &gcService{rawDB: database, queries: q, storage: store, log: zap.NewNop()}
			res, err := s.deleteOwnerless(ctx, 10)
			require.NoError(t, err)
			require.EqualValues(t, 1, res.Deleted)
		},
	}
	for name, del := range deletes {
		t.Run(name, func(t *testing.T) {
			database, queries, local, _ := removalEnv(t)
			store := &beforeDelete{StorageBackend: local}
			enc, err := encryption.NewEncryptor(testKeyA)
			require.NoError(t, err)
			blobs, err := NewBlobService(database, queries, store, enc, "http://test.invalid", zap.NewNop())
			require.NoError(t, err)
			data := []byte("deleted, and uploaded again at once")
			hash := hashOf(data)
			save := func(who string) error {
				_, _, err := blobs.SaveWithDedup(ctx, who, hash, "", int64(len(data)), "text/plain", data, 1, core.EncryptionModeServer)
				return err
			}
			require.NoError(t, save(rmAlice))

			saved := make(chan error, 1)
			store.hook = func() {
				go func() { saved <- save(rmBob) }()
				time.Sleep(200 * time.Millisecond) // long enough to get through if nothing holds it
			}
			del(t, database, queries, store, blobs, hash)
			require.NoError(t, <-saved)

			owned, err := blobs.HasReference(ctx, rmBob, hash)
			require.NoError(t, err)
			require.True(t, owned)
			r, err := local.Get(ctx, hash)
			require.NoError(t, err, "the new upload's object must survive the late delete")
			defer r.Close()
			object, err := io.ReadAll(r)
			require.NoError(t, err)
			var row []byte
			require.NoError(t, database.QueryRow(`SELECT blob FROM blobs WHERE hash = $1`, hash).Scan(&row))
			require.Equal(t, row, object, "and hold the bytes its record can open")
			// As it will be once the database no longer keeps the bytes.
			_, err = database.Exec(`UPDATE blobs SET blob = $1`, []byte{})
			require.NoError(t, err)
			got, err := blobs.GetFromHash(ctx, hash)
			require.NoError(t, err)
			require.Equal(t, data, got.Blob)
		})
	}
}

// What was made from a file goes with it, and only with it.
func TestDelete_TakesConvertedVideoAndSubtitlesAlong(t *testing.T) {
	_, _, store, blobs := removalEnv(t)
	ctx := context.Background()
	_, err := saveRm(ctx, blobs, rmAlice)
	require.NoError(t, err)
	put := func(key string) {
		require.NoError(t, store.Put(ctx, key, bytes.NewReader([]byte("x")), 1))
	}
	other := hashOf([]byte("another file"))
	mine := []string{"hls/" + rmHash + "/master.m3u8", "hls/" + rmHash + "/720p/segment_000.ts", "dash/" + rmHash + "/manifest.mpd", "subtitles/" + rmHash + "/xx.vtt"}
	for _, key := range mine {
		put(key)
	}
	put("subtitles/" + other + "/en.vtt")

	_, err = blobs.DeleteReference(ctx, rmAlice, rmHash)
	require.NoError(t, err)
	for _, key := range mine {
		exists, err := store.Exists(ctx, key)
		require.NoError(t, err)
		require.False(t, exists, key)
	}
	exists, err := store.Exists(ctx, "subtitles/"+other+"/en.vtt")
	require.NoError(t, err)
	require.True(t, exists, "another file's subtitles stay")
}

// A slow object store must not take every database connection.
func TestSave_OnlyAFewWriteAtOnce(t *testing.T) {
	database, queries, local, _ := removalEnv(t)
	entered, release := make(chan struct{}, 10), make(chan struct{})
	store := &breakingStore{StorageBackend: local, onPut: func() error { entered <- struct{}{}; <-release; return nil }}
	service, err := NewBlobService(database, queries, store, nil, "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	blobs := service.(*blobService)
	for i := 0; i < maxConcurrentSaves; i++ {
		blobs.saveSlots <- struct{}{} // busy elsewhere
	}
	busy := testutil.ToFloat64(metrics.SavesBusy)
	done := make(chan error, 1)
	go func() { _, err := saveRm(context.Background(), blobs, rmAlice); done <- err }()
	select {
	case <-entered:
		t.Fatal("a save started although every slot was taken")
	case <-time.After(150 * time.Millisecond):
	}
	_, err = blobs.Exists(context.Background(), rmHash)
	require.NoError(t, err, "reads go on meanwhile")
	// The upload route turns this into 503 with Retry-After.
	select {
	case err := <-done:
		require.ErrorIs(t, err, core.ErrBlobUnavailable, "it gives up after a short wait")
		require.Equal(t, busy+1, testutil.ToFloat64(metrics.SavesBusy), "counted, for the alert")
	case <-time.After(saveSlotWait + 5*time.Second):
		t.Fatal("the save waited without end")
	}
	requireNothingLeft(t, database, local, blobs)
	go func() { _, err := saveRm(context.Background(), blobs, rmAlice); done <- err }()
	<-blobs.saveSlots
	<-entered
	close(release)
	require.NoError(t, <-done)
}
