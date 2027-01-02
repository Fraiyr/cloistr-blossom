package core

import (
	"context"
	"errors"
	"strings"
)

var (
	// ErrReportNotFound is returned when a report does not exist.
	ErrReportNotFound = errors.New("report not found")
	// ErrPubkeyBlocked is returned when a blocked pubkey attempts an operation.
	ErrPubkeyBlocked = errors.New("pubkey is blocked")
	// ErrAlreadyBlocked is returned when trying to block an already blocked pubkey.
	ErrAlreadyBlocked = errors.New("pubkey is already blocked")
	// ErrHashRemoved is returned when trying to upload a removed blob hash.
	ErrHashRemoved = errors.New("blob hash has been removed and cannot be re-uploaded")
	// ErrContentBlocked is returned when the upload scan blocks the bytes.
	ErrContentBlocked = errors.New("content blocked by automated moderation")
	// ErrContentQuarantined is returned when the upload scan holds the bytes
	// for review; nothing is stored.
	ErrContentQuarantined = errors.New("content is pending review")
	// ErrBlobPreserved is returned when something would delete a file that is
	// held as evidence. Only operators see it; clients are told "not found".
	ErrBlobPreserved = errors.New("blob is evidence in a report and cannot be deleted")
	// ErrReportChanged is returned when a report has another category than the
	// one a decision about it was made for.
	ErrReportChanged = errors.New("this report has changed, look at it again")
	// ErrReportPreserved is returned when a preserved report would be changed.
	ErrReportPreserved = errors.New("report is preserved and cannot be changed")
	// ErrBanNeedsKeys is returned when a ban does not name whom to ban.
	ErrBanNeedsKeys = errors.New("name the keys to ban; more than one key may own this file")
	// ErrNotAnOwner is returned when a ban names a key that never owned the
	// reported file.
	ErrNotAnOwner = errors.New("a key to ban is not an owner of the reported file")
	// ErrReportNotPreserved is returned when a storage hold is recorded for a
	// report that is not preserved.
	ErrReportNotPreserved = errors.New("only a preserved report has a storage hold")
	// ErrReportFileUnknown: a report from outside names a file this server has
	// never had (and has not removed).
	ErrReportFileUnknown = errors.New("this server has no file with that hash")
	// ErrReportAlreadyOpen: the same address already has an open
	// report about this file.
	ErrReportAlreadyOpen = errors.New("a report about this file from you is already waiting for review")
	// ErrReportLimit: too many reports, from this address or from
	// everyone, in the last hour.
	ErrReportLimit = errors.New("too many reports were sent in the last hour; please try again later")
	// ErrReportNotPending is returned when a report already acted on would be
	// moved to another category.
	ErrReportNotPending = errors.New("only a pending report can change category")
)

// UploadScreen decides whether bytes may be stored at all. The blob service
// calls it on every save, whatever route the bytes came in by.
type UploadScreen interface {
	Screen(ctx context.Context, pubkey, hash string, data []byte) error
}

// ReportReason represents the type of content being reported.
type ReportReason string

const (
	// ReportReasonCSAM is the evidence category: acting on such a report
	// hides the file from everyone and deletes nothing. On the removed list
	// this reason is what marks a hash as preserved (the SQL guards test it).
	ReportReasonCSAM      ReportReason = "csam"
	ReportReasonIllegal   ReportReason = "illegal"
	ReportReasonCopyright ReportReason = "copyright"
	ReportReasonAbuse     ReportReason = "abuse"
	ReportReasonOther     ReportReason = "other"
)

// ReportStatus represents the current state of a report.
type ReportStatus string

const (
	ReportStatusPending   ReportStatus = "pending"
	ReportStatusReviewed  ReportStatus = "reviewed"
	ReportStatusActioned  ReportStatus = "actioned"
	ReportStatusDismissed ReportStatus = "dismissed"
	// ReportStatusPreserved is final: the file is hidden and blocked, every
	// copy is kept, and nothing in the app can end it.
	ReportStatusPreserved ReportStatus = "preserved"
)

