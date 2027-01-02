package service

import (
	"errors"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
)

var errHidingIsOpenToAnybody = errors.New("moderation.hide_reported_csam lets any stranger take any file offline by reporting it; set hide_reported_csam_known_risk as well if that is what you want")

// moderationReady refuses moderation settings whose effect is easily missed.
func moderationReady(m *config.ModerationConfig) error {
	if m.HideReportedCSAM && !m.HideReportedCSAMKnownRisk {
		return errHidingIsOpenToAnybody
	}
	return nil
}
