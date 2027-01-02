package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/metrics"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	"go.uber.org/zap"
)

type moderationService struct {
	queries      *db.Queries
	blobService  core.BlobStorage
	quotaService core.QuotaService
	log          *zap.Logger
	// hideReported hides a file from everyone from the moment a csam report
	// about it is filed (config moderation.hide_reported_csam).
	hideReported bool

	metricsMu sync.Mutex
}

// ModerationOption changes how the moderation service behaves.
type ModerationOption func(*moderationService)

// HideReportedCSAM hides a file while a csam report about it is open.
func HideReportedCSAM(on bool) ModerationOption {
	return func(s *moderationService) { s.hideReported = on }
}

// NewModerationService creates a new moderation service.
func NewModerationService(
	queries *db.Queries,
	blobService core.BlobStorage,
	quotaService core.QuotaService,
	log *zap.Logger,
	opts ...ModerationOption,
) (core.ModerationService, error) {
	s := &moderationService{
		queries:      queries,
		blobService:  blobService,
		quotaService: quotaService,
		log:          log,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s, nil
}

// CreateReport creates a new report.
func (s *moderationService) CreateReport(ctx context.Context, reporterPubkey, blobHash, blobURL string, reason core.ReportReason, details string) (*core.Report, error) {
	var reporterPubkeyNull sql.NullString
	if reporterPubkey != "" {
		reporterPubkeyNull = sql.NullString{String: reporterPubkey, Valid: true}
	}

	var detailsNull sql.NullString
	if details != "" {
		detailsNull = sql.NullString{String: details, Valid: true}
	}

	params := db.CreateReportParams{
		ReporterPubkey: reporterPubkeyNull,
		// Blobs are stored under lowercase hashes; a report filed in uppercase
		// would otherwise put a hash on the removed list that matches nothing.
		BlobHash:  strings.ToLower(blobHash),
		BlobUrl:   blobURL,
		Reason:    string(reason),
		Details:   detailsNull,
		CreatedAt: time.Now().Unix(),
	}
	var dbReport db.Report
	create := func(q *db.Queries) (int32, error) {
		var err error
		dbReport, err = q.CreateReport(ctx, params)
		return dbReport.ID, err
	}
	var err error
	if reason == core.ReportReasonCSAM {
		err = s.storeCSAM(ctx, params.BlobHash, create)
	} else {
		_, err = create(s.queries)
	}
	if err != nil {
		return nil, err
	}
	if reason == core.ReportReasonCSAM {
		s.enterCSAM(ctx, dbReport.ID, dbReport.BlobHash)
	}

	return s.dbReportToCore(dbReport), nil
}

// storeCSAM runs store, which files a csam report or moves one into that
// category and returns its id, under the lock on the file, and notes in the
// report who uploaded the file while that is known.
func (s *moderationService) storeCSAM(ctx context.Context, blobHash string, store func(*db.Queries) (int32, error)) error {
	file := func(q *db.Queries, known *removedRecord, unlocked bool) error {
		id, err := store(q)
		if err != nil || known == nil {
			return err
		}
		if unlocked {
			if err := q.AddReportNote(ctx, db.AddReportNoteParams{ID: id, Note: lookAgain}); err != nil {
				return fmt.Errorf("mark the report: %w", err)
			}
		}
		if err := q.NoteReportedFile(ctx, db.NoteReportedFileParams{
			ID:             id,
			UploaderPubkey: sql.NullString{String: known.Pubkey, Valid: true},
			UploadedAt:     sql.NullInt64{Int64: known.Created, Valid: true},
			BlobSize:       sql.NullInt64{Int64: known.Size, Valid: true},
			BlobType:       sql.NullString{String: known.Type, Valid: true},
		}); err != nil {
			return fmt.Errorf("note the uploader: %w", err)
		}
		return nil
	}
	if locker, ok := s.blobService.(reportLocker); ok {
		return locker.withReportLock(ctx, strings.ToLower(blobHash), file)
	}
	return file(s.queries, nil, false)
}

// enterCSAM does what a report entering the csam category needs: note who
// uploaded the file while that is known, hide it if so configured, and raise
// the alert. The report itself is already stored, so a failure here is logged
// and must not turn the reporter away. The report id is all the log may carry:
// no hash, key or address.
func (s *moderationService) enterCSAM(ctx context.Context, id int32, blobHash string) {
	s.log.Warn("csam report needs review", zap.Int32("report_id", id))
	if err := s.queries.SnapshotReportedBlob(ctx, id); err != nil {
		s.log.Error("could not note the uploader in the report", zap.Int32("report_id", id), zap.Error(err))
	}
	if s.hideReported {
		if err := s.queries.HideReportedBlob(ctx, db.HideReportedBlobParams{
			Hash:      strings.ToLower(blobHash),
			ReportID:  sql.NullInt32{Int32: id, Valid: true},
			CreatedAt: time.Now().Unix(),
		}); err != nil {
			s.log.Error("could not hide the reported file", zap.Int32("report_id", id), zap.Error(err))
		}
	}
	if err := s.RefreshReportMetrics(ctx); err != nil {
		s.log.Error("could not refresh report metrics", zap.Int32("report_id", id), zap.Error(err))
	}
}

// storageKeeps is how long object storage keeps a deleted file.
const storageKeeps = 14 * 24 * time.Hour

// RefreshReportMetrics sets the alert metrics from the database, so that they
// survive a restart and every replica shows the same.
func (s *moderationService) RefreshReportMetrics(ctx context.Context) error {
	s.metricsMu.Lock()
	defer s.metricsMu.Unlock()
	now := time.Now()
	rows, err := s.queries.ListCSAMAlerts(ctx, sql.NullInt64{Int64: now.Add(-storageKeeps).Unix(), Valid: true})
	if err != nil {
		return fmt.Errorf("list csam reports: %w", err)
	}
	var pending, waitingGone, kept, gone, holds int
	var firstDue int64 // 0: no hold is needed
	remind := func(due time.Time) {
		if now.After(due) {
			return
		}
		holds++
		if firstDue == 0 || due.Unix() < firstDue {
			firstDue = due.Unix()
		}
	}
	for _, row := range rows {
		if row.Status != string(core.ReportStatusPreserved) {
			pending++
			if row.WasHere && !row.HasFile {
				// Deleted in the moment of the report: storage keeps it for 14
				// days, so the hold cannot wait for a decision. Only for a file
				// known to have been here; a hash anybody can make up.
				gone++
				waitingGone++
				remind(time.Unix(row.CreatedAt, 0).Add(storageKeeps))
			}
			continue
		}
		decided := time.Unix(row.ReviewedAt.Int64, 0)
		today := now.Sub(decided) <= 24*time.Hour
		if row.HasFile {
			if today {
				kept++
			}
			continue
		}
		if today {
			gone++
		}
		// When it was deleted is known nowhere, only that it was before the
		// report was decided: a report filed as something else holds
		// nothing, so an owner can delete the file after the report and
		// before it is changed to csam. Counted from the decision, storage
		// keeps it for at most this long, and it needs a hold until then.
		if !row.HoldSetAt.Valid {
			remind(decided.Add(storageKeeps))
		}
	}
	full := 0.0
	for _, kind := range []struct{ unverified, here bool }{{true, true}, {true, false}, {false, true}, {false, false}} {
		n, err := s.queries.CountLimitedCSAMReportsSince(ctx, db.CountLimitedCSAMReportsSinceParams{
			Unverified: kind.unverified, CreatedAt: now.Add(-time.Hour).Unix(), FileHere: kind.here,
		})
		if err != nil {
			return fmt.Errorf("count csam reports: %w", err)
		}
		if n >= reportsPerHour {
			full = 1
		}
	}
	metrics.CSAMReportsFull.Set(full)
	metrics.CSAMReportsPending.Set(float64(pending))
	metrics.ReportsWaitingFileGone.Set(float64(waitingGone))
	metrics.ReportsPreserved.WithLabelValues("kept").Set(float64(kept))
	metrics.ReportsPreserved.WithLabelValues("gone").Set(float64(gone))
	metrics.ReportHoldsNeeded.Set(float64(holds))
	metrics.ReportHoldDue.Set(float64(firstDue))
	metrics.CSAMReportsRefreshed.SetToCurrentTime()
	return nil
}

// GetReport returns a report by ID.
func (s *moderationService) GetReport(ctx context.Context, id int32) (*core.Report, error) {
	dbReport, err := s.queries.GetReport(ctx, id)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, core.ErrReportNotFound
		}
		return nil, err
	}

	return s.dbReportToCore(dbReport), nil
}

