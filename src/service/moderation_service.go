package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/metrics"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	"go.uber.org/zap"
)

type moderationService struct {
	queries     *db.Queries
	blobService core.BlobStorage
	quotaService core.QuotaService
	log         *zap.Logger
}

// NewModerationService creates a new moderation service.
func NewModerationService(
	queries *db.Queries,
	blobService core.BlobStorage,
	quotaService core.QuotaService,
	log *zap.Logger,
) (core.ModerationService, error) {
	return &moderationService{
		queries:      queries,
		blobService:  blobService,
		quotaService: quotaService,
		log:          log,
	}, nil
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

	dbReport, err := s.queries.CreateReport(ctx, db.CreateReportParams{
		ReporterPubkey: reporterPubkeyNull,
		// Blobs are stored under lowercase hashes; a report filed in uppercase
		// would otherwise put a hash on the removed list that matches nothing.
		BlobHash:       strings.ToLower(blobHash),
		BlobUrl:        blobURL,
		Reason:         string(reason),
		Details:        detailsNull,
		CreatedAt:      time.Now().Unix(),
	})
	if err != nil {
		return nil, err
	}
	if reason == core.ReportReasonCSAM {
		s.alertCSAMReport(dbReport.ID)
	}

	return s.dbReportToCore(dbReport), nil
}

