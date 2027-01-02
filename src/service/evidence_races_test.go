package service

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/metrics"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// betweenQuota runs do after the file was removed and before the report about
// it is closed.
type betweenQuota struct {
	core.QuotaService
	do func()
}

func (q *betweenQuota) DecrementUsage(context.Context, string, int64) error { q.do(); return nil }

// A report moved to csam while an action on it runs is never closed as done
// with nothing kept and nobody told.
func TestActionReport_MovedToCSAMMeanwhile(t *testing.T) {
	_, queries, _, blobs := removalEnv(t)
	ctx := context.Background()
	_, err := saveRm(ctx, blobs, rmAlice)
	require.NoError(t, err)
	quota := &betweenQuota{}
	mod, err := NewModerationService(queries, blobs, quota, zap.NewNop())
	require.NoError(t, err)
	report, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonOther, "")
	require.NoError(t, err)
	quota.do = func() { require.NoError(t, mod.MarkReportCSAM(ctx, report.ID)) }

	outcome, err := mod.ActionReport(ctx, report.ID, core.ReportActionRemoved, "mod")
	require.NoError(t, err)
	require.True(t, outcome.Preserved)
	require.True(t, outcome.FileGone)
	after, err := mod.GetReport(ctx, report.ID)
	require.NoError(t, err)
	require.Equal(t, core.ReportStatusPreserved, after.Status)
	require.Equal(t, 1.0, testutil.ToFloat64(metrics.ReportsPreserved.WithLabelValues("gone")))
	require.Zero(t, testutil.ToFloat64(metrics.ReportsWaitingFileGone), "preserved, no longer waiting")
}

// A decision made for one category does not close a report that has another.
func TestReviewReport_RefusesWhatChanged(t *testing.T) {
	_, queries, _, blobs := removalEnv(t)
	ctx := context.Background()
	_, err := saveRm(ctx, blobs, rmAlice)
	require.NoError(t, err)
	mod, err := NewModerationService(queries, blobs, nil, zap.NewNop())
	require.NoError(t, err)
	report, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonOther, "")
	require.NoError(t, err)
	require.NoError(t, mod.MarkReportCSAM(ctx, report.ID))
	err = mod.ReviewReport(ctx, report.ID, core.ReportReasonOther, core.ReportStatusDismissed, core.ReportActionNone, "mod")
	require.ErrorIs(t, err, core.ErrReportChanged)
	after, err := mod.GetReport(ctx, report.ID)
	require.NoError(t, err)
	require.Equal(t, core.ReportStatusPending, after.Status)
	require.NoError(t, mod.ReviewReport(ctx, report.ID, core.ReportReasonCSAM, core.ReportStatusDismissed, core.ReportActionNone, "mod"))
}

const wrappedKey = "wrapped-key-of-the-file"

// deletedButStored is a file the server encrypted, deleted by its only owner
// while the store did not answer: the record is gone, the bytes are there.
func deletedButStored(t *testing.T) (*removalFixture, core.ModerationService) {
	t.Helper()
	database, queries, _, _ := removalEnv(t)
	f := newRemovalFixture(t, database)
	ctx := context.Background()
	_, err := saveRm(ctx, f.blobs, rmAlice)
	require.NoError(t, err)
	_, err = database.Exec(`UPDATE blobs SET encryption_mode = 'server', encrypted_dek = $1, encryption_nonce = 'n', original_size = 3`, wrappedKey)
	require.NoError(t, err)
	f.store.stuck = true
	_, err = f.blobs.DeleteReference(ctx, rmAlice, rmHash)
	require.NoError(t, err)
	f.store.stuck = false
	_, err = queries.GetStoredBlobMeta(ctx, rmHash)
	require.ErrorIs(t, err, sql.ErrNoRows)
	require.True(t, f.stored(t))
	mod, err := NewModerationService(queries, f.blobs, nil, zap.NewNop())
	require.NoError(t, err)
	return f, mod
}