// ListPendingReports returns reports awaiting review.
func (s *moderationService) ListPendingReports(ctx context.Context, limit, offset int) ([]*core.Report, error) {
	dbReports, err := s.queries.ListPendingReports(ctx, db.ListPendingReportsParams{
		Limit:  int32(limit),
		Offset: int32(offset),
	})
	if err != nil {
		return nil, err
	}

	reports := make([]*core.Report, len(dbReports))
	for i, r := range dbReports {
		reports[i] = s.dbReportToCore(r)
	}
	return reports, nil
}

// ListAllReports returns all reports.
func (s *moderationService) ListAllReports(ctx context.Context, limit, offset int) ([]*core.Report, error) {
	dbReports, err := s.queries.ListAllReports(ctx, db.ListAllReportsParams{
		Limit:  int32(limit),
		Offset: int32(offset),
	})
	if err != nil {
		return nil, err
	}

	reports := make([]*core.Report, len(dbReports))
	for i, r := range dbReports {
		reports[i] = s.dbReportToCore(r)
	}
	return reports, nil
}

// ListReportsByStatus returns reports with a specific status.
func (s *moderationService) ListReportsByStatus(ctx context.Context, status core.ReportStatus, limit, offset int) ([]*core.Report, error) {
	dbReports, err := s.queries.ListReportsByStatus(ctx, db.ListReportsByStatusParams{
		Status: string(status),
		Limit:  int32(limit),
		Offset: int32(offset),
	})
	if err != nil {
		return nil, err
	}

	reports := make([]*core.Report, len(dbReports))
	for i, r := range dbReports {
		reports[i] = s.dbReportToCore(r)
	}
	return reports, nil
}

