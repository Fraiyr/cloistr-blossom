package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

type recordingScreen struct {
	refuse error
	saw    []byte
}

func (s *recordingScreen) Screen(_ context.Context, _, _ string, data []byte) error {
	s.saw = data
	return s.refuse
}

// The content scan runs on every save, so no upload route can skip it.
func TestSaveWithDedup_RunsTheUploadScreen(t *testing.T) {
	for _, refusal := range []error{core.ErrContentBlocked, core.ErrContentQuarantined} {
		_, _, _, blobs := removalEnv(t)
		screen := &recordingScreen{refuse: refusal}
		blobs.(*blobService).setUploadScreen(screen)
		data := []byte("bytes the scan refuses")
		hash := hashOf(data)

		_, _, err := blobs.SaveWithDedup(context.Background(), rmAlice, hash, "", int64(len(data)), "text/plain", data, 1, core.EncryptionModeNone)
		require.ErrorIs(t, err, refusal)
		assert.Equal(t, data, screen.saw)
		requireNotStored(t, blobs, hash)
	}

	_, _, _, blobs := removalEnv(t)
	blobs.(*blobService).setUploadScreen(&recordingScreen{})
	data := []byte("bytes the scan allows")
	_, _, err := blobs.SaveWithDedup(context.Background(), rmAlice, hashOf(data), "", int64(len(data)), "text/plain", data, 1, core.EncryptionModeNone)
	require.NoError(t, err)
}