func count(t *testing.T, database *sql.DB, query string, args ...any) (n int) {
	t.Helper()
	require.NoError(t, database.QueryRow(query, args...).Scan(&n))
	return n
}

// nothingLeft: no row names the file, its uploader or its key any more.
func nothingLeft(t *testing.T, f *removalFixture) {
	t.Helper()
	require.False(t, f.stored(t))
	for _, table := range []string{"blobs", "blob_references", "object_removals"} {
		require.Zero(t, count(t, f.db, `SELECT count(*) FROM `+table), table)
	}
}

func TestReportAfterTheRecordAndBeforeTheBytes(t *testing.T) {
	for _, moved := range []bool{false, true} { // filed as csam, or moved there
		f, mod := deletedButStored(t)
		ctx := context.Background()
		require.Equal(t, 1, count(t, f.db, `SELECT count(*) FROM object_removals WHERE encrypted_dek = $1 AND uploader_pubkey = $2`, wrappedKey, rmAlice))
		reason := core.ReportReasonCSAM
		if moved {
			reason = core.ReportReasonOther
		}
		report, err := mod.CreateReport(ctx, "", rmHash, "", reason, "")
		require.NoError(t, err)
		if moved {
			require.NoError(t, mod.MarkReportCSAM(ctx, report.ID))
		}

		// Kept, with who uploaded it and the key that opens it.
		f.later(t)
		_, err = f.blobs.retryObjectRemovals(ctx)
		require.NoError(t, err)
		require.True(t, f.stored(t))
		meta, err := f.q.GetStoredBlobMeta(ctx, rmHash)
		require.NoError(t, err)
		require.Equal(t, wrappedKey, meta.EncryptedDek.String)
		require.Equal(t, "server", meta.EncryptionMode)
		after, err := mod.GetReport(ctx, report.ID)
		require.NoError(t, err)
		require.Equal(t, rmAlice, after.UploaderPubkey)
		require.Zero(t, testutil.ToFloat64(metrics.ReportsPreserved.WithLabelValues("gone")))

		// Served to nobody, in nobody's list, in nobody's quota.
		served, err := f.blobs.Exists(ctx, rmHash)
		require.NoError(t, err)
		require.False(t, served)
		_, err = f.blobs.GetFromHash(ctx, rmHash)
		require.Error(t, err)
		has, err := f.blobs.HasReference(ctx, rmAlice, rmHash)
		require.NoError(t, err)
		require.False(t, has)
		listed, err := f.q.GetBlobsFromPubkey(ctx, rmAlice)
		require.NoError(t, err)
		require.Empty(t, listed)
		refs, err := f.q.GetBlobReferencesByPubkey(ctx, rmAlice)
		require.NoError(t, err)
		require.Empty(t, refs, "what usage is counted from")

		outcome, err := mod.ActionReport(ctx, report.ID, core.ReportActionRemoved, "mod")
		require.NoError(t, err)
		require.True(t, outcome.Preserved)
		require.False(t, outcome.FileGone)
		require.True(t, f.stored(t))
	}
}

// Dismissed: the delete is carried out at once, without the owner asking again,
// and nothing of it is left.
func TestReportAfterTheRecord_DismissalCarriesTheDeleteOut(t *testing.T) {
	f, mod := deletedButStored(t)
	ctx := context.Background()
	report, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
	require.NoError(t, err)
	require.NoError(t, mod.ReviewReport(ctx, report.ID, core.ReportReasonCSAM, core.ReportStatusDismissed, core.ReportActionNone, "mod"))
	nothingLeft(t, f)
}

// A removal that ended before any report is final: nothing of the file is kept,
// and a later report finds out nothing and raises no reminder.
func TestFinishedRemovalKeepsNothing(t *testing.T) {
	f, mod := deletedButStored(t)
	ctx := context.Background()
	f.later(t)
	_, err := f.blobs.retryObjectRemovals(ctx)
	require.NoError(t, err)
	nothingLeft(t, f)
	report, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
	require.NoError(t, err)
	after, err := mod.GetReport(ctx, report.ID)
	require.NoError(t, err)
	require.Empty(t, after.UploaderPubkey)
	require.Zero(t, testutil.ToFloat64(metrics.ReportsPreserved.WithLabelValues("gone")))
	nothingLeft(t, f)
}

