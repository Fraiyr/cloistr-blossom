package service

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/cache"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/ratelimit"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
)

var (
	tierTestPNG  = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00")
	tierTestText = []byte("plain words, not an image")
)

// newImageOnlyLimits returns an enabled limits service whose tier (Named, the
// standalone default) accepts only images up to maxBytes, at most perDay a day.
func newImageOnlyLimits(t *testing.T, maxBytes int64, perDay int) core.UploadLimitsService {
	t.Helper()
	limits, err := NewUploadLimitsService(&config.UploadLimitsConfig{
		Enabled: true,
		Named: config.UploadTierLimitsConfig{
			MaxFileBytes:        maxBytes,
			AllowedTypePrefixes: []string{"image/"},
			UploadsPerDay:       perDay,
		},
	}, nil, ratelimit.NewRateLimiter(cache.NewMemoryCache(1<<20)), zap.NewNop())
	require.NoError(t, err)
	return limits
}

func TestCheckUpload(t *testing.T) {
	ctx := context.Background()
	pk := "0000000000000000000000000000000000000000000000000000000000000001"

	t.Run("disabled allows anything", func(t *testing.T) {
		limits, err := NewUploadLimitsService(&config.UploadLimitsConfig{}, nil, nil, zap.NewNop())
		require.NoError(t, err)
		assert.NoError(t, limits.CheckUpload(ctx, pk, "text/plain", len(tierTestText)))
	})

	t.Run("refused type", func(t *testing.T) {
		limits := newImageOnlyLimits(t, 1<<20, 0)
		assert.ErrorIs(t, limits.CheckUpload(ctx, pk, "text/plain", len(tierTestText)), core.ErrUploadMimeTypeNotAllowed)
	})

	t.Run("refused size", func(t *testing.T) {
		limits := newImageOnlyLimits(t, 8, 0)
		assert.ErrorIs(t, limits.CheckUpload(ctx, pk, "image/png", len(tierTestPNG)), core.ErrUploadFileTooLarge)
	})

	t.Run("daily cap counts recorded uploads only", func(t *testing.T) {
		limits := newImageOnlyLimits(t, 1<<20, 2)
		for range 3 {
			require.NoError(t, limits.CheckUpload(ctx, pk, "image/png", len(tierTestPNG)), "a check alone must not use a slot")
		}
		limits.RecordUpload(ctx, pk)
		require.NoError(t, limits.CheckUpload(ctx, pk, "image/png", len(tierTestPNG)))
		limits.RecordUpload(ctx, pk)
		assert.ErrorIs(t, limits.CheckUpload(ctx, pk, "image/png", len(tierTestPNG)), core.ErrDailyUploadLimitReached)
	})
}

func TestBatchUpload_AppliesTierLimits(t *testing.T) {
	svc, blobs, _, _, _ := setupBatchTest(t)
	svc.limits = newImageOnlyLimits(t, 1<<20, 0)

	resp, err := svc.Upload(context.Background(), &core.BatchUploadRequest{
		Pubkey: "testpubkey",
		Files: []core.BatchUploadFile{
			{Filename: "a.png", MimeType: "image/png", Size: int64(len(tierTestPNG)), Reader: bytes.NewReader(tierTestPNG)},
			{Filename: "b.txt", MimeType: "image/png", Size: int64(len(tierTestText)), Reader: bytes.NewReader(tierTestText)},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, resp.SuccessCount)
	assert.True(t, resp.Results[0].Success)
	assert.False(t, resp.Results[1].Success, "text declared as an image is still text")
	assert.Equal(t, core.ErrUploadMimeTypeNotAllowed.Error(), resp.Results[1].Error)
	assert.Len(t, blobs.blobs, 1)
}