// GetReportCountForBlob returns how many times a blob has been reported.
func (s *moderationService) GetReportCountForBlob(ctx context.Context, blobHash string) (int64, error) {
	return s.queries.GetReportCountByBlobHash(ctx, blobHash)
}

// GetPendingReportCount returns the number of pending reports.
func (s *moderationService) GetPendingReportCount(ctx context.Context) (int64, error) {
	return s.queries.GetPendingReportCount(ctx)
}

// ReviewReport marks a report as reviewed with an action.
func (s *moderationService) ReviewReport(ctx context.Context, id int32, seen core.ReportReason, status core.ReportStatus, action core.ReportAction, reviewerPubkey string) error {
	rows, err := s.queries.UpdateReportStatus(ctx, db.UpdateReportStatusParams{
		Status:      string(status),
		ActionTaken: sql.NullString{String: string(action), Valid: true},
		ReviewedBy:  sql.NullString{String: reviewerPubkey, Valid: true},
		ReviewedAt:  sql.NullInt64{Int64: time.Now().Unix(), Valid: true},
		ID:          id,
		Seen:        string(seen),
	})
	if err != nil {
		return err
	}
	if rows == 0 {
		now, err := s.GetReport(ctx, id)
		if err != nil {
			return err
		}
		if now.Status != core.ReportStatusPreserved {
			return core.ErrReportChanged
		}
		return core.ErrReportPreserved
	}
	if status == core.ReportStatusDismissed {
		s.afterDismissal(ctx, id)
	}
	return nil
}

