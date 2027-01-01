package bud04

import (
	"context"
	"fmt"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// A mirror request for a blob this server may already hold must not treat a
// failed lookup as "not held" and go fetch it again: it must report that the
// server cannot answer right now.

type unreachableBlobs struct{ core.BlobStorage }

// GetDescriptor fails the same way: the store cannot be reached.
func (u unreachableBlobs) GetDescriptor(ctx context.Context, h string) (*core.Blob, error) {
	return u.GetFromHash(ctx, h)
}

func (unreachableBlobs) GetFromHash(context.Context, string) (*core.Blob, error) {
	return nil, fmt.Errorf("%w: connection refused", core.ErrBlobUnavailable)
}

type allowAll struct{ core.ACRStorage }

func (allowAll) Validate(context.Context, string, core.ACRResource) error { return nil }

type roomyQuota struct{ core.QuotaService }

func (roomyQuota) CheckQuota(context.Context, string, int64) error { return nil }

type mirrorLookupServices struct{ core.Services }

func (mirrorLookupServices) Blob() core.BlobStorage   { return unreachableBlobs{} }
func (mirrorLookupServices) ACR() core.ACRStorage     { return allowAll{} }
func (mirrorLookupServices) Quota() core.QuotaService { return roomyQuota{} }

func TestMirror_LookupFailureIsNotANewFetch(t *testing.T) {
	src, _ := url.Parse("https://source.invalid/blob")
	_, err := MirrorBlob(
		context.Background(),
		mirrorLookupServices{},
		"http://test.invalid",
		"00000000000000000000000000000000000000000000000000000000000000c3",
		"00000000000000000000000000000000000000000000000000000000000000e5",
		*src,
		core.EncryptionModeNone,
	)
	assert.ErrorIs(t, err, core.ErrBlobUnavailable)
}
