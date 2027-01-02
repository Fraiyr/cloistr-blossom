package service

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/metrics"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// stubbornStore refuses to delete while stuck is set. dies panics instead, as
// if the server stopped right there.
type stubbornStore struct {
	*storage.LocalStorage
	stuck, dies bool
}

func (s *stubbornStore) Delete(ctx context.Context, name string) error {
	if s.dies {
		panic("server stopped")
	}
	if s.stuck {
		return errors.New("connection refused")
	}
	return s.LocalStorage.Delete(ctx, name)
}

type removalFixture struct {
	db    *sql.DB
	q     *db.Queries
	store *stubbornStore
	blobs *blobService
}

func newRemovalFixture(t *testing.T, database *sql.DB) *removalFixture {
	t.Helper()
	local, err := storage.NewLocalStorage(t.TempDir())
	require.NoError(t, err)
	f := &removalFixture{db: database, q: db.New(database), store: &stubbornStore{LocalStorage: local}}
	b, err := NewBlobService(database, f.q, f.store, nil, "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	f.blobs = b.(*blobService)
	return f
}

func (f *removalFixture) stored(t *testing.T) bool {
	t.Helper()
	exists, err := f.store.Exists(context.Background(), rmHash)
	require.NoError(t, err)
	return exists
}

// putObject stores bytes under rmHash with no record, as a removal leaves them.
func (f *removalFixture) putObject(t *testing.T) {
	t.Helper()
	require.NoError(t, f.store.Put(context.Background(), rmHash, strings.NewReader("evidence"), 8))
}

// later makes what is on the list old enough for the hourly pass.
func (f *removalFixture) later(t *testing.T) {
	t.Helper()
	_, err := f.db.Exec(`UPDATE object_removals SET since = since - 90000`)
	require.NoError(t, err)
}

func requireUnfinishedDeletesAreFinished(t *testing.T, database *sql.DB) {
	t.Helper()
	ctx := context.Background()
	deletes := map[string]func(*removalFixture) error{
		"owner":              func(f *removalFixture) error { _, err := f.blobs.DeleteReference(ctx, rmAlice, rmHash); return err },
		"moderator or admin": func(f *removalFixture) error { return f.blobs.DeleteFromHash(ctx, rmHash) },
		"expiry": func(f *removalFixture) error {
			if err := f.q.SetBlobExpiration(ctx, db.SetBlobExpirationParams{Hash: rmHash, ExpiresAt: sql.NullInt64{Int64: 1, Valid: true}}); err != nil {
				return err
			}
			s := &expirationService{rawDB: f.db, queries: f.q, storage: f.store, log: zap.NewNop()}
			_, err := s.cleanupExpiredLocked(ctx)
			return err
		},
		"clean-up": func(f *removalFixture) error {
			if _, err := f.db.Exec(`DELETE FROM blob_references`); err != nil {
				return err
			}
			s := &gcService{rawDB: f.db, queries: f.q, storage: f.store, log: zap.NewNop()}
			_, err := s.deleteOwnerless(ctx, 10)
			return err
		},
	}
	for name, del := range deletes {
		for _, dies := range []bool{false, true} {
			f := newRemovalFixture(t, database)
			_, err := saveRm(ctx, f.blobs, rmAlice)
			require.NoError(t, err)
			f.store.stuck, f.store.dies = !dies, dies
			if dies {
				require.Panics(t, func() { _ = del(f) }, name)
			} else {
				require.NoError(t, del(f), name)
			}
			require.Zero(t, countRows(t, database, "blobs"), name)
			require.Equal(t, 1, countRows(t, database, "object_removals"), "%s: on the list", name)
			require.True(t, f.stored(t), name)

			f.store.dies, f.store.stuck = false, true
			f.later(t)
			n, err := f.blobs.retryObjectRemovals(ctx)
			require.Error(t, err)
			require.Zero(t, n)
			require.NoError(t, RefreshObjectRemovalMetrics(ctx, f.q))
			require.EqualValues(t, 1, testutil.ToFloat64(metrics.ObjectRemovalsPending))
			require.Greater(t, testutil.ToFloat64(metrics.ObjectRemovalsOldest), 86400.0, "for the alert")

			f.store.stuck = false
			n, err = f.blobs.retryObjectRemovals(ctx)
			require.NoError(t, err)
			require.Equal(t, 1, n)
			require.False(t, f.stored(t), "%s: the bytes are gone in the end", name)
			require.Zero(t, countRows(t, database, "object_removals"), name)
			require.NoError(t, RefreshObjectRemovalMetrics(ctx, f.q))
			require.Zero(t, testutil.ToFloat64(metrics.ObjectRemovalsOldest))
		}
	}
}

func TestDelete_UnfinishedIsFinishedLater(t *testing.T) {
	database, _, _, _ := removalEnv(t)
	requireUnfinishedDeletesAreFinished(t, database)
}

// The bytes were stored again before the retry: they belong to somebody.
func TestRetry_LeavesAFileStoredAgainAlone(t *testing.T) {
	database, _, _, _ := removalEnv(t)
	f := newRemovalFixture(t, database)
	ctx := context.Background()
	_, err := saveRm(ctx, f.blobs, rmAlice)
	require.NoError(t, err)
	f.store.stuck = true
	_, err = f.blobs.DeleteReference(ctx, rmAlice, rmHash)
	require.NoError(t, err)
	f.store.stuck = false
	_, err = saveRm(ctx, f.blobs, rmBob)
	require.NoError(t, err)
	f.later(t)
	_, err = f.blobs.retryObjectRemovals(ctx)
	require.NoError(t, err)
	require.True(t, f.stored(t))
	require.Zero(t, countRows(t, database, "object_removals"), "nothing is left to do")
	got, err := f.blobs.GetFromHash(ctx, rmHash)
	require.NoError(t, err)
	require.Equal(t, rmData, got.Blob)
}

// A report that comes after the delete, while the bytes are still there.
func TestRetry_LeavesEvidenceAlone(t *testing.T) {
	database, _, _, _ := removalEnv(t)
	f := newRemovalFixture(t, database)
	ctx := context.Background()
	mod, err := NewModerationService(f.q, f.blobs, nil, zap.NewNop())
	require.NoError(t, err)
	_, err = saveRm(ctx, f.blobs, rmAlice)
	require.NoError(t, err)
	f.store.stuck = true
	_, err = f.blobs.DeleteReference(ctx, rmAlice, rmHash)
	require.NoError(t, err)
	f.store.stuck = false
	report, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
	require.NoError(t, err)
	f.later(t)
	for _, when := range []string{"undecided", "preserved"} {
		_, err = f.blobs.retryObjectRemovals(ctx)
		require.NoError(t, err)
		require.NoError(t, removeObject(ctx, f.db, f.q, f.store, rmHash, false))
		require.True(t, f.stored(t), when)
		require.Equal(t, 1, countRows(t, database, "blobs"), "%s: its record is back", when)
		require.Zero(t, countRows(t, database, "object_removals"), "%s: nothing is to be removed any more", when)
		require.NoError(t, RefreshObjectRemovalMetrics(ctx, f.q))
		require.Zero(t, testutil.ToFloat64(metrics.ObjectRemovalsPending), "%s: no alert to delete it", when)
		if when == "undecided" {
			_, err = mod.ActionReport(ctx, report.ID, core.ReportActionRemoved, "m")
			require.NoError(t, err)
		}
	}
}

// A second delete of the same bytes must not be crossed off by the first.
func TestFinish_OnlyTheRemovalThatWasDone(t *testing.T) {
	_, q, _, _ := removalEnv(t)
	ctx := context.Background()
	require.NoError(t, noteRemoval(ctx, q, rmHash, nil, false))
	first, err := q.GetObjectRemovalToken(ctx, rmHash)
	require.NoError(t, err)
	require.NoError(t, noteRemoval(ctx, q, rmHash, nil, false))
	require.NoError(t, q.FinishObjectRemoval(ctx, db.FinishObjectRemovalParams{Hash: rmHash, Token: first}))
	_, err = q.GetObjectRemovalToken(ctx, rmHash)
	require.NoError(t, err, "still to do")
}

func TestLeftBehind_PartsOfADeletedFileGoOnTheList(t *testing.T) {
	database, _, _, _ := removalEnv(t)
	f := newRemovalFixture(t, database)
	ctx := context.Background()
	_, err := saveRm(ctx, f.blobs, rmAlice)
	require.NoError(t, err)
	require.NoError(t, f.blobs.leftBehind(ctx, rmHash))
	require.Zero(t, countRows(t, database, "object_removals"), "the file is still there")
	_, err = f.blobs.DeleteReference(ctx, rmAlice, rmHash)
	require.NoError(t, err)
	part := "hls/" + rmHash + "/master.m3u8"
	require.NoError(t, f.store.Put(ctx, part, strings.NewReader("x"), 1))
	require.NoError(t, f.blobs.leftBehind(ctx, rmHash))
	f.later(t)
	_, err = f.blobs.retryObjectRemovals(ctx)
	require.NoError(t, err)
	exists, err := f.store.Exists(ctx, part)
	require.NoError(t, err)
	require.False(t, exists)
}

func TestOrphans_ReportsEachKindAndChangesNothing(t *testing.T) {
	database, _, _, _ := removalEnv(t)
	dir := t.TempDir()
	local, err := storage.NewLocalStorage(dir)
	require.NoError(t, err)
	q := db.New(database)
	blobs, err := NewBlobService(database, q, local, nil, "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	ctx := context.Background()
	h := func(s string) string { return hashOf([]byte(s)) }
	put := func(name string) { require.NoError(t, local.Put(ctx, name, strings.NewReader("12345"), 5)) }

	_, err = saveRm(ctx, blobs, rmAlice)
	require.NoError(t, err)
	put("subtitles/" + rmHash + "/en.vtt") // belongs to a file on record
	put(h("interrupted save"))
	put("hls/" + h("deleted video") + "/master.m3u8")
	put(h("delete still to do"))
	require.NoError(t, noteRemoval(ctx, q, h("delete still to do"), nil, false))
	put("tus-abc-0-ff")
	put(h("copied from another server"))
	_, err = database.Exec(`INSERT INTO federated_blobs (hash, size, mime_type, status, discovered_at, last_seen_at) VALUES ($1, 5, 'text/plain', 'mirrored', 1, 1)`, h("copied from another server"))
	require.NoError(t, err)
	put("something-else")
	old := time.Now().Add(-48 * time.Hour)
	require.NoError(t, filepath.WalkDir(dir, func(p string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Chtimes(p, old, old)
	}))
	put(h("save running right now"))
	data := []byte("lost object")
	_, _, err = blobs.SaveWithDedup(ctx, rmAlice, hashOf(data), "", int64(len(data)), "text/plain", data, 1, core.EncryptionModeNone)
	require.NoError(t, err)
	require.NoError(t, local.Delete(ctx, hashOf(data)))

	r, err := (&gcService{rawDB: database, queries: q, storage: local, log: zap.NewNop()}).Orphans(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 9, r.Objects)
	require.EqualValues(t, 1, r.Federated)
	require.EqualValues(t, 1, r.Young)
	require.EqualValues(t, 1, r.Unknown)
	require.Equal(t, core.ObjectCount{Count: 1, Bytes: 5, Hashes: []string{h("delete still to do")}}, r.Removals)
	require.EqualValues(t, 2, r.Unexplained.Count)
	require.EqualValues(t, 10, r.Unexplained.Bytes)
	require.ElementsMatch(t, []string{h("interrupted save"), h("deleted video")}, r.Unexplained.Hashes)
	require.Equal(t, []string{hashOf(data)}, r.Missing.Hashes)

	again, err := (&gcService{rawDB: database, queries: q, storage: local, log: zap.NewNop()}).Orphans(ctx)
	require.NoError(t, err)
	require.Equal(t, r, again, "nothing was changed")
}

// With a limit set by the operator, a delete goes through although its report
// is undecided, and must do so on the retry as well.
func TestRetry_RemembersThatADeleteWasOverdue(t *testing.T) {
	database, _, _, _ := removalEnv(t)
	f := newRemovalFixture(t, database)
	f.blobs.setUndecidedReportLimit(24 * time.Hour)
	ctx := context.Background()
	mod, err := NewModerationService(f.q, f.blobs, nil, zap.NewNop())
	require.NoError(t, err)
	_, err = saveRm(ctx, f.blobs, rmAlice)
	require.NoError(t, err)
	_, err = mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
	require.NoError(t, err)
	_, err = f.blobs.DeleteReference(ctx, rmAlice, rmHash)
	require.NoError(t, err)
	_, err = database.Exec(`UPDATE blob_references SET deleted_at = 1`)
	require.NoError(t, err)
	// Made well before the removal is first tried, as an overdue one is.
	_, err = database.Exec(`UPDATE reports SET created_at = created_at - 200000`)
	require.NoError(t, err)
	f.store.stuck = true
	_, err = f.blobs.CarryOutHeldDeletions(ctx)
	require.NoError(t, err)
	require.True(t, f.stored(t))
	f.store.stuck = false
	f.later(t)
	n, err := f.blobs.retryObjectRemovals(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.False(t, f.stored(t))
	require.Zero(t, countRows(t, database, "object_removals"))
}

// Each refusal can take its full time limit.
func TestRetry_StopsWhenTheStoreRefusesEverything(t *testing.T) {
	database, _, _, _ := removalEnv(t)
	f := newRemovalFixture(t, database)
	ctx := context.Background()
	for i := 0; i < 3*maxRefusals; i++ {
		require.NoError(t, noteRemoval(ctx, f.q, hashOf([]byte{byte(i)}), nil, false))
	}
	f.later(t)
	f.store.stuck = true
	n, err := f.blobs.retryObjectRemovals(ctx)
	require.ErrorContains(t, err, "stopped early")
	require.Zero(t, n)
	var tried int
	require.NoError(t, database.QueryRow(`SELECT COUNT(*) FROM object_removals WHERE attempts > 0`).Scan(&tried))
	require.Equal(t, maxRefusals, tried)
	f.store.stuck = false
	n, err = f.blobs.retryObjectRemovals(ctx)
	require.NoError(t, err)
	require.Equal(t, 3*maxRefusals, n, "and all are done once it answers")
}

// No limit is set. A held delete is carried out after its report was
// dismissed, the store refuses, then a NEW csam report comes before the retry:
// the bytes are new evidence and must stay. (cloistr-audit's probe.)
func TestRetry_ANewReportBeforeTheRetryKeepsTheBytes(t *testing.T) {
	database, _, _, _ := removalEnv(t)
	f := newRemovalFixture(t, database)
	ctx := context.Background()
	mod, err := NewModerationService(f.q, f.blobs, nil, zap.NewNop())
	require.NoError(t, err)
	_, err = saveRm(ctx, f.blobs, rmAlice)
	require.NoError(t, err)
	r1, err := mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "")
	require.NoError(t, err)
	_, err = f.blobs.DeleteReference(ctx, rmAlice, rmHash)
	require.NoError(t, err)
	f.store.stuck = true
	require.NoError(t, mod.ReviewReport(ctx, r1.ID, "", core.ReportStatusDismissed, core.ReportActionNone, "m"))
	_, _ = f.blobs.CarryOutHeldDeletions(ctx)
	require.Equal(t, 1, countRows(t, database, "object_removals"), "the refused removal is on the list")
	_, err = mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "new evidence")
	require.NoError(t, err)
	f.store.stuck = false
	f.later(t)
	_, err = f.blobs.retryObjectRemovals(ctx)
	require.NoError(t, err)
	require.True(t, f.stored(t), "the bytes are evidence of the new report")
}

// With a limit set, an overdue removal passes over the undecided report it
// was overdue for, but never one made after it was first tried.
func TestRetry_OverduePassesOverOnlyOlderReports(t *testing.T) {
	database, _, _, _ := removalEnv(t)
	f := newRemovalFixture(t, database)
	ctx := context.Background()
	mod, err := NewModerationService(f.q, f.blobs, nil, zap.NewNop())
	require.NoError(t, err)
	_, err = mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "old, undecided")
	require.NoError(t, err)
	_, err = database.Exec(`UPDATE reports SET created_at = created_at - 100`)
	require.NoError(t, err)
	_, err = database.Exec(`INSERT INTO object_removals (hash, since, token, overdue) VALUES ($1, $2, 1, TRUE)`, rmHash, time.Now().Add(-time.Hour).Unix())
	require.NoError(t, err)
	_, err = database.Exec(`UPDATE reports SET created_at = $1`, time.Now().Add(-2*time.Hour).Unix())
	require.NoError(t, err)
	f.putObject(t)
	_, err = f.blobs.retryObjectRemovals(ctx)
	require.NoError(t, err)
	require.False(t, f.stored(t), "only the old undecided report: carried out")

	_, err = database.Exec(`INSERT INTO object_removals (hash, since, token, overdue) VALUES ($1, $2, 2, TRUE)`, rmHash, time.Now().Add(-time.Hour).Unix())
	require.NoError(t, err)
	f.putObject(t)
	_, err = mod.CreateReport(ctx, "", rmHash, "", core.ReportReasonCSAM, "new")
	require.NoError(t, err)
	_, err = f.blobs.retryObjectRemovals(ctx)
	require.NoError(t, err)
	require.True(t, f.stored(t), "a report made after the first try holds it back")
}