// RecordStorageHold notes that the storage hold for a preserved report is set.
func (s *moderationService) RecordStorageHold(ctx context.Context, id int32, by string) error {
	rows, err := s.queries.SetReportHold(ctx, db.SetReportHoldParams{
		ID:        id,
		HoldSetAt: sql.NullInt64{Int64: time.Now().Unix(), Valid: true},
		HoldSetBy: sql.NullString{String: by, Valid: true},
	})
	if err != nil {
		return err
	}
	if rows == 0 {
		report, err := s.GetReport(ctx, id)
		if err != nil {
			return err
		}
		if report.Status != core.ReportStatusPreserved {
			return core.ErrReportNotPreserved
		}
		return nil // recorded before
	}
	s.log.Info("storage hold recorded", zap.Int32("report_id", id))
	if err := s.RefreshReportMetrics(ctx); err != nil {
		s.log.Warn("could not refresh report metrics", zap.Error(err))
	}
	return nil
}

// afterDismissal lets go of a file no csam report holds any more. The decision
// is already recorded; what fails here is done by the hourly pass.
func (s *moderationService) afterDismissal(ctx context.Context, id int32) {
	report, err := s.GetReport(ctx, id)
	if err != nil || report.Reason != core.ReportReasonCSAM {
		return
	}
	if err := s.queries.ReleaseReportedBlob(ctx, strings.ToLower(report.BlobHash)); err != nil {
		s.log.Error("could not show the file again", zap.Int32("report_id", id), zap.Error(err))
	}
	if err := s.queries.ForgetTakenBackDeletions(ctx, strings.ToLower(report.BlobHash)); err != nil {
		s.log.Warn("could not drop the notes of a dismissed report", zap.Int32("report_id", id), zap.Error(err))
	}
	if _, err := s.blobService.CarryOutHeldDeletions(ctx); err != nil {
		s.log.Warn("held deletions: will be retried", zap.Error(err))
	}
	if err := s.RefreshReportMetrics(ctx); err != nil {
		s.log.Warn("could not refresh report metrics", zap.Error(err))
	}
}

// MarkReportCSAM moves a pending report into the csam category.
func (s *moderationService) MarkReportCSAM(ctx context.Context, id int32) error {
	report, err := s.GetReport(ctx, id)
	if err != nil {
		return err
	}
	if err := s.storeCSAM(ctx, report.BlobHash, func(q *db.Queries) (int32, error) {
		rows, err := q.MarkReportCSAM(ctx, id)
		if err == nil && rows == 0 {
			err = core.ErrReportNotPending
		}
		return id, err
	}); err != nil {
		return err
	}
	if report.Reason != core.ReportReasonCSAM {
		s.enterCSAM(ctx, id, report.BlobHash)
	}
	return nil
}

// GetTransparencyStats returns public moderation statistics.
func (s *moderationService) GetTransparencyStats(ctx context.Context) (*core.TransparencyStats, error) {
	stats, err := s.queries.GetReportStats(ctx)
	if err != nil {
		return nil, err
	}

	blockedCount, err := s.queries.GetBlocklistCount(ctx)
	if err != nil {
		return nil, err
	}

	return &core.TransparencyStats{
		TotalReports:     stats.TotalReports,
		ReportsActioned:  stats.ReportsActioned,
		ReportsDismissed: stats.ReportsDismissed,
		BlobsRemoved:     stats.BlobsRemoved,
		UsersBanned:      blockedCount,
		LastUpdated:      time.Now().Unix(),
	}, nil
}

// IsBlocked checks if a pubkey is blocked.
func (s *moderationService) IsBlocked(ctx context.Context, pubkey string) (bool, error) {
	return s.queries.IsBlocked(ctx, pubkey)
}