// ReportAction represents the action taken on a report.
type ReportAction string

const (
	ReportActionNone       ReportAction = "none"
	ReportActionRemoved    ReportAction = "removed"
	ReportActionUserBanned ReportAction = "user_banned"
)

// Report represents a content report.
type Report struct {
	ID             int32
	ReporterPubkey string // Empty for anonymous reports
	BlobHash       string
	BlobURL        string
	Reason         ReportReason
	Details        string
	Status         ReportStatus
	ActionTaken    ReportAction
	ReviewedBy     string
	CreatedAt      int64
	ReviewedAt     int64
	HoldSetAt      int64  // when a storage hold was recorded, for a preserved report
	HoldSetBy      string // who recorded it
	// Taken when the report entered the csam category; empty otherwise.
	UploaderPubkey string
	UploadedAt     int64
	BlobSize       int64
	BlobType       string
}

// OwnerDeletion is an owner deleting a file while it was reported.
type OwnerDeletion struct {
	Pubkey    string `json:"pubkey"`
	DeletedAt int64  `json:"deleted_at"`
	// TakenBackAt is when the owner uploaded the file again; 0 if not.
	TakenBackAt int64 `json:"taken_back_at,omitempty"`
}

// ReportOutcome is what acting on a report did.
type ReportOutcome struct {
	// Preserved: the file is hidden and kept instead of deleted.
	Preserved bool
	// FileGone: there was no file left when the action ran.
	FileGone bool
	// Banned are the keys this action blocked.
	Banned []string
}

// BlocklistEntry represents a blocked pubkey.
type BlocklistEntry struct {
	Pubkey    string
	Reason    string
	BlockedBy string
	CreatedAt int64
}

// TransparencyStats contains public statistics about moderation actions.
type TransparencyStats struct {
	TotalReports     int64
	ReportsActioned  int64
	ReportsDismissed int64
	BlobsRemoved     int64
	UsersBanned      int64
	LastUpdated      int64
}

// RemovedBlob represents a blob hash that has been removed and cannot be re-uploaded.
type RemovedBlob struct {
	Hash      string
	Reason    string
	RemovedBy string
	ReportID  int32
	CreatedAt int64
}

// ReportService handles content reports.
type ReportService interface {
	// CreateReport files a report the server makes itself. It has no limit;
	// reports from outside go through the two below.
	CreateReport(ctx context.Context, reporterPubkey, blobHash, blobURL string, reason ReportReason, details string) (*Report, error)
	// CreateSignedReport files a report signed by reporterPubkey, with the
	// same limits as an unsigned one. The caller has checked the signature.
	CreateSignedReport(ctx context.Context, reporterPubkey, addr, blobHash, blobURL string, reason ReportReason, details string) (*Report, error)

	// CreateUnverifiedReport files a report sent without a signature, from
	// the plain report form. addr is the sender's address; only a keyed
	// fingerprint of it is stored.
	CreateUnverifiedReport(ctx context.Context, addr, blobHash, blobURL string, reason ReportReason, details string) (*Report, error)

	// GetReport returns a report by ID.
	GetReport(ctx context.Context, id int32) (*Report, error)

	// ListPendingReports returns reports awaiting review.
	ListPendingReports(ctx context.Context, limit, offset int) ([]*Report, error)

	// ListAllReports returns all reports.
	ListAllReports(ctx context.Context, limit, offset int) ([]*Report, error)

	// ListReportsByStatus returns reports with a specific status.
	ListReportsByStatus(ctx context.Context, status ReportStatus, limit, offset int) ([]*Report, error)

	// GetReportCountForBlob returns how many times a blob has been reported.
	GetReportCountForBlob(ctx context.Context, blobHash string) (int64, error)

	// GetPendingReportCount returns the number of pending reports.
	GetPendingReportCount(ctx context.Context) (int64, error)

	// ReviewReport marks a report as reviewed with an action.
	// seen is the category the decision was made for: when the report has
	// another by now it returns ErrReportChanged and changes nothing. Empty for
	// a decision that holds for every category.
	// It returns ErrReportPreserved for a preserved report.
	ReviewReport(ctx context.Context, id int32, seen ReportReason, status ReportStatus, action ReportAction, reviewerPubkey string) error

	// MarkReportCSAM moves a pending report into the csam category, so that
	// acting on it preserves the file. There is no way back to a category
	// whose actions delete.
	MarkReportCSAM(ctx context.Context, id int32) error

	// GetTransparencyStats returns public moderation statistics.
	GetTransparencyStats(ctx context.Context) (*TransparencyStats, error)
}

