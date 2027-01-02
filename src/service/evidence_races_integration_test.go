//go:build integration

package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// slowStore stops in the middle of deleting a file until it may go on.
type slowStore struct {
	*storage.LocalStorage
	deleting, goOn chan struct{}
}

func (s *slowStore) Delete(ctx context.Context, name string) error {
	if name == rmHash {
		close(s.deleting)
		<-s.goOn
	}
	return s.LocalStorage.Delete(ctx, name)
}

// A report and a removal of the same file, really at the same time.
func TestReportWhileTheStoreDeletes_Postgres(t *testing.T) {
	if integrationDB == nil {
		t.Skip("no Postgres")
	}
	oldWait := reportLockWait
	t.Cleanup(func() { reportLockWait = oldWait })
	for name, c := range map[string]struct {
		wait   time.Duration
		marked bool
	}{"waits": {10 * time.Second, false}, "takes too long": {300 * time.Millisecond, true}} {
		t.Run(name, func(t *testing.T) {
			reportLockWait = c.wait
			_, err := integrationDB.Exec(`DROP SCHEMA IF EXISTS evidence_test CASCADE; CREATE SCHEMA evidence_test`)
			require.NoError(t, err)
			database, err := db.NewDBWithConfig(db.DBConfig{Driver: "postgres", DSN: integrationDSN + " search_path=evidence_test"}, "../../db/migrations")
			require.NoError(t, err)
			t.Cleanup(func() {
				database.Close()
				_, _ = integrationDB.Exec(`DROP SCHEMA evidence_test CASCADE`)
			})
			ctx := context.Background()
			local, err := storage.NewLocalStorage(t.TempDir())
			require.NoError(t, err)
			store := &slowStore{LocalStorage: local, deleting: make(chan struct{}), goOn: make(chan struct{})}
			queries := db.New(database)
			blobs, err := NewBlobService(database, queries, store, nil, "http://test.invalid", zap.NewNop())
			require.NoError(t, err)
			mod, err := NewModerationService(queries, blobs, nil, zap.NewNop())
			require.NoError(t, err)
			_, err = saveRm(ctx, blobs, rmAlice)
			require.NoError(t, err)
			_, err = database.Exec(`UPDATE blobs SET encryption_mode = 'server', encrypted_dek = $1`, wrappedKey)
			require.NoError(t, err)

			deleted := make(chan error, 1)
			go func() { _, err := blobs.DeleteReference(ctx, rmAlice, rmHash); deleted <- err }()
			<-store.deleting
			type filed struct {
				r   *core.Report
				err error
			}
			reported := make(chan filed, 1)
			go func() {
				r, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
				reported <- filed{r, err}
			}()
			// Other files are not held up.
			other, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			_, err = mod.CreateReport(other, "", wrappedKey, "", core.ReportReasonCSAM, "")
			require.NoError(t, err)

			var got filed
			if c.marked {
				got = <-reported // although the store is still at it
				close(store.goOn)
			} else {
				select {
				case <-reported:
					t.Fatal("the report did not wait for the removal")
				case <-time.After(300 * time.Millisecond):
				}
				close(store.goOn)
				got = <-reported
			}
			require.NoError(t, got.err)
			require.NoError(t, <-deleted)

			after, err := mod.GetReport(ctx, got.r.ID)
			require.NoError(t, err)
			require.Equal(t, rmAlice, after.UploaderPubkey)
			if c.marked {
				require.Equal(t, lookAgain, after.Details)
				return
			}
			require.Empty(t, after.Details)
			require.Equal(t, 1, count(t, database, `SELECT count(*) FROM object_removals WHERE encrypted_dek = $1`, wrappedKey), "the key stays with the report")
			require.Zero(t, count(t, database, `SELECT count(*) FROM blobs`))
		})
	}
}

// A delete by a moderator, by expiry or by the clean-up that meets a report
// just being filed waits for it, and then sees it.
func TestDeleteWhileAReportIsFiled_Postgres(t *testing.T) {
	if integrationDB == nil {
		t.Skip("no Postgres")
	}
	_, err := integrationDB.Exec(`DROP SCHEMA IF EXISTS filed_test CASCADE; CREATE SCHEMA filed_test`)
	require.NoError(t, err)
	database, err := db.NewDBWithConfig(db.DBConfig{Driver: "postgres", DSN: integrationDSN + " search_path=filed_test"}, "../../db/migrations")
	require.NoError(t, err)
	t.Cleanup(func() {
		database.Close()
		_, _ = integrationDB.Exec(`DROP SCHEMA filed_test CASCADE`)
	})
	ctx := context.Background()
	local, err := storage.NewLocalStorage(t.TempDir())
	require.NoError(t, err)
	queries := db.New(database)
	stored, err := NewBlobService(database, queries, local, nil, "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	blobs := stored.(*blobService)
	_, err = saveRm(ctx, blobs, rmAlice)
	require.NoError(t, err)

	deleted := make(chan error, 1)
	require.NoError(t, blobs.withReportLock(ctx, rmHash, func(q *db.Queries, _ *db.GetStoredBlobMetaRow, _ bool) error {
		if _, err := q.CreateReport(ctx, db.CreateReportParams{BlobHash: rmHash, Reason: string(core.ReportReasonCSAM), CreatedAt: 1}); err != nil {
			return err
		}
		go func() { deleted <- blobs.DeleteFromHash(ctx, rmHash) }()
		time.Sleep(300 * time.Millisecond) // the delete now waits for this report
		return nil
	}))
	require.ErrorIs(t, <-deleted, core.ErrBlobPreserved)
	_, err = queries.GetStoredBlobMeta(ctx, rmHash)
	require.NoError(t, err, "the record is still there")
	exists, err := local.Exists(ctx, rmHash)
	require.NoError(t, err)
	require.True(t, exists)
}
