package service

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// HEAD tells an unusable stored type from the first bytes only.
func TestPeekReadsOnlyTheStart(t *testing.T) {
	_, _, _, blobs := removalEnv(t)
	ctx := context.Background()
	data := bytes.Repeat([]byte("x"), 3<<20)
	hash := hashOf(data)
	_, _, err := blobs.(*blobService).SaveWithDedup(ctx, rmAlice, hash, "", int64(len(data)), "", data, 1, "none")
	require.NoError(t, err)
	head, err := blobs.Peek(ctx, hash, 3072)
	require.NoError(t, err)
	require.Len(t, head, 3072)
}