// AddToBlocklist blocks a pubkey.
func (s *moderationService) AddToBlocklist(ctx context.Context, pubkey, reason, blockedBy string) (*core.BlocklistEntry, error) {
	entry, err := s.queries.AddToBlocklist(ctx, db.AddToBlocklistParams{
		Pubkey:    pubkey,
		Reason:    reason,
		BlockedBy: blockedBy,
		CreatedAt: time.Now().Unix(),
	})
	if err != nil {
		return nil, err
	}

	return &core.BlocklistEntry{
		Pubkey:    entry.Pubkey,
		Reason:    entry.Reason,
		BlockedBy: entry.BlockedBy,
		CreatedAt: entry.CreatedAt,
	}, nil
}

// RemoveFromBlocklist unblocks a pubkey.
func (s *moderationService) RemoveFromBlocklist(ctx context.Context, pubkey string) error {
	return s.queries.RemoveFromBlocklist(ctx, pubkey)
}

// GetBlocklistEntry returns details about a blocked pubkey.
func (s *moderationService) GetBlocklistEntry(ctx context.Context, pubkey string) (*core.BlocklistEntry, error) {
	entry, err := s.queries.GetBlocklistEntry(ctx, pubkey)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, core.ErrPubkeyBlocked
		}
		return nil, err
	}

	return &core.BlocklistEntry{
		Pubkey:    entry.Pubkey,
		Reason:    entry.Reason,
		BlockedBy: entry.BlockedBy,
		CreatedAt: entry.CreatedAt,
	}, nil
}

// ListBlocklist returns all blocked pubkeys.
func (s *moderationService) ListBlocklist(ctx context.Context, limit, offset int) ([]*core.BlocklistEntry, error) {
	entries, err := s.queries.ListBlocklist(ctx, db.ListBlocklistParams{
		Limit:  int32(limit),
		Offset: int32(offset),
	})
	if err != nil {
		return nil, err
	}

	result := make([]*core.BlocklistEntry, len(entries))
	for i, e := range entries {
		result[i] = &core.BlocklistEntry{
			Pubkey:    e.Pubkey,
			Reason:    e.Reason,
			BlockedBy: e.BlockedBy,
			CreatedAt: e.CreatedAt,
		}
	}
	return result, nil
}

// GetBlocklistCount returns the total number of blocked pubkeys.
func (s *moderationService) GetBlocklistCount(ctx context.Context) (int64, error) {
	return s.queries.GetBlocklistCount(ctx)
}

// ActionReport takes action on a report: remove the file, or remove it and ban
// the owners named in ban. A file that is evidence is hidden and kept instead.
func (s *moderationService) ActionReport(ctx context.Context, reportID int32, action core.ReportAction, reviewerPubkey string, ban ...string) (*core.ReportOutcome, error) {
	report, err := s.GetReport(ctx, reportID)
	if err != nil {
		return nil, err
	}
	hash := strings.ToLower(report.BlobHash)

	if action == core.ReportActionUserBanned {
		// Before anything changes: afterwards the owners may no longer be known.
		if err := s.checkBan(ctx, reportID, ban); err != nil {
			return nil, err
		}
	} else {
		ban = nil
	}

	// Evidence is never deleted. This looks at the file, not only at the
	// report in hand: removing it over a sibling report would destroy it too.
	// A failed check fails the action.
	preserve := report.Reason == core.ReportReasonCSAM || report.Status == core.ReportStatusPreserved
	if !preserve {
		if preserve, err = isEvidence(ctx, s.queries, hash); err != nil {
			return nil, err
		}
	}
	if preserve {
		return s.preserveReportedBlob(ctx, report, hash, action, reviewerPubkey, ban)
	}

	outcome := &core.ReportOutcome{}
	switch action {
	case core.ReportActionRemoved, core.ReportActionUserBanned:
		// The removed list comes first: from here on no route can store
		// these bytes again, even if the delete below has to be retried.
		if err := s.AddRemovedBlob(ctx, hash, string(report.Reason), reviewerPubkey, reportID); err != nil {
			return nil, fmt.Errorf("add to removed blobs: %w", err)
		}
		// The bans come before the delete, which forgets who the owners are.
		if outcome.Banned, err = s.banOwners(ctx, ban, "Report action: "+string(report.Reason), reviewerPubkey); err != nil {
			return nil, err
		}
		outcome.FileGone, err = s.removeReportedBlob(ctx, hash)
		if errors.Is(err, core.ErrBlobPreserved) {
			return s.preserveAfterAll(ctx, reportID, hash, action, reviewerPubkey, outcome.Banned)
		}
		if err != nil {
			return nil, err
		}
	}

	// Update report status
	err = s.ReviewReport(ctx, reportID, report.Reason, core.ReportStatusActioned, action, reviewerPubkey)
	if errors.Is(err, core.ErrReportChanged) {
		return s.preserveAfterAll(ctx, reportID, hash, action, reviewerPubkey, outcome.Banned)
	}
	if err != nil {
		return nil, err
	}
	return outcome, nil
}

