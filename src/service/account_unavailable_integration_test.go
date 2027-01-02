//go:build integration

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	"git.aegis-hq.xyz/coldforge/cloistr-common/platform"
)

// A database that does not answer must not make anybody unauthorized or
// banned: that is what production said to every uploader.
func TestPlatformChecks_DatabaseDownIsNotARefusal(t *testing.T) {
	applyPlatformACRSchema(t)
	client, err := platform.NewClient(platform.Config{Mode: platform.ModePlatform, DatabaseURL: integrationDSN, ServiceID: "blossom"})
	require.NoError(t, err)
	acr, err := NewPlatformACRService(client, zap.NewNop())
	require.NoError(t, err)
	quota, err := NewPlatformQuotaService(client, 1<<20, 1<<20, true, zap.NewNop())
	require.NoError(t, err)
	ctx, pk, disabled := context.Background(), randomHash(), randomHash()
	_, err = integrationDB.Exec(`INSERT INTO users (pubkey, enabled) VALUES ($1, FALSE)`, disabled)
	require.NoError(t, err)

	require.NoError(t, acr.Validate(ctx, pk, core.ResourceUpload))
	require.ErrorIs(t, acr.Validate(ctx, disabled, core.ResourceUpload), ErrUnauthorized)
	require.ErrorIs(t, quota.CheckQuota(ctx, disabled, 1), core.ErrUserBanned)

	require.NoError(t, client.Close()) // the database is gone
	for _, key := range []string{pk, disabled, randomHash()} {
		require.ErrorIs(t, acr.Validate(ctx, key, core.ResourceUpload), core.ErrAccountUnavailable)
		require.ErrorIs(t, quota.CheckQuota(ctx, key, 1), core.ErrAccountUnavailable)
	}
}
