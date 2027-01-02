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

// Limits for reports from outside. Somebody without an account must be able
// to report a file, so the plain form stays open; these keep it from being
// used to fill the moderators' queue. They hold for signed reports too: a key
// costs nothing to make, so a signature alone proves no one. Signed and
// unsigned reports share the limit per address and have one each for everybody.
//
// csam reports are counted apart from every other kind, in both limits: a real
// one turned away costs far more than some too many, and many people can stand
// behind one address. Among them, those about a file that is not here are
// counted apart again, since anybody can make up hashes. And the first open one
// about a file that is here is always taken, whatever the limits say. When a
// total is reached an alert fires (see RefreshReportMetrics).
const (
	reportsPerAddrPerHour     = 5
	csamReportsPerAddrPerHour = 30
	reportsPerHour            = 200 // each: signed, unsigned; csam signed, unsigned, and both again for files not here
	maxReportDetails          = 2000
)

// CreateUnverifiedReport files a report from the plain report form. Unsigned
// reports are listed after signed ones (see ListPendingReports).
func (s *moderationService) CreateUnverifiedReport(ctx context.Context, addr, blobHash, blobURL string, reason core.ReportReason, details string) (*core.Report, error) {
	return s.createLimitedReport(ctx, "", addr, blobHash, blobURL, reason, details)
}

// CreateSignedReport files a report whose signature by reporterPubkey the
// caller has checked.
func (s *moderationService) CreateSignedReport(ctx context.Context, reporterPubkey, addr, blobHash, blobURL string, reason core.ReportReason, details string) (*core.Report, error) {
	if reporterPubkey == "" {
		return nil, errors.New("a signed report needs the key that signed it")
	}
	return s.createLimitedReport(ctx, reporterPubkey, addr, blobHash, blobURL, reason, details)
}

// createLimitedReport files a report from outside; no reporterPubkey means it
// is unsigned. The file must be one this server has, or one it has removed;
// one address may have one open report per file; and there is a small hourly
// limit per address and one for everybody.
func (s *moderationService) createLimitedReport(ctx context.Context, reporterPubkey, addr, blobHash, blobURL string, reason core.ReportReason, details string) (*core.Report, error) {
	unverified := reporterPubkey == ""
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
	full, err := s.reportLimitReached(ctx, unverified, fp, hash, reason)
	if err != nil {
		return nil, err
	}
	if full {
		return nil, core.ErrReportLimit
	}
	open, err := s.openReportFrom(ctx, hash, fp, reason)
	if err != nil {
		return nil, fmt.Errorf("check open report: %w", err)
	}
	if open {
		return nil, core.ErrReportAlreadyOpen
	}
	details = core.CutText(details, maxReportDetails)
	params := db.CreateLimitedReportParams{
		ReporterPubkey: sql.NullString{String: reporterPubkey, Valid: !unverified},
		Unverified:     unverified,
		BlobHash:       hash,
		BlobUrl:        blobURL,
		Reason:         string(reason),
		Details:        sql.NullString{String: details, Valid: details != ""},
		CreatedAt:      time.Now().Unix(),
		ReporterAddr:   sql.NullString{String: fp, Valid: true},
	}
	var dbReport db.Report
	create := func(q *db.Queries) (int32, error) {
		var err error
		dbReport, err = q.CreateLimitedReport(ctx, params)
		return dbReport.ID, err
	}
	if reason == core.ReportReasonCSAM {
		err = s.storeCSAM(ctx, hash, create)
	} else {
		_, err = create(s.queries)
	}
	if err != nil {
		// Two at once from one address: the unique index refuses the second.
		if again, checkErr := s.openReportFrom(ctx, hash, fp, reason); checkErr == nil && again {
			return nil, core.ErrReportAlreadyOpen
		}
		return nil, err
	}
	if reason == core.ReportReasonCSAM {
		s.enterCSAM(ctx, dbReport.ID, dbReport.BlobHash)
	}
	return s.dbReportToCore(dbReport), nil
}

