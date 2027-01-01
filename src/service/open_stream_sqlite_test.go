package service

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

func TestOpenStreamServesThePlainFileAndRefusesAMissingObject(t *testing.T) {
	_, _, store, blobs := removalEnv(t)
	ctx := context.Background()
	_, err := saveRm(ctx, blobs, rmAlice)
	require.NoError(t, err)

	st, err := blobs.OpenStream(ctx, rmHash)
	require.NoError(t, err)
	got, err := io.ReadAll(st.Content)
	require.NoError(t, err)
	require.NoError(t, st.Content.Close())
	whole, err := blobs.GetFromHash(ctx, rmHash)
	require.NoError(t, err)
	require.Equal(t, whole.Blob, got)

	// No object in the store (a file held only in the database, or lost):
	// not streamed; the whole-file way knows what to do.
	require.NoError(t, store.Delete(ctx, rmHash))
	_, err = blobs.OpenStream(ctx, rmHash)
	require.ErrorIs(t, err, core.ErrNotStreamable)
}
