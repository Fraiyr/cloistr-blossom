package service

import (
	"context"

	"github.com/gabriel-vasile/mimetype"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/metrics"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// aiUploadScreen applies the automated content scan to every save. The type
// comes from the bytes, not from what the client declared, so a declared
// type cannot route an image around the scan.
type aiUploadScreen struct {
	ai  core.AIModerationService
	log *zap.Logger
}

func newAIUploadScreen(ai core.AIModerationService, log *zap.Logger) core.UploadScreen {
	return &aiUploadScreen{ai: ai, log: log}
}

func (s *aiUploadScreen) Screen(ctx context.Context, pubkey, hash string, data []byte) error {
	if s.ai == nil || !s.ai.IsEnabled() {
		return nil
	}
	mimeType := mimetype.Detect(data).String()
	if !s.ai.ShouldScan(mimeType, int64(len(data))) {
		return nil
	}
	result, err := s.ai.ScanContent(ctx, &core.ScanRequest{
		Hash:     hash,
		Data:     data,
		MimeType: mimeType,
		Size:     int64(len(data)),
		Pubkey:   pubkey,
	})
	if err != nil {
		// Same as the upload route has always done: a scan that cannot run
		// does not block the upload. The removed-hash check is separate and
		// fails closed.
		s.log.Warn("upload scan failed; storing unscanned", zap.String("hash", hash), zap.Error(err))
		return nil
	}
	switch result.RecommendedAction {
	case core.ScanActionBlock:
		metrics.BlockedUploadsTotal.Inc()
		return core.ErrContentBlocked
	case core.ScanActionQuarantine:
		_ = s.ai.QuarantineBlob(ctx, hash, pubkey, result)
		return core.ErrContentQuarantined
	}
	return nil
}
