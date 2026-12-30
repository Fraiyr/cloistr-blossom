package service

import (
	"context"
	"database/sql"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// creditLog records what each key gets back.
type creditLog struct {
	core.QuotaService
	mu     sync.Mutex
	credit map[string]int64
}

func (c *creditLog) DecrementUsage(_ context.Context, pubkey string, n int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.credit == nil {
		c.credit = map[string]int64{}
	}
	c.credit[pubkey] += n
	return nil
}
func (c *creditLog) BanUser(context.Context, string) error { return nil }
func (c *creditLog) IsEnabled() bool                       { return true }

func requireEvidenceIntact(t *testing.T, database *sql.DB, store storage.StorageBackend, owners int) {
	t.Helper()
	require.Equal(t, 1, countRows(t, database, "blobs"), "the record stays")
	require.Equal(t, owners, countRows(t, database, "blob_references"), "who uploaded it stays")
	exists, err := store.Exists(context.Background(), rmHash)
	require.NoError(t, err)
	require.True(t, exists, "the stored object stays")
}

// Every way the server deletes files by itself or for an owner, against a
// preserved file.
func requirePreservedSurvivesEverything(t *testing.T, database *sql.DB, queries *db.Queries, store storage.StorageBackend, blobs core.BlobStorage) {
	t.Helper()
	ctx := context.Background()
	for _, pk := range []string{rmAlice, rmBob} {
		_, err := saveRm(ctx, blobs, pk)
		require.NoError(t, err)
	}
	quota := &creditLog{}
	mod, err := NewModerationService(queries, blobs, quota, zap.NewNop())
	require.NoError(t, err)
	report, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
	require.NoError(t, err)
	for i := 0; i < 2; i++ { // a retry credits nobody twice
		require.NoError(t, mod.ActionReport(ctx, report.ID, core.ReportActionRemoved, rmBob))
	}
	requireEvidenceIntact(t, database, store, 2)
	size := int64(len(rmData))
	require.Equal(t, map[string]int64{rmAlice: size, rmBob: size}, quota.credit, "as for an ordinary removal")

	// The owner, one file and in a batch.
	_, err = blobs.DeleteReference(ctx, rmAlice, rmHash)
	require.ErrorIs(t, err, core.ErrReferenceNotFound)
	batch, err := NewBatchService(blobs, store, quota, nil, nil, core.BatchConfig{MaxDeleteFiles: 5}, "", zap.NewNop())
	require.NoError(t, err)
	resp, err := batch.Delete(ctx, rmAlice, &core.BatchDeleteRequest{Hashes: []string{rmHash}})
	require.NoError(t, err)
	require.Zero(t, resp.SuccessCount)
	requireEvidenceIntact(t, database, store, 2)

	// Direct removal.
	require.Error(t, blobs.DeleteFromHash(ctx, rmHash))
	requireEvidenceIntact(t, database, store, 2)

	// Expiry.
	require.NoError(t, queries.SetBlobExpiration(ctx, db.SetBlobExpirationParams{Hash: rmHash, ExpiresAt: sql.NullInt64{Int64: 1, Valid: true}}))
	expiry := &expirationService{queries: queries, storage: store, quota: quota, config: core.ExpirationConfig{}, log: zap.NewNop()}
	n, err := expiry.cleanupExpiredLocked(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
	requireEvidenceIntact(t, database, store, 2)

	// Clean-up of files without an owner.
	_, err = database.Exec(`DELETE FROM blob_references`)
	require.NoError(t, err)
	gc := &gcService{queries: queries, storage: store, log: zap.NewNop()}
	res, err := gc.deleteOwnerless(ctx, 100)
	require.NoError(t, err)
	require.Zero(t, res.Deleted)
	requireEvidenceIntact(t, database, store, 0)

	require.Equal(t, map[string]int64{rmAlice: size, rmBob: size}, quota.credit, "nothing above credits again")
}

func TestPreserved_SurvivesEveryDeletion(t *testing.T) {
	database, queries, store, blobs := removalEnv(t)
	requirePreservedSurvivesEverything(t, database, queries, store, blobs)
}

func TestPreserved_MirroredCopyIsNotEvicted(t *testing.T) {
	_, queries, _, _ := removalEnv(t)
	ctx := context.Background()
	require.NoError(t, queries.UpsertMirroredMedia(ctx, db.UpsertMirroredMediaParams{
		UrlHash: "u", SourceUrl: "https://example.com/a.png", Status: string(core.MirrorStatusOK),
		Sha256: sql.NullString{String: rmHash, Valid: true}, Size: 10,
	}))
	require.NoError(t, queries.AddRemovedBlob(ctx, db.AddRemovedBlobParams{Hash: rmHash, Reason: "csam", RemovedBy: "m", CreatedAt: 1}))
	rows, err := queries.ListMirroredMediaLRU(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, rows)
	require.NoError(t, queries.DeleteMirroredMedia(ctx, "u"))
	row, err := queries.GetMirroredMedia(ctx, "u")
	require.NoError(t, err)
	require.Equal(t, "https://example.com/a.png", row.SourceUrl, "where it came from is evidence")
}