// BlocklistService manages the pubkey blocklist.
type BlocklistService interface {
	// IsBlocked checks if a pubkey is blocked.
	IsBlocked(ctx context.Context, pubkey string) (bool, error)

	// AddToBlocklist blocks a pubkey.
	AddToBlocklist(ctx context.Context, pubkey, reason, blockedBy string) (*BlocklistEntry, error)

	// RemoveFromBlocklist unblocks a pubkey.
	RemoveFromBlocklist(ctx context.Context, pubkey string) error

	// GetBlocklistEntry returns details about a blocked pubkey.
	GetBlocklistEntry(ctx context.Context, pubkey string) (*BlocklistEntry, error)

	// ListBlocklist returns all blocked pubkeys.
	ListBlocklist(ctx context.Context, limit, offset int) ([]*BlocklistEntry, error)

	// GetBlocklistCount returns the total number of blocked pubkeys.
	GetBlocklistCount(ctx context.Context) (int64, error)
}

// ModerationService combines report and blocklist functionality.
type ModerationService interface {
	ReportService
	BlocklistService

	// ActionReport takes action on a report (remove blob, ban user, etc.)
	// This is a convenience method that handles the full workflow. For a
	// file with a csam report it hides and preserves instead of deleting.
	// With ReportActionUserBanned, ban names the owners to block; each must be
	// one of ReportedBlobOwners.
	ActionReport(ctx context.Context, reportID int32, action ReportAction, reviewerPubkey string, ban ...string) (*ReportOutcome, error)

	// ReportedBlobOwners lists every key that uploaded the reported file, those
	// who have deleted it since included.
	ReportedBlobOwners(ctx context.Context, reportID int32) ([]string, error)

	// OwnerDeletions lists the deletes of the reported file by its owners since
	// it was reported, those taken back included.
	OwnerDeletions(ctx context.Context, reportID int32) ([]OwnerDeletion, error)

	// RecordStorageHold notes that the storage hold for a preserved report is
	// set, which ends the reminder.
	RecordStorageHold(ctx context.Context, id int32, by string) error

	// RefreshReportMetrics updates the metrics the report alerts are built on.
	RefreshReportMetrics(ctx context.Context) error

	// Removed blob tracking (BUD-09)

	// IsHashRemoved checks if a blob hash has been removed and cannot be re-uploaded.
	IsHashRemoved(ctx context.Context, hash string) (bool, error)

	// IsEvidence reports whether a blob must not be deleted by anyone: it is
	// preserved, or a csam report about it has not been dismissed.
	IsEvidence(ctx context.Context, hash string) (bool, error)

	// AddRemovedBlob marks a blob hash as removed to prevent re-upload.
	AddRemovedBlob(ctx context.Context, hash, reason, removedBy string, reportID int32) error

	// GetRemovedBlob returns details about a removed blob hash.
	GetRemovedBlob(ctx context.Context, hash string) (*RemovedBlob, error)
}

// CutText cuts s to at most max bytes without splitting a character, and drops
// what a PostgreSQL text column refuses (invalid UTF-8, zero bytes).
func CutText(s string, max int) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, ""), "\x00", "")
	if len(s) <= max {
		return s
	}
	return strings.ToValidUTF8(s[:max], "")
}
