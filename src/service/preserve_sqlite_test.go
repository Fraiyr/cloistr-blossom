package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"sync"
	"testing"
	"time"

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
		_, err := mod.ActionReport(ctx, report.ID, core.ReportActionRemoved, rmBob)
		require.NoError(t, err)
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
	expiry := &expirationService{rawDB: database, queries: queries, storage: store, quota: quota, config: core.ExpirationConfig{}, log: zap.NewNop()}
	n, err := expiry.cleanupExpiredLocked(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
	requireEvidenceIntact(t, database, store, 2)

	// Clean-up of files without an owner.
	_, err = database.Exec(`DELETE FROM blob_references`)
	require.NoError(t, err)
	gc := &gcService{rawDB: database, queries: queries, storage: store, log: zap.NewNop()}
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

// While a csam report is undecided, deletes look finished and are not.
func requireDeletesWaitForTheReport(t *testing.T, database *sql.DB, queries *db.Queries, store storage.StorageBackend, blobs core.BlobStorage) {
	t.Helper()
	ctx := context.Background()
	quota := &creditLog{}
	mod, err := NewModerationService(queries, blobs, quota, zap.NewNop())
	require.NoError(t, err)
	for _, pk := range []string{rmAlice, rmBob} {
		_, err := saveRm(ctx, blobs, pk)
		require.NoError(t, err)
	}
	report, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
	require.NoError(t, err)
	got, err := mod.GetReport(ctx, report.ID)
	require.NoError(t, err)
	require.Equal(t, rmAlice, got.UploaderPubkey, "the report notes who uploaded it")
	require.EqualValues(t, 1, got.UploadedAt)
	require.EqualValues(t, len(rmData), got.BlobSize)
	require.Equal(t, "text/plain", got.BlobType)

	served := func() bool {
		exists, err := blobs.Exists(ctx, rmHash)
		require.NoError(t, err)
		return exists
	}
	// Alice deletes: gone for her, still Bob's file.
	_, err = blobs.DeleteReference(ctx, rmAlice, rmHash)
	require.NoError(t, err)
	mine, err := blobs.GetFromPubkey(ctx, rmAlice)
	require.NoError(t, err)
	require.Empty(t, mine)
	_, err = blobs.DeleteReference(ctx, rmAlice, rmHash)
	require.ErrorIs(t, err, core.ErrReferenceNotFound, "a second delete finds nothing, so nothing is credited twice")
	require.True(t, served())
	requireEvidenceIntact(t, database, store, 2)

	// It expires: gone for everyone, credited to Bob once, and kept.
	require.NoError(t, queries.SetBlobExpiration(ctx, db.SetBlobExpirationParams{Hash: rmHash, ExpiresAt: sql.NullInt64{Int64: 1, Valid: true}}))
	expiry := &expirationService{rawDB: database, queries: queries, storage: store, quota: quota, log: zap.NewNop()}
	for i := 0; i < 2; i++ {
		n, err := expiry.cleanupExpiredLocked(ctx)
		require.NoError(t, err)
		require.Zero(t, n)
	}
	require.Equal(t, map[string]int64{rmBob: int64(len(rmData))}, quota.credit)
	require.False(t, served())
	require.ErrorIs(t, blobs.DeleteFromHash(ctx, rmHash), core.ErrBlobPreserved)
	left, err := queries.CountExpiredBlobs(ctx, sql.NullInt64{Int64: time.Now().Unix(), Valid: true})
	require.NoError(t, err)
	require.Zero(t, left, "an expired file that waits must not fill every sweep")
	requireEvidenceIntact(t, database, store, 2)

	// However long nobody looks, no timer deletes it.
	_, err = database.Exec(`UPDATE blob_references SET deleted_at = 1`)
	require.NoError(t, err)
	n, err := blobs.CarryOutHeldDeletions(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
	gc := &gcService{rawDB: database, queries: queries, storage: store, log: zap.NewNop()}
	res, err := gc.deleteOwnerless(ctx, 10)
	require.NoError(t, err)
	require.Zero(t, res.Deleted)
	requireEvidenceIntact(t, database, store, 2)
	owners, err := mod.ReportedBlobOwners(ctx, report.ID)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{rmAlice, rmBob}, owners)

	// Bob changes his mind and uploads it again: his, and served.
	require.NoError(t, queries.ClearBlobExpiration(ctx, rmHash))
	added, err := saveRm(ctx, blobs, rmBob)
	require.NoError(t, err)
	require.True(t, added)
	require.True(t, served())

	// A second report keeps it when the first is dismissed.
	second, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
	require.NoError(t, err)
	require.NoError(t, mod.ReviewReport(ctx, report.ID, "", core.ReportStatusDismissed, core.ReportActionNone, "m"))
	requireEvidenceIntact(t, database, store, 2)
	// Dismissed: Alice's delete is carried out now, Bob keeps his file.
	require.NoError(t, mod.ReviewReport(ctx, second.ID, "", core.ReportStatusDismissed, core.ReportActionNone, "m"))
	requireEvidenceIntact(t, database, store, 1)
	require.True(t, served())
	_, err = blobs.DeleteReference(ctx, rmBob, rmHash)
	require.NoError(t, err)
	requireNothingLeft(t, database, store, blobs)
	require.Equal(t, map[string]int64{rmBob: int64(len(rmData))}, quota.credit, "carrying out a delete credits nobody")
}

func TestHeldDeletion_WaitsForTheReport(t *testing.T) {
	database, queries, store, blobs := removalEnv(t)
	requireDeletesWaitForTheReport(t, database, queries, store, blobs)
}

// Only when the operator has set a limit does an undecided report time out,
// and never a preserved one.
func TestHeldDeletion_OperatorLimit(t *testing.T) {
	for _, preserve := range []bool{false, true} {
		database, queries, store, blobs := removalEnv(t)
		blobs.(*blobService).setUndecidedReportLimit(24 * time.Hour)
		ctx := context.Background()
		_, err := saveRm(ctx, blobs, rmAlice)
		require.NoError(t, err)
		mod, err := NewModerationService(queries, blobs, nil, zap.NewNop())
		require.NoError(t, err)
		report, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
		require.NoError(t, err)
		// Made well before the delete is carried out, as an overdue one is.
		_, err = database.Exec(`UPDATE reports SET created_at = created_at - 200000`)
		require.NoError(t, err)
		_, err = blobs.DeleteReference(ctx, rmAlice, rmHash)
		require.NoError(t, err)
		if preserve {
			_, err = mod.ActionReport(ctx, report.ID, core.ReportActionRemoved, "m")
			require.NoError(t, err)
		}
		n, err := blobs.CarryOutHeldDeletions(ctx)
		require.NoError(t, err)
		require.Zero(t, n, "not before the limit")
		_, err = database.Exec(`UPDATE blob_references SET deleted_at = deleted_at - 90000`)
		require.NoError(t, err)
		_, err = blobs.CarryOutHeldDeletions(ctx)
		require.NoError(t, err)
		if preserve {
			requireEvidenceIntact(t, database, store, 1)
		} else {
			requireNothingLeft(t, database, store, blobs)
		}
	}
}

// The limit counts from the newest undecided report: one that came a day before
// the old ones are due has its own full time.
func TestHeldDeletion_LimitCountsFromTheNewestReport(t *testing.T) {
	database, queries, store, blobs := removalEnv(t)
	blobs.(*blobService).setUndecidedReportLimit(24 * time.Hour)
	ctx := context.Background()
	_, err := saveRm(ctx, blobs, rmAlice)
	require.NoError(t, err)
	mod, err := NewModerationService(queries, blobs, nil, zap.NewNop())
	require.NoError(t, err)
	_, err = mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "old")
	require.NoError(t, err)
	_, err = blobs.DeleteReference(ctx, rmAlice, rmHash)
	require.NoError(t, err)
	_, err = database.Exec(`UPDATE reports SET created_at = created_at - 200000`)
	require.NoError(t, err)
	_, err = database.Exec(`UPDATE blob_references SET deleted_at = deleted_at - 200000`)
	require.NoError(t, err)
	_, err = mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "new")
	require.NoError(t, err)
	_, err = database.Exec(`UPDATE reports SET created_at = created_at - 3600 WHERE details = 'new'`)
	require.NoError(t, err)

	n, err := blobs.CarryOutHeldDeletions(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
	held, err := store.Exists(ctx, rmHash)
	require.NoError(t, err)
	require.True(t, held, "the new report is an hour old")

	_, err = database.Exec(`UPDATE reports SET created_at = created_at - 90000 WHERE details = 'new'`)
	require.NoError(t, err)
	n, err = blobs.CarryOutHeldDeletions(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	requireNothingLeft(t, database, store, blobs)
}

// The switch for the operator: hidden from the report on, shown again when it
// is dismissed.
func TestReportedFile_HiddenWhileUndecidedIfConfigured(t *testing.T) {
	for _, hide := range []bool{false, true} {
		_, queries, _, blobs := removalEnv(t)
		ctx := context.Background()
		_, err := saveRm(ctx, blobs, rmAlice)
		require.NoError(t, err)
		mod, err := NewModerationService(queries, blobs, nil, zap.NewNop(), HideReportedCSAM(hide))
		require.NoError(t, err)
		visible := func() bool {
			exists, err := blobs.Exists(ctx, rmHash)
			require.NoError(t, err)
			return exists
		}
		first, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
		require.NoError(t, err)
		other, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonAbuse, "")
		require.NoError(t, err)
		require.NoError(t, mod.MarkReportCSAM(ctx, other.ID))
		require.Equal(t, !hide, visible())
		require.NoError(t, mod.ReviewReport(ctx, first.ID, "", core.ReportStatusDismissed, core.ReportActionNone, "m"))
		require.Equal(t, !hide, visible(), "another report is still open")
		require.NoError(t, mod.ReviewReport(ctx, other.ID, "", core.ReportStatusDismissed, core.ReportActionNone, "m"))
		require.True(t, visible())
	}
}