// preserveAfterAll is for a file that became evidence while an action on a
// report about it was running: somebody moved the report to csam, or filed
// another. What is still there is kept, and when the file is already gone the
// report is closed as preserved all the same, which raises the alert and the
// reminder to have storage hold it.
func (s *moderationService) preserveAfterAll(ctx context.Context, reportID int32, hash string, action core.ReportAction, reviewerPubkey string, banned []string) (*core.ReportOutcome, error) {
	report, err := s.GetReport(ctx, reportID)
	if err != nil {
		return nil, err
	}
	evidence, err := isEvidence(ctx, s.queries, hash)
	if err != nil {
		return nil, err
	}
	if !evidence { // moved to some other category
		return nil, core.ErrReportChanged
	}
	outcome, err := s.preserveReportedBlob(ctx, report, hash, action, reviewerPubkey, nil)
	if err != nil {
		return nil, err
	}
	outcome.Banned = banned
	return outcome, nil
}

// ReportedBlobOwners lists every key that uploaded the reported file: all who
// own it, those who deleted it while the report was open, and the uploader
// noted in the report itself.
func (s *moderationService) ReportedBlobOwners(ctx context.Context, reportID int32) ([]string, error) {
	report, err := s.GetReport(ctx, reportID)
	if err != nil {
		return nil, err
	}
	owners, err := s.queries.ListAllBlobOwners(ctx, strings.ToLower(report.BlobHash))
	if err != nil {
		return nil, fmt.Errorf("list owners: %w", err)
	}
	// The bytes went in the moment of the report: the note still names them.
	note, _, err := notedRecord(ctx, s.queries, strings.ToLower(report.BlobHash))
	if err != nil {
		return nil, err
	}
	if note != nil {
		for _, o := range note.owners {
			if !slices.Contains(owners, o.Pubkey) {
				owners = append(owners, o.Pubkey)
			}
		}
	}
	if report.UploaderPubkey != "" && !slices.Contains(owners, report.UploaderPubkey) {
		owners = append(owners, report.UploaderPubkey)
	}
	return owners, nil
}

// OwnerDeletions lists the deletes of the reported file by its owners.
func (s *moderationService) OwnerDeletions(ctx context.Context, reportID int32) ([]core.OwnerDeletion, error) {
	report, err := s.GetReport(ctx, reportID)
	if err != nil {
		return nil, err
	}
	rows, err := s.queries.ListOwnerDeletions(ctx, strings.ToLower(report.BlobHash))
	if err != nil {
		return nil, fmt.Errorf("list owner deletions: %w", err)
	}
	out := make([]core.OwnerDeletion, 0, len(rows))
	for _, row := range rows {
		out = append(out, core.OwnerDeletion{Pubkey: row.Pubkey, DeletedAt: row.DeletedAt, TakenBackAt: row.TakenBackAt})
	}
	return out, nil
}

// checkBan refuses a ban that names nobody although owners are known, or that
// names a key which never owned the file.
func (s *moderationService) checkBan(ctx context.Context, reportID int32, ban []string) error {
	owners, err := s.ReportedBlobOwners(ctx, reportID)
	if err != nil {
		return err
	}
	if len(ban) == 0 && len(owners) > 0 {
		return core.ErrBanNeedsKeys
	}
	for _, key := range ban {
		if !slices.Contains(owners, key) {
			return core.ErrNotAnOwner
		}
	}
	return nil
}

