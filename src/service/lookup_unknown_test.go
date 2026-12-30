package service

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// A lookup that could not be completed must never be reported as "does not
// exist": a client would drop the file, or a delete would go ahead without
// knowing what it credits.

func unavailable(hash string) error {
	return fmt.Errorf("blob %s: %w: %w", hash, core.ErrBlobUnavailable, errors.New("connection refused"))
}

// unavailableLookups answers every lookup as "could not be completed".
type unavailableLookups struct{ *mockBlobStorage }

func (u unavailableLookups) GetDescriptor(_ context.Context, hash string) (*core.Blob, error) {
	return nil, unavailable(hash)
}

func (u unavailableLookups) GetFromHash(_ context.Context, hash string) (*core.Blob, error) {
	return nil, unavailable(hash)
}

const unknownHash = "00000000000000000000000000000000000000000000000000000000000000e5"

func TestBatchStatus_FailedLookupIsNotAbsent(t *testing.T) {
	svc, blobs, _, _, _ := setupBatchTest(t)
	svc.blobStorage = unavailableLookups{blobs}

	_, err := svc.Status(context.Background(), &core.BatchStatusRequest{Hashes: []string{unknownHash}})
	require.ErrorIs(t, err, core.ErrBlobUnavailable)
}

func TestBatchDownload_FailedLookupIsNotAbsent(t *testing.T) {
	svc, blobs, _, _, _ := setupBatchTest(t)
	svc.blobStorage = unavailableLookups{blobs}

	_, _, err := svc.Download(context.Background(), &core.BatchDownloadRequest{Hashes: []string{unknownHash}})
	require.ErrorIs(t, err, core.ErrBlobUnavailable)
}

func TestBatchDelete_FailedLookupLeavesTheFile(t *testing.T) {
	svc, blobs, _, _, _ := setupBatchTest(t)
	pk := "testpubkey"
	blobs.blobs[unknownHash] = &core.Blob{Sha256: unknownHash, Pubkey: pk, Size: 5}
	blobs.references[unknownHash] = map[string]bool{pk: true}
	svc.blobStorage = unavailableLookups{blobs}

	resp, err := svc.Delete(context.Background(), pk, &core.BatchDeleteRequest{Hashes: []string{unknownHash}})
	require.NoError(t, err)
	assert.False(t, resp.Results[0].Success)
	assert.True(t, blobs.references[unknownHash][pk], "the reference must stay while its size is unknown")
}

// reportBlobs is the blob service as moderation sees it. GetFromHash answers
// as the blob service does when a file's content is missing from object
// storage; only the record is needed to remove it.
type reportBlobs struct {
	core.BlobStorage
	descErr error
	delErr  error
	deleted int
}

func (b *reportBlobs) GetFromHash(_ context.Context, hash string) (*core.Blob, error) {
	return nil, fmt.Errorf("blob %s: %w", hash, core.ErrBlobNotFound)
}

func (b *reportBlobs) GetDescriptor(_ context.Context, hash string) (*core.Blob, error) {
	if b.descErr != nil {
		return nil, b.descErr
	}
	return &core.Blob{Sha256: hash, Pubkey: rmAlice, Size: 3}, nil
}

func (b *reportBlobs) DeleteFromHash(context.Context, string) error {
	b.deleted++
	return b.delErr
}

func TestActionReportRemoved(t *testing.T) {
	cases := []struct {
		name        string
		blobs       *reportBlobs
		wantErr     bool
		wantDeletes int
		wantStatus  core.ReportStatus
	}{
		{"content missing from storage is still removed", &reportBlobs{}, false, 1, core.ReportStatusActioned},
		{"a failed delete fails the action", &reportBlobs{delErr: errors.New("storage refused")}, true, 1, core.ReportStatusPending},
		{"a failed lookup fails the action", &reportBlobs{descErr: unavailable(rmHash)}, true, 0, core.ReportStatusPending},
		{"a file already gone is done", &reportBlobs{descErr: fmt.Errorf("blob: %w", core.ErrBlobNotFound)}, false, 0, core.ReportStatusActioned},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, queries, _, _ := removalEnv(t)
			mod, err := NewModerationService(queries, tc.blobs, nil, zap.NewNop())
			require.NoError(t, err)
			ctx := context.Background()
			report, err := mod.CreateReport(ctx, rmBob, rmHash, "", core.ReportReasonAbuse, "")
			require.NoError(t, err)

			_, err = mod.ActionReport(ctx, report.ID, core.ReportActionRemoved, rmBob)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantDeletes, tc.blobs.deleted)
			got, err := mod.GetReport(ctx, report.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.wantStatus, got.Status)
			removed, err := mod.IsHashRemoved(ctx, rmHash)
			require.NoError(t, err)
			assert.True(t, removed, "the hash goes on the removed list first, so no route can store it again")
		})
	}
}

func (u unavailableLookups) GetStoredDescriptor(ctx context.Context, hash string) (*core.Blob, error) {
	return u.GetDescriptor(ctx, hash)
}

func (b *reportBlobs) GetStoredDescriptor(ctx context.Context, hash string) (*core.Blob, error) {
	return b.GetDescriptor(ctx, hash)
}