// A scan match is a suspicion; a person decides.
func TestScanMatch_FilesAReportAndPreservesNothing(t *testing.T) {
	mod := newMockModerationService()
	s := &aiModerationService{moderation: mod, log: zap.NewNop(), config: core.AIModerationConfig{}}
	s.reportCSAM(context.Background(), rmHash, []core.ContentDetection{{Category: core.CategoryCSAM, Confidence: 95}})
	require.Empty(t, mod.removedHashes)
	require.Len(t, mod.reports, 1)
	for _, r := range mod.reports {
		require.Equal(t, core.ReportReasonCSAM, r.Reason)
		require.Equal(t, core.ReportStatusPending, r.Status)
	}
}

// Uploading a file again after every owner deleted it must look like a new
// file, although the old one was kept for a report.
func TestHeldDeletion_UploadedAgainLooksNew(t *testing.T) {
	database, queries, store, blobs := removalEnv(t)
	ctx := context.Background()
	_, err := saveRm(ctx, blobs, rmAlice)
	require.NoError(t, err)
	mod, err := NewModerationService(queries, blobs, nil, zap.NewNop())
	require.NoError(t, err)
	_, err = mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
	require.NoError(t, err)
	require.NoError(t, queries.SetBlobExpiration(ctx, db.SetBlobExpirationParams{Hash: rmHash, ExpiresAt: sql.NullInt64{Int64: 5, Valid: true}}))
	expiry := &expirationService{rawDB: database, queries: queries, storage: store, log: zap.NewNop()}
	_, err = expiry.cleanupExpiredLocked(ctx)
	require.NoError(t, err)

	got, added, err := blobs.SaveWithDedup(ctx, rmAlice, rmHash, "", int64(len(rmData)), "text/markdown", rmData, 900, core.EncryptionModeNone)
	require.NoError(t, err)
	require.True(t, added)
	check := func(what string, b *core.Blob) {
		t.Helper()
		require.EqualValues(t, 900, b.Uploaded, what)
		require.Equal(t, "text/markdown", b.Type, what)
	}
	check("the answer", got)
	list, err := blobs.GetFromPubkey(ctx, rmAlice)
	require.NoError(t, err)
	require.Len(t, list, 1)
	check("the list", list[0])
	page, err := blobs.GetFromPubkeyWithFilter(ctx, rmAlice, &core.BlobFilter{TypePrefix: "text/mark", Since: 800})
	require.NoError(t, err)
	require.Len(t, page.Blobs, 1)
	check("the filtered list", page.Blobs[0])
	served, err := blobs.GetFromHash(ctx, rmHash)
	require.NoError(t, err)
	check("the download", served)
	head, err := blobs.GetDescriptor(ctx, rmHash)
	require.NoError(t, err)
	check("the head", head)

	_, err = expiry.cleanupExpiredLocked(ctx)
	require.NoError(t, err)
	exists, err := blobs.Exists(ctx, rmHash)
	require.NoError(t, err)
	require.True(t, exists, "the old expiry must not take the new upload")

	var created int64
	var typ string
	require.NoError(t, database.QueryRow(`SELECT created, type FROM blobs`).Scan(&created, &typ))
	require.EqualValues(t, 1, created, "the record keeps the first upload")
	require.Equal(t, "text/plain", typ)

	// Another owner joining changes nothing people see.
	joined, _, err := blobs.SaveWithDedup(ctx, rmBob, rmHash, "", int64(len(rmData)), "text/plain", rmData, 950, core.EncryptionModeNone)
	require.NoError(t, err)
	check("a second owner", joined)
}

