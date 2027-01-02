package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
)

// The same without the platform: a quota that cannot be read says so.
func TestQuota_DatabaseDownIsUnavailable(t *testing.T) {
	database, err := db.NewDBWithConfig(db.DBConfig{Driver: "sqlite", DSN: t.TempDir() + "/q.sqlite3"}, "../../db/migrations")
	require.NoError(t, err)
	quota, err := NewQuotaService(db.New(database), &config.QuotaConfig{Enabled: true, DefaultBytes: 10, MaxBytes: 10}, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, quota.CheckQuota(context.Background(), "0d", 10))
	require.ErrorIs(t, quota.CheckQuota(context.Background(), "0d", 11), core.ErrQuotaExceeded)
	require.NoError(t, database.Close())
	require.ErrorIs(t, quota.CheckQuota(context.Background(), "0d", 1), core.ErrAccountUnavailable)
}