// reportLimitReached applies the limits described above.
func (s *moderationService) reportLimitReached(ctx context.Context, unverified bool, fp, hash string, reason core.ReportReason) (bool, error) {
	hourAgo, addr := time.Now().Add(-time.Hour).Unix(), sql.NullString{String: fp, Valid: true}
	if reason != core.ReportReasonCSAM {
		all, err := s.queries.CountLimitedReportsSince(ctx, db.CountLimitedReportsSinceParams{Unverified: unverified, CreatedAt: hourAgo})
		if err != nil {
			return false, fmt.Errorf("count reports: %w", err)
		}
		mine, err := s.queries.CountReportsFromAddrSince(ctx, db.CountReportsFromAddrSinceParams{ReporterAddr: addr, CreatedAt: hourAgo})
		if err != nil {
			return false, fmt.Errorf("count reports: %w", err)
		}
		return all >= reportsPerHour || mine >= reportsPerAddrPerHour, nil
	}
	_, err := s.queries.GetStoredBlobMeta(ctx, hash) // also finds a hidden file
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("look up the file: %w", err)
	}
	here := err == nil
	if !here { // being deleted right now: its bytes may still be there
		note, _, err := notedRecord(ctx, s.queries, hash)
		if err != nil {
			return false, err
		}
		here = note != nil
	}
	if here {
		known, err := s.queries.HasPendingCSAMReport(ctx, hash)
		if err != nil {
			return false, fmt.Errorf("check reports: %w", err)
		}
		if !known {
			return false, nil
		}
	}
	all, err := s.queries.CountLimitedCSAMReportsSince(ctx, db.CountLimitedCSAMReportsSinceParams{Unverified: unverified, CreatedAt: hourAgo, FileHere: here})
	if err != nil {
		return false, fmt.Errorf("count reports: %w", err)
	}
	mine, err := s.queries.CountCSAMReportsFromAddrSince(ctx, db.CountCSAMReportsFromAddrSinceParams{ReporterAddr: addr, CreatedAt: hourAgo, FileHere: here})
	if err != nil {
		return false, fmt.Errorf("count reports: %w", err)
	}
	return all >= reportsPerHour || mine >= csamReportsPerAddrPerHour, nil
}

// openReportFrom tells whether the address already has an open report about
// the file that makes this one needless. Only another csam report does that to
// a csam report: otherwise a harmless one, from the same person or from
// somebody behind the same address, would keep it from being taken.
func (s *moderationService) openReportFrom(ctx context.Context, hash, fp string, reason core.ReportReason) (bool, error) {
	addr := sql.NullString{String: fp, Valid: true}
	if reason == core.ReportReasonCSAM {
		return s.queries.HasOpenCSAMReportFromAddr(ctx, db.HasOpenCSAMReportFromAddrParams{BlobHash: hash, ReporterAddr: addr})
	}
	return s.queries.HasOpenReportFromAddr(ctx, db.HasOpenReportFromAddrParams{BlobHash: hash, ReporterAddr: addr})
}

// addrFingerprint is a keyed hash of the sender's address. The address itself
// is never stored; the key lives in the database, made once, so every replica
// computes the same fingerprint and nobody can reverse it from a table dump
// without the key.
func (s *moderationService) addrFingerprint(ctx context.Context, addr string) (string, error) {
	stored, err := s.queries.GetReportAddrKey(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		fresh := make([]byte, 32)
		if _, err := rand.Read(fresh); err != nil {
			return "", fmt.Errorf("make report key: %w", err)
		}
		if err := s.queries.InsertReportAddrKey(ctx, hex.EncodeToString(fresh)); err != nil {
			return "", fmt.Errorf("store report key: %w", err)
		}
		// Read back: another replica may have stored its key first.
		stored, err = s.queries.GetReportAddrKey(ctx)
	}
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