type unreachableFor struct {
	storage.StorageBackend
	hash string
}

func (u *unreachableFor) Exists(ctx context.Context, hash string) (bool, error) {
	if u.hash == "*" || u.hash == hash {
		return false, errors.New("connection refused")
	}
	return u.StorageBackend.Exists(ctx, hash)
}

// With the object store down nothing is half done, and one bad entry does not
// stop the others.
func TestCarryOutHeldDeletions_StoreDown(t *testing.T) {
	database, queries, local, _ := removalEnv(t)
	store := &unreachableFor{StorageBackend: local}
	blobs, err := NewBlobService(database, queries, store, nil, "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	ctx := context.Background()
	var hashes []string
	for _, text := range []string{"one", "two", "three"} {
		data := []byte(text)
		hashes = append(hashes, hashOf(data))
		_, _, err := blobs.SaveWithDedup(ctx, rmAlice, hashOf(data), "", int64(len(data)), "text/plain", data, 1, core.EncryptionModeNone)
		require.NoError(t, err)
	}
	_, err = database.Exec(`UPDATE blob_references SET deleted_at = 1`) // waited for a report, now dismissed
	require.NoError(t, err)

	store.hash = "*"
	n, err := blobs.CarryOutHeldDeletions(ctx)
	require.Error(t, err)
	require.Zero(t, n)
	require.Equal(t, 3, countRows(t, database, "blobs"))
	require.Equal(t, 3, countRows(t, database, "blob_references"))

	store.hash = hashes[0]
	n, err = blobs.CarryOutHeldDeletions(ctx)
	require.Error(t, err)
	require.Equal(t, 2, n)
	store.hash = ""
	n, err = blobs.CarryOutHeldDeletions(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Zero(t, countRows(t, database, "blobs"))
}

// The report keeps the fact that an owner deleted the file and took it back.
func TestOwnerDeletions_AreNotedForTheReport(t *testing.T) {
	database, queries, _, blobs := removalEnv(t)
	ctx := context.Background()
	mod, err := NewModerationService(queries, blobs, nil, zap.NewNop())
	require.NoError(t, err)
	_, err = saveRm(ctx, blobs, rmAlice)
	require.NoError(t, err)
	report, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
	require.NoError(t, err)
	_, err = blobs.DeleteReference(ctx, rmAlice, rmHash)
	require.NoError(t, err)
	_, err = saveRm(ctx, blobs, rmAlice)
	require.NoError(t, err)
	_, err = saveRm(ctx, blobs, rmBob)
	require.NoError(t, err)
	_, err = blobs.DeleteReference(ctx, rmBob, rmHash)
	require.NoError(t, err)

	got, err := mod.OwnerDeletions(ctx, report.ID)
	require.NoError(t, err)
	require.Len(t, got, 2)
	byKey := map[string]core.OwnerDeletion{got[0].Pubkey: got[0], got[1].Pubkey: got[1]}
	require.NotZero(t, byKey[rmAlice].DeletedAt)
	require.NotZero(t, byKey[rmAlice].TakenBackAt)
	require.NotZero(t, byKey[rmBob].DeletedAt)
	require.Zero(t, byKey[rmBob].TakenBackAt)

	require.NoError(t, mod.ReviewReport(ctx, report.ID, "", core.ReportStatusDismissed, core.ReportActionNone, "m"))
	require.Zero(t, countRows(t, database, "taken_back_deletions"), "a dismissed report leaves no trace of the owner")
}

func TestCleanUp_SparesAnOwnerlessFileWithAnUndecidedReport(t *testing.T) {
	database, queries, store, blobs := removalEnv(t)
	ctx := context.Background()
	_, err := saveRm(ctx, blobs, rmAlice)
	require.NoError(t, err)
	mod, err := NewModerationService(queries, blobs, nil, zap.NewNop())
	require.NoError(t, err)
	report, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
	require.NoError(t, err)
	_, err = database.Exec(`DELETE FROM blob_references`)
	require.NoError(t, err)
	gc := &gcService{rawDB: database, queries: queries, storage: store, log: zap.NewNop()}
	res, err := gc.deleteOwnerless(ctx, 10)
	require.NoError(t, err)
	require.Zero(t, res.Deleted)
	requireEvidenceIntact(t, database, store, 0)
	require.NoError(t, mod.ReviewReport(ctx, report.ID, "", core.ReportStatusDismissed, core.ReportActionNone, "m"))
	res, err = gc.deleteOwnerless(ctx, 10)
	require.NoError(t, err)
	require.EqualValues(t, 1, res.Deleted)
}

// A file that was already deleted when its report was preserved needs a storage
// hold within 14 days of the report at most; the reminder lasts until then, or
// until somebody records the hold.
func TestStorageHold_ReminderUntilRecordedOrOver(t *testing.T) {
	database, queries, _, blobs := removalEnv(t)
	ctx := context.Background()
	mod, err := NewModerationService(queries, blobs, nil, zap.NewNop())
	require.NoError(t, err)
	due := func() float64 {
		require.NoError(t, mod.RefreshReportMetrics(ctx))
		if testutil.ToFloat64(metrics.ReportHoldsNeeded) == 0 {
			return 0
		}
		return testutil.ToFloat64(metrics.ReportHoldDue)
	}
	report, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
	require.NoError(t, err)
	require.ErrorIs(t, mod.RecordStorageHold(ctx, report.ID, "m"), core.ErrReportNotPreserved)
	_, err = mod.ActionReport(ctx, report.ID, core.ReportActionRemoved, "m")
	require.NoError(t, err)
	decided, err := mod.GetReport(ctx, report.ID)
	require.NoError(t, err)
	require.Equal(t, float64(decided.ReviewedAt+14*86400), due())

	const day = 86400
	set := func(created, reviewed int64) {
		_, err := database.Exec(`UPDATE reports SET created_at = $1, reviewed_at = $2`, created, reviewed)
		require.NoError(t, err)
	}
	now := time.Now().Unix()
	set(now-13*day, now-12*day)
	require.Equal(t, float64(now+2*day), due(), "counted from the decision, not the filing")
	set(now-16*day, now-15*day)
	require.Zero(t, due(), "over: storage has let go of it")
	// Filed as something else three weeks ago, changed to csam and decided
	// today: the owner may have deleted it in between, which nothing held
	// back, so storage may keep it for 14 more days and it needs a reminder.
	set(now-21*day, now)
	require.Equal(t, float64(now+14*day), due(), "a report older than 14 days, decided today")

	set(now-2*day, now-day/2)
	require.NotZero(t, due())
	require.NoError(t, mod.RecordStorageHold(ctx, report.ID, "m"))
	require.NoError(t, mod.RecordStorageHold(ctx, report.ID, "someone else"), "twice is harmless")
	require.Zero(t, due())
	got, err := mod.GetReport(ctx, report.ID)
	require.NoError(t, err)
	require.NotZero(t, got.HoldSetAt)
	require.Equal(t, core.ReportStatusPreserved, got.Status)
	var by string
	require.NoError(t, database.QueryRow(`SELECT hold_set_by FROM reports`).Scan(&by))
	require.Equal(t, "m", by)
}

// The delete statement itself refuses, not only the list it works from.
func TestDeleteOwnerlessBlob_RefusesAnUndecidedReport(t *testing.T) {
	database, queries, _, blobs := removalEnv(t)
	ctx := context.Background()
	_, err := saveRm(ctx, blobs, rmAlice)
	require.NoError(t, err)
	mod, err := NewModerationService(queries, blobs, nil, zap.NewNop())
	require.NoError(t, err)
	_, err = mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
	require.NoError(t, err)
	_, err = database.Exec(`DELETE FROM blob_references`)
	require.NoError(t, err)
	_, err = queries.DeleteOwnerlessBlob(ctx, rmHash)
	require.ErrorIs(t, err, sql.ErrNoRows)
	require.Equal(t, 1, countRows(t, database, "blobs"))
}

// A flood of open reports must not push a preserved one out of the bounded
// alert list: preserved ones come first.
func TestListCSAMAlerts_PreservedFirst(t *testing.T) {
	database, queries, _, blobs := removalEnv(t)
	ctx := context.Background()
	mod, err := NewModerationService(queries, blobs, nil, zap.NewNop())
	require.NoError(t, err)
	for i := 0; i < 3; i++ {
		_, err := mod.CreateReport(ctx, "", fmt.Sprintf("%064x", i+1), "", core.ReportReasonCSAM, "")
		require.NoError(t, err)
	}
	last, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
	require.NoError(t, err)
	_, err = mod.ActionReport(ctx, last.ID, core.ReportActionRemoved, "m")
	require.NoError(t, err)
	rows, err := queries.ListCSAMAlerts(ctx, sql.NullInt64{Int64: time.Now().Add(-storageKeeps).Unix(), Valid: true})
	require.NoError(t, err)
	require.Len(t, rows, 4)
	require.Equal(t, last.ID, rows[0].ID, "the preserved report, filed last, is listed first")
	_ = database
}
