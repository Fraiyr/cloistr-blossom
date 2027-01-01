package service

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// Limits for reports sent without a signature. Somebody without an account
// must be able to report a file, so the plain form stays open; these keep it
// from being used to fill the moderators' queue.
const (
	unverifiedPerAddrPerHour = 5
	unverifiedPerHour        = 200
	maxReportDetails         = 2000
)

// CreateUnverifiedReport files a report from the plain report form. The file
// must be one this server has, or one it has removed; one address may have
// one open report per file; and there is a small hourly limit per address and
// one for everybody. Unsigned reports are listed after signed ones (see
// ListPendingReports), so they cannot bury those.
func (s *moderationService) CreateUnverifiedReport(ctx context.Context, addr, blobHash, blobURL string, reason core.ReportReason, details string) (*core.Report, error) {
	hash := strings.ToLower(blobHash)
	exists, err := s.blobService.Exists(ctx, hash)
	if err != nil {
		return nil, fmt.Errorf("check file: %w", err)
	}
	// A csam report about a file its owner has already deleted is still
	// accepted: object storage keeps the bytes for 14 days, and the report is
	// what tells a moderator to ask for a hold. The limits below still apply.
	if !exists && reason != core.ReportReasonCSAM {
		removed, err := s.queries.IsHashRemoved(ctx, hash)
		if err != nil {
			return nil, fmt.Errorf("check removed: %w", err)
		}
		if !removed {
			return nil, core.ErrReportFileUnknown
		}
	}
	fp, err := s.addrFingerprint(ctx, addr)
	if err != nil {
		return nil, err
	}
	hourAgo := time.Now().Add(-time.Hour).Unix()
	all, err := s.queries.CountUnverifiedReportsSince(ctx, hourAgo)
	if err != nil {
		return nil, fmt.Errorf("count reports: %w", err)
	}
	mine, err := s.queries.CountUnverifiedReportsFromAddrSince(ctx, db.CountUnverifiedReportsFromAddrSinceParams{
		ReporterAddr: sql.NullString{String: fp, Valid: true}, CreatedAt: hourAgo,
	})
	if err != nil {
		return nil, fmt.Errorf("count reports: %w", err)
	}
	if all >= unverifiedPerHour || mine >= unverifiedPerAddrPerHour {
		return nil, core.ErrReportLimit
	}
	open, err := s.queries.HasOpenUnverifiedReport(ctx, db.HasOpenUnverifiedReportParams{
		BlobHash: hash, ReporterAddr: sql.NullString{String: fp, Valid: true},
	})
	if err != nil {
		return nil, fmt.Errorf("check open report: %w", err)
	}
	if open {
		return nil, core.ErrReportAlreadyOpen
	}
	details = core.CutText(details, maxReportDetails)
	dbReport, err := s.queries.CreateUnverifiedReport(ctx, db.CreateUnverifiedReportParams{
		BlobHash:     hash,
		BlobUrl:      blobURL,
		Reason:       string(reason),
		Details:      sql.NullString{String: details, Valid: details != ""},
		CreatedAt:    time.Now().Unix(),
		ReporterAddr: sql.NullString{String: fp, Valid: true},
	})
	if err != nil {
		// Two at once from one address: the unique index refuses the second.
		if again, checkErr := s.queries.HasOpenUnverifiedReport(ctx, db.HasOpenUnverifiedReportParams{
			BlobHash: hash, ReporterAddr: sql.NullString{String: fp, Valid: true},
		}); checkErr == nil && again {
			return nil, core.ErrReportAlreadyOpen
		}
		return nil, err
	}
	if reason == core.ReportReasonCSAM {
		s.enterCSAM(ctx, dbReport.ID, dbReport.BlobHash)
	}
	return s.dbReportToCore(dbReport), nil
}

// addrFingerprint is a keyed hash of the sender's address. The address itself
// is never stored; the key lives in the database, made once, so every replica
// computes the same fingerprint and nobody can reverse it from a table dump
// without the key.
func (s *moderationService) addrFingerprint(ctx context.Context, addr string) (string, error) {
	fresh := make([]byte, 32)
	if _, err := rand.Read(fresh); err != nil {
		return "", fmt.Errorf("make report key: %w", err)
	}
	if err := s.queries.InsertReportAddrKey(ctx, hex.EncodeToString(fresh)); err != nil {
		return "", fmt.Errorf("store report key: %w", err)
	}
	stored, err := s.queries.GetReportAddrKey(ctx)
	if err != nil {
		return "", fmt.Errorf("read report key: %w", err)
	}
	key, err := hex.DecodeString(stored)
	if err != nil || len(key) != 32 {
		return "", errors.New("report key in the database is malformed")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(addr))
	return hex.EncodeToString(mac.Sum(nil)), nil
}