// The server stopped between the store's delete and the end of the removal: the
// key stays with the report, and the reminder comes at once, before a decision.
func TestReportJustAfterTheBytes_KeepsTheKeyAndReminds(t *testing.T) {
	f, mod := deletedButStored(t)
	ctx := context.Background()
	require.NoError(t, f.store.LocalStorage.Delete(ctx, rmHash))
	report, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
	require.NoError(t, err)
	require.Equal(t, 1.0, testutil.ToFloat64(metrics.ReportsPreserved.WithLabelValues("gone")))
	require.Equal(t, 1.0, testutil.ToFloat64(metrics.ReportsWaitingFileGone), "not preserved yet: the two can be told apart")
	require.Equal(t, 1.0, testutil.ToFloat64(metrics.ReportHoldsNeeded))
	require.InDelta(t, float64(time.Now().Add(storageKeeps).Unix()), testutil.ToFloat64(metrics.ReportHoldDue), 5)
	f.later(t)
	_, err = f.blobs.retryObjectRemovals(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count(t, f.db, `SELECT count(*) FROM object_removals WHERE encrypted_dek = $1`, wrappedKey))
	require.Zero(t, count(t, f.db, `SELECT count(*) FROM blobs`), "no record claims a file that is not there")

	require.NoError(t, mod.ReviewReport(ctx, report.ID, core.ReportReasonCSAM, core.ReportStatusDismissed, core.ReportActionNone, "mod"))
	_, err = f.blobs.retryObjectRemovals(ctx)
	require.NoError(t, err)
	nothingLeft(t, f)
}

// A report taken without the lock is marked, and acting on it finds the bytes.
func TestReportWithoutTheLock_IsMarkedAndLookedAtAgain(t *testing.T) {
	f, mod := deletedButStored(t)
	ctx := context.Background()
	s := mod.(*moderationService)
	s.blobService = unlockable{f.blobs}
	report, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "seen it")
	require.NoError(t, err)
	require.Equal(t, 1, count(t, f.db, `SELECT count(*) FROM reports WHERE details = $1 AND uploader_pubkey = $2`, "seen it "+lookAgain, rmAlice))
	s.blobService = f.blobs
	outcome, err := mod.ActionReport(ctx, report.ID, core.ReportActionRemoved, "mod")
	require.NoError(t, err)
	require.False(t, outcome.FileGone)
	require.True(t, f.stored(t))
	meta, err := f.q.GetStoredBlobMeta(ctx, rmHash)
	require.NoError(t, err)
	require.Equal(t, wrappedKey, meta.EncryptedDek.String)
}

// unlockable never gets the lock.
type unlockable struct{ *blobService }

func (u unlockable) withReportLock(ctx context.Context, hash string, file func(*db.Queries, *removedRecord, bool) error) error {
	known, err := u.knownFile(ctx, hash)
	if err != nil {
		return err
	}
	return file(u.queries, known, true)
}