// alertCSAMReport raises the alert for a report entering the csam category.
// The report id is all it may carry: no hash, key or address.
func (s *moderationService) alertCSAMReport(id int32) {
	metrics.CSAMReportsTotal.Inc()
	s.log.Warn("csam report needs review", zap.Int32("report_id", id))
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
func (s *moderationService) ReviewReport(ctx context.Context, id int32, status core.ReportStatus, action core.ReportAction, reviewerPubkey string) error {
	rows, err := s.queries.UpdateReportStatus(ctx, db.UpdateReportStatusParams{
		Status:     string(status),
		ActionTaken: sql.NullString{String: string(action), Valid: true},
		ReviewedBy: sql.NullString{String: reviewerPubkey, Valid: true},
		ReviewedAt: sql.NullInt64{Int64: time.Now().Unix(), Valid: true},
		ID:         id,
	})
	if err != nil || rows > 0 {
		return err
	}
	if _, err := s.GetReport(ctx, id); err != nil {
		return err
	}
	return core.ErrReportPreserved
}

// MarkReportCSAM moves a pending report into the csam category.
func (s *moderationService) MarkReportCSAM(ctx context.Context, id int32) error {
	report, err := s.GetReport(ctx, id)
	if err != nil {
		return err
	}
	rows, err := s.queries.MarkReportCSAM(ctx, id)
	if err != nil {
		return err
	}
	if rows == 0 {
		return core.ErrReportNotPending
	}
	if report.Reason != core.ReportReasonCSAM {
		s.alertCSAMReport(id)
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

// ActionReport takes action on a report (remove blob, ban user, etc.)
func (s *moderationService) ActionReport(ctx context.Context, reportID int32, action core.ReportAction, reviewerPubkey string) error {
	report, err := s.GetReport(ctx, reportID)
	if err != nil {
		return err
	}

	hash := strings.ToLower(report.BlobHash)

	// Evidence is never deleted. This looks at the file, not only at the
	// report in hand: removing it over a sibling report would destroy it too.
	// A failed check fails the action.
	preserve, err := s.mustPreserve(ctx, report, hash)
	if err != nil {
		return err
	}
	if preserve {
		return s.preserveReportedBlob(ctx, report, hash, action, reviewerPubkey)
	}

	switch action {
	case core.ReportActionRemoved:
		// The removed list comes first: from here on no route can store
		// these bytes again, even if the delete below has to be retried.
		if err := s.AddRemovedBlob(ctx, hash, string(report.Reason), reviewerPubkey, reportID); err != nil {
			return fmt.Errorf("add to removed blobs: %w", err)
		}
		if err := s.removeReportedBlob(ctx, hash); err != nil {
			return err
		}

	case core.ReportActionUserBanned:
		// Only the record is needed to find the owner. Unknown is not
		// "gone": a failed lookup fails the action and the report stays open.
		blob, err := s.blobService.GetStoredDescriptor(ctx, hash)
		if err != nil && !errors.Is(err, core.ErrBlobNotFound) {
			return fmt.Errorf("look up reported blob: %w", err)
		}
		if err == nil && blob != nil && blob.Pubkey != "" {
			// Ban the user
			if s.quotaService != nil {
				if err := s.quotaService.BanUser(ctx, blob.Pubkey); err != nil {
					s.log.Error("failed to ban user", zap.Error(err))
				}
			}

			// Add to blocklist
			if _, err := s.AddToBlocklist(ctx, blob.Pubkey, "Report action: "+string(report.Reason), reviewerPubkey); err != nil {
				s.log.Error("failed to add to blocklist", zap.Error(err))
			}

		}

		// Add to removed blobs to prevent re-upload (BUD-09), then delete.
		if err := s.AddRemovedBlob(ctx, hash, string(report.Reason), reviewerPubkey, reportID); err != nil {
			return fmt.Errorf("add to removed blobs: %w", err)
		}
		if err == nil && blob != nil {
			if err := s.blobService.DeleteFromHash(ctx, hash); err != nil {
				return fmt.Errorf("delete reported blob: %w", err)
			}
		}
	}

	// Update report status
	return s.ReviewReport(ctx, reportID, core.ReportStatusActioned, action, reviewerPubkey)
}

// mustPreserve reports whether acting on report must keep the file: the report
// is in the csam category, the file is already preserved, or another report
// that was not dismissed puts it there.
func (s *moderationService) mustPreserve(ctx context.Context, report *core.Report, hash string) (bool, error) {
	if report.Reason == core.ReportReasonCSAM || report.Status == core.ReportStatusPreserved {
		return true, nil
	}
	preserved, err := s.queries.IsHashPreserved(ctx, hash)
	if err != nil {
		return false, fmt.Errorf("check preserved hash: %w", err)
	}
	if preserved {
		return true, nil
	}
	reported, err := s.queries.HasCSAMReport(ctx, hash)
	if err != nil {
		return false, fmt.Errorf("check csam reports: %w", err)
	}
	return reported, nil
}

// preserveReportedBlob hides a file from everyone and blocks its return while
// keeping every copy, the record, its owners and its times. The owners are
// credited as for any removal, so nothing they can see differs from one. Every
// step can be repeated, so a failed action can simply be retried.
func (s *moderationService) preserveReportedBlob(ctx context.Context, report *core.Report, hash string, action core.ReportAction, reviewerPubkey string) error {
	alreadyHidden, err := s.queries.IsHashRemoved(ctx, hash)
	if err != nil {
		return fmt.Errorf("check removed hash: %w", err)
	}
	// From here on every read refuses the hash and every delete skips it.
	if err := s.AddRemovedBlob(ctx, hash, string(core.ReportReasonCSAM), reviewerPubkey, report.ID); err != nil {
		return fmt.Errorf("add to removed blobs: %w", err)
	}
	if report.Status != core.ReportStatusPreserved {
		if err := s.ReviewReport(ctx, report.ID, core.ReportStatusPreserved, action, reviewerPubkey); err != nil && !errors.Is(err, core.ErrReportPreserved) {
			return fmt.Errorf("mark report preserved: %w", err)
		}
		metrics.ReportPreservedTimestamp.WithLabelValues(strconv.Itoa(int(report.ID))).SetToCurrentTime()
		s.log.Warn("report preserved: file hidden, nothing deleted", zap.Int32("report_id", report.ID))
	}

	blob, err := s.blobService.GetStoredDescriptor(ctx, hash)
	if errors.Is(err, core.ErrBlobNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("look up reported blob: %w", err)
	}

	if !alreadyHidden && s.quotaService != nil {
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

	if action == core.ReportActionUserBanned && blob.Pubkey != "" {
		if s.quotaService != nil {
			if err := s.quotaService.BanUser(ctx, blob.Pubkey); err != nil {
				s.log.Error("failed to ban user", zap.Error(err))
			}
		}
		// The blocklist is the ban that works everywhere, so its failure must
		// reach the moderator. The reason names no category: other admins and
		// support read this list.
		if _, err := s.AddToBlocklist(ctx, blob.Pubkey, fmt.Sprintf("Report action: report %d", report.ID), reviewerPubkey); err != nil {
			return fmt.Errorf("add to blocklist: %w", err)
		}
	}
	return nil
}

// removeReportedBlob deletes a reported blob and credits its owner. Only the
// record is read: content missing from object storage must not stop the
// removal. A blob already gone is done; any other failure is returned so the
// report is not marked as actioned while the file is still there.
func (s *moderationService) removeReportedBlob(ctx context.Context, hash string) error {
	blob, err := s.blobService.GetStoredDescriptor(ctx, hash)
	if errors.Is(err, core.ErrBlobNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("look up reported blob: %w", err)
	}
	if err := s.blobService.DeleteFromHash(ctx, hash); err != nil {
		return fmt.Errorf("delete reported blob: %w", err)
	}
	if s.quotaService != nil && blob.Pubkey != "" {
		if err := s.quotaService.DecrementUsage(ctx, blob.Pubkey, blob.Size); err != nil {
			// The file is gone; a usage figure that is too high is the lesser
			// failure and recalculation corrects it.
			s.log.Error("failed to decrement user usage", zap.Error(err))
		}
	}
	return nil
}

// IsHashRemoved checks if a blob hash has been removed and cannot be re-uploaded.
func (s *moderationService) IsHashRemoved(ctx context.Context, hash string) (bool, error) {
	return s.queries.IsHashRemoved(ctx, hash)
}

// IsHashPreserved checks if a blob is held as evidence.
func (s *moderationService) IsHashPreserved(ctx context.Context, hash string) (bool, error) {
	return s.queries.IsHashPreserved(ctx, hash)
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

	return report
}
