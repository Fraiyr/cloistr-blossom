package service

import (
	"testing"

	"github.com/stretchr/testify/require"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
)

func TestModerationReady_HidingNeedsASecondWord(t *testing.T) {
	require.NoError(t, moderationReady(&config.ModerationConfig{}))
	require.ErrorIs(t, moderationReady(&config.ModerationConfig{HideReportedCSAM: true}), errHidingIsOpenToAnybody)
	require.NoError(t, moderationReady(&config.ModerationConfig{HideReportedCSAM: true, HideReportedCSAMKnownRisk: true}))
}
