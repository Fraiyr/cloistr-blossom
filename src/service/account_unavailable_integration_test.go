//go:build integration

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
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

// Somebody who pays must not be told that the file is too large for an
// anonymous key, only because the tier could not be read.
func TestUploadLimits_UnreadableTierIsNotAnonymous(t *testing.T) {
	client, err := platform.NewClient(platform.Config{Mode: platform.ModePlatform, DatabaseURL: integrationDSN, ServiceID: "blossom"})
	require.NoError(t, err)
	limits, err := NewUploadLimitsService(&config.UploadLimitsConfig{
		Enabled:   true,
		Anonymous: config.UploadTierLimitsConfig{MaxFileBytes: 1, UploadsPerDay: 1, AllowedTypePrefixes: []string{"image/"}},
	}, client, nil, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, client.Close())
	ctx, pk := context.Background(), randomHash()
	require.ErrorIs(t, limits.ValidateFileSize(ctx, pk, 100), core.ErrAccountUnavailable)
	require.ErrorIs(t, limits.CheckUpload(ctx, pk, "text/plain", 100), core.ErrAccountUnavailable)
	limits.RecordUpload(ctx, pk) // must not panic or count under a wrong tier
}

// The admin page showed everybody as banned when access could not be read.
func TestPlatformGetUser_UnreadableAccessIsNotABan(t *testing.T) {
	// This schema has the quota and not the access function.
	_, err := integrationDB.Exec(`CREATE SCHEMA IF NOT EXISTS no_access;
		CREATE OR REPLACE FUNCTION no_access.effective_quota(k text, t text)
		RETURNS TABLE (quota_limit bigint, current_usage bigint, remaining bigint) AS $$ SELECT 10::bigint, 3::bigint, 7::bigint $$ LANGUAGE sql`)
	require.NoError(t, err)
	client, err := platform.NewClient(platform.Config{Mode: platform.ModePlatform, DatabaseURL: integrationDSN + " search_path=no_access", ServiceID: "blossom"})
	require.NoError(t, err)
	defer client.Close()
	quota, err := NewPlatformQuotaService(client, 1<<20, 1<<20, true, zap.NewNop())
	require.NoError(t, err)
	info, err := quota.GetQuotaInfo(context.Background(), randomHash())
	require.NoError(t, err)
	require.EqualValues(t, 3, info.UsedBytes, "the quota itself can be read")
	user, err := quota.GetUser(context.Background(), randomHash())
	require.ErrorIs(t, err, core.ErrAccountUnavailable)
	require.Nil(t, user)
}