// banOwners blocks keys. The blocklist is the ban that works everywhere, so
// its failure must reach the moderator.
func (s *moderationService) banOwners(ctx context.Context, keys []string, reason, reviewerPubkey string) ([]string, error) {
	var banned []string
	for _, key := range keys {
		if s.quotaService != nil {
			if err := s.quotaService.BanUser(ctx, key); err != nil {
				s.log.Error("failed to ban user", zap.Error(err))
			}
		}
		if _, err := s.AddToBlocklist(ctx, key, reason, reviewerPubkey); err != nil {
			return banned, fmt.Errorf("add to blocklist: %w", err)
		}
		banned = append(banned, key)
	}
	return banned, nil
}

// preserveReportedBlob hides a file from everyone and blocks its return while
// keeping every copy, the record, its owners and its times. The owners are
// credited as for any removal, so nothing they can see differs from one. Every
// step can be repeated, so a failed action can simply be retried.
func (s *moderationService) preserveReportedBlob(ctx context.Context, report *core.Report, hash string, action core.ReportAction, reviewerPubkey string, ban []string) (*core.ReportOutcome, error) {
	alreadyPreserved, err := s.queries.IsHashPreserved(ctx, hash)
	if err != nil {
		return nil, fmt.Errorf("check preserved hash: %w", err)
	}
	// From here on every read refuses the hash and every delete skips it.
	if err := s.AddRemovedBlob(ctx, hash, string(core.ReportReasonCSAM), reviewerPubkey, report.ID); err != nil {
		return nil, fmt.Errorf("add to removed blobs: %w", err)
	}
	if report.Status != core.ReportStatusPreserved {
		if err := s.ReviewReport(ctx, report.ID, "", core.ReportStatusPreserved, action, reviewerPubkey); err != nil && !errors.Is(err, core.ErrReportPreserved) {
			return nil, fmt.Errorf("mark report preserved: %w", err)
		}
		s.log.Warn("report preserved: file hidden, nothing deleted", zap.Int32("report_id", report.ID))
	}
	if err := s.RefreshReportMetrics(ctx); err != nil {
		s.log.Error("could not refresh report metrics", zap.Int32("report_id", report.ID), zap.Error(err))
	}

	outcome := &core.ReportOutcome{Preserved: true}
	blob, err := s.blobService.GetStoredDescriptor(ctx, hash)
	if locker, ok := s.blobService.(reportLocker); ok && errors.Is(err, core.ErrBlobNotFound) {
		// The record can be gone while the bytes are still there, when the
		// report was taken without the lock: put it back, and look again.
		if err := locker.withReportLock(ctx, hash, func(*db.Queries, *removedRecord, bool) error { return nil }); err != nil {
			return nil, fmt.Errorf("look for the file's bytes: %w", err)
		}
		blob, err = s.blobService.GetStoredDescriptor(ctx, hash)
	}
	switch {
	case errors.Is(err, core.ErrBlobNotFound):
		outcome.FileGone = true
	case err != nil:
		return nil, fmt.Errorf("look up reported blob: %w", err)
	case !alreadyPreserved && s.quotaService != nil:
		owners, err := s.blobService.ListReferenceOwners(ctx, hash)
		if err != nil {
			s.log.Error("failed to list owners to credit", zap.Int32("report_id", report.ID), zap.Error(err))
		}
		for _, owner := range owners {
			if err := s.quotaService.DecrementUsage(ctx, owner, blob.Size); err != nil {
				s.log.Error("failed to decrement user usage", zap.Error(err))
			}
		}
	}

	// The reason names no category: other admins and support read this list.
	if outcome.Banned, err = s.banOwners(ctx, ban, fmt.Sprintf("Report action: report %d", report.ID), reviewerPubkey); err != nil {
		return nil, err
	}
	return outcome, nil
}