// Alice uploaded first and left; Bob had the file until he deleted it. Both are
// shown, also when the bytes are gone; only Bob is an owner who deleted it now.
func TestReportAfterTheRecord_ShowsTheLastOwner(t *testing.T) {
	for _, bytesGone := range []bool{false, true} {
		database, _, _, _ := removalEnv(t)
		f := newRemovalFixture(t, database)
		ctx := context.Background()
		for _, key := range []string{rmAlice, rmBob} {
			_, err := saveRm(ctx, f.blobs, key)
			require.NoError(t, err)
		}
		_, err := f.blobs.DeleteReference(ctx, rmAlice, rmHash)
		require.NoError(t, err)
		f.store.stuck = true
		_, err = f.blobs.DeleteReference(ctx, rmBob, rmHash)
		require.NoError(t, err)
		f.store.stuck = false
		if bytesGone {
			require.NoError(t, f.store.LocalStorage.Delete(ctx, rmHash))
		}
		mod, err := NewModerationService(f.q, f.blobs, nil, zap.NewNop())
		require.NoError(t, err)
		report, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
		require.NoError(t, err)
		owners, err := mod.ReportedBlobOwners(ctx, report.ID)
		require.NoError(t, err)
		require.Equal(t, []string{rmBob, rmAlice}, owners)
		if !bytesGone {
			require.Equal(t, 1, count(t, f.db, `SELECT count(*) FROM blob_references WHERE pubkey = $1 AND deleted_at IS NOT NULL`, rmBob))
			require.Equal(t, 1, count(t, f.db, `SELECT count(*) FROM blob_references`))
		}
		_, err = mod.ActionReport(ctx, report.ID, core.ReportActionUserBanned, "mod", rmBob)
		require.NoError(t, err, "the last owner can be banned")
	}
}

// Expiry and a moderator's delete take the file from everybody at once: all of
// them are noted, put back hidden, and let go when the report is dismissed.
func TestReportAfterTheRecord_EveryOwnerAtOnce(t *testing.T) {
	database, _, _, _ := removalEnv(t)
	f := newRemovalFixture(t, database)
	ctx := context.Background()
	for _, key := range []string{rmAlice, rmBob} {
		_, err := saveRm(ctx, f.blobs, key)
		require.NoError(t, err)
	}
	f.store.stuck = true
	require.NoError(t, f.blobs.DeleteFromHash(ctx, rmHash))
	f.store.stuck = false
	mod, err := NewModerationService(f.q, f.blobs, nil, zap.NewNop())
	require.NoError(t, err)
	report, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
	require.NoError(t, err)
	require.Equal(t, 2, count(t, f.db, `SELECT count(*) FROM blob_references WHERE deleted_at IS NOT NULL`))
	served, err := f.blobs.Exists(ctx, rmHash)
	require.NoError(t, err)
	require.False(t, served)
	require.NoError(t, mod.ReviewReport(ctx, report.ID, core.ReportReasonCSAM, core.ReportStatusDismissed, core.ReportActionNone, "mod"))
	nothingLeft(t, f)
}

// Reports from outside take the same way as the server's own.
func TestLimitedReportAfterTheRecord(t *testing.T) {
	for _, signed := range []bool{false, true} {
		f, mod := deletedButStored(t)
		ctx := context.Background()
		// Every total is reached: a file whose bytes are still there is not one
		// of the made-up ones, and the first report about it is taken.
		for _, unverified := range []bool{true, false} {
			for i := 0; i < reportsPerHour; i++ {
				_, err := f.db.Exec(`INSERT INTO reports (blob_hash, blob_url, reason, status, created_at, unverified, reporter_addr) VALUES ($1, '', 'csam', 'pending', $2, $3, $1)`,
					fmt.Sprintf("made-up-%d-%v", i, unverified), time.Now().Unix(), unverified)
				require.NoError(t, err)
			}
		}
		var report *core.Report
		var err error
		if signed {
			report, err = mod.CreateSignedReport(ctx, rmBob, "203.0.113.1", rmHash, "", core.ReportReasonCSAM, "")
		} else {
			report, err = mod.CreateUnverifiedReport(ctx, "203.0.113.1", rmHash, "", core.ReportReasonCSAM, "")
		}
		require.NoError(t, err)
		after, err := mod.GetReport(ctx, report.ID)
		require.NoError(t, err)
		require.Equal(t, rmAlice, after.UploaderPubkey)
		meta, err := f.q.GetStoredBlobMeta(ctx, rmHash)
		require.NoError(t, err)
		require.Equal(t, wrappedKey, meta.EncryptedDek.String)
		require.True(t, f.stored(t))
	}
}
