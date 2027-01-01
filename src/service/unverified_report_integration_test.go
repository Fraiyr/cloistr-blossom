//go:build integration

package service

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// The unsigned report path on PostgreSQL: its queries, its unique index, and a
// text whose cut falls inside a character, which PostgreSQL would refuse.
func TestUnverifiedReport_Postgres(t *testing.T) {
	if integrationDB == nil {
		t.Skip("no Postgres")
	}
	_, err := integrationDB.Exec(`CREATE SCHEMA unverified_test`)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = integrationDB.Exec(`DROP SCHEMA unverified_test CASCADE`) })
	database, err := db.NewDBWithConfig(db.DBConfig{Driver: "postgres", DSN: integrationDSN + " search_path=unverified_test"}, "../../db/migrations")
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	ctx := context.Background()
	queries := db.New(database)
	blobs := &noFiles{}
	mod, err := NewModerationService(queries, blobs, nil, zap.NewNop())
	require.NoError(t, err)
	hash := strings.Repeat("ab", 32)
	r, err := mod.CreateUnverifiedReport(ctx, "203.0.113.1", hash, "", core.ReportReasonCSAM, "\x00"+"x"+strings.Repeat("é", 1500))
	require.NoError(t, err)
	_, err = mod.CreateUnverifiedReport(ctx, "203.0.113.1", hash, "", core.ReportReasonCSAM, "")
	require.ErrorIs(t, err, core.ErrReportAlreadyOpen)
	_, err = mod.CreateUnverifiedReport(ctx, "203.0.113.2", hash, "", core.ReportReasonOther, "")
	require.ErrorIs(t, err, core.ErrReportFileUnknown)
	_, err = mod.CreateSignedReport(ctx, strings.Repeat("1", 64), "203.0.113.1", hash, "", core.ReportReasonCSAM, "")
	require.ErrorIs(t, err, core.ErrReportAlreadyOpen, "signing does not get around it")
	s := mod.(*moderationService)
	fp, err := s.addrFingerprint(ctx, "203.0.113.3")
	require.NoError(t, err)
	_, err = integrationDB.Exec(`INSERT INTO unverified_test.reports (blob_hash, blob_url, reason, status, created_at, reporter_addr) VALUES ($1, '', 'other', 'pending', 1, $2)`, hash, fp)
	require.NoError(t, err)
	beside, err := mod.CreateSignedReport(ctx, strings.Repeat("1", 64), "203.0.113.3", hash, "", core.ReportReasonCSAM, "")
	require.NoError(t, err, "a harmless report does not keep it out")
	_, err = integrationDB.Exec(`UPDATE unverified_test.reports SET reason = 'csam' WHERE reason = 'other'`)
	require.NoError(t, err)
	_, err = integrationDB.Exec(`DELETE FROM unverified_test.reports WHERE id = $1 OR created_at = 1`, beside.ID)
	require.NoError(t, err)
	signed, err := mod.CreateSignedReport(ctx, strings.Repeat("1", 64), "203.0.113.2", hash, "", core.ReportReasonCSAM, "")
	require.NoError(t, err)
	waiting, err := mod.ListPendingReports(ctx, 10, 0)
	require.NoError(t, err)
	require.Len(t, waiting, 2)
	require.Equal(t, signed.ID, waiting[0].ID)
	require.Equal(t, r.ID, waiting[1].ID)
}

type noFiles struct{ core.BlobStorage }

func (*noFiles) Exists(context.Context, string) (bool, error) { return false, nil }