// removeReportedBlob deletes a reported blob and credits its owner. Only the
// record is read: content missing from object storage must not stop the
// removal. A blob already gone is done; any other failure is returned so the
// report is not marked as actioned while the file is still there.
func (s *moderationService) removeReportedBlob(ctx context.Context, hash string) (gone bool, err error) {
	blob, err := s.blobService.GetStoredDescriptor(ctx, hash)
	if errors.Is(err, core.ErrBlobNotFound) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("look up reported blob: %w", err)
	}
	if err := s.blobService.DeleteFromHash(ctx, hash); err != nil {
		return false, fmt.Errorf("delete reported blob: %w", err)
	}
	if s.quotaService != nil && blob.Pubkey != "" {
		if err := s.quotaService.DecrementUsage(ctx, blob.Pubkey, blob.Size); err != nil {
			// The file is gone; a usage figure that is too high is the lesser
			// failure and recalculation corrects it.
			s.log.Error("failed to decrement user usage", zap.Error(err))
		}
	}
	return false, nil
}

// IsHashRemoved checks if a blob hash has been removed and cannot be re-uploaded.
func (s *moderationService) IsHashRemoved(ctx context.Context, hash string) (bool, error) {
	return s.queries.IsHashRemoved(ctx, hash)
}

// IsEvidence reports whether nobody may delete the blob.
func (s *moderationService) IsEvidence(ctx context.Context, hash string) (bool, error) {
	return isEvidence(ctx, s.queries, hash)
}

// AddRemovedBlob marks a blob hash as removed to prevent re-upload.
func (s *moderationService) AddRemovedBlob(ctx context.Context, hash, reason, removedBy string, reportID int32) error {
	var reportIDNull sql.NullInt32
	if reportID > 0 {
		reportIDNull = sql.NullInt32{Int32: reportID, Valid: true}
	}

	return s.queries.AddRemovedBlob(ctx, db.AddRemovedBlobParams{
		Hash:      hash,
		Reason:    reason,
		RemovedBy: removedBy,
		ReportID:  reportIDNull,
		CreatedAt: time.Now().Unix(),
	})
}

// GetRemovedBlob returns details about a removed blob hash.
func (s *moderationService) GetRemovedBlob(ctx context.Context, hash string) (*core.RemovedBlob, error) {
	removed, err := s.queries.GetRemovedBlob(ctx, hash)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}

	result := &core.RemovedBlob{
		Hash:      removed.Hash,
		Reason:    removed.Reason,
		RemovedBy: removed.RemovedBy,
		CreatedAt: removed.CreatedAt,
	}
	if removed.ReportID.Valid {
		result.ReportID = removed.ReportID.Int32
	}

	return result, nil
}

// dbReportToCore converts a database report to a core report.
func (s *moderationService) dbReportToCore(r db.Report) *core.Report {
	report := &core.Report{
		ID:        r.ID,
		BlobHash:  r.BlobHash,
		BlobURL:   r.BlobUrl,
		Reason:    core.ReportReason(r.Reason),
		Status:    core.ReportStatus(r.Status),
		CreatedAt: r.CreatedAt,
	}

	if r.ReporterPubkey.Valid {
		report.ReporterPubkey = r.ReporterPubkey.String
	}
	if r.Details.Valid {
		report.Details = r.Details.String
	}
	if r.ActionTaken.Valid {
		report.ActionTaken = core.ReportAction(r.ActionTaken.String)
	}
	if r.ReviewedBy.Valid {
		report.ReviewedBy = r.ReviewedBy.String
	}
	if r.ReviewedAt.Valid {
		report.ReviewedAt = r.ReviewedAt.Int64
	}
	report.HoldSetAt = r.HoldSetAt.Int64
	report.HoldSetBy = r.HoldSetBy.String
	report.UploaderPubkey = r.UploaderPubkey.String
	report.UploadedAt = r.UploadedAt.Int64
	report.BlobSize = r.BlobSize.Int64
	report.BlobType = r.BlobType.String

	return report
}
