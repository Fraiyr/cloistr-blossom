package gin

import (
	"errors"
	"fmt"
	clerrors "git.aegis-hq.xyz/coldforge/cloistr-common/errors"
	"io"
	"net/http"
	"strconv"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/metrics"
	bud02 "git.aegis-hq.xyz/coldforge/cloistr-blossom/src/bud-02"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	"github.com/gin-gonic/gin"
)

func uploadBlob(
	services core.Services,
	cdnBaseUrl string,
) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		// Check if pubkey is blocked
		pubkey := ctx.GetString("pk")
		if pubkey != "" && refuseBlockedUploader(ctx, services.Moderation(), pubkey) {
			return
		}

		// Pre-flight size check: reject based on Content-Length BEFORE buffering
		// the body so oversize uploads don't consume server memory. We use the
		// global max_upload_size_bytes as the ceiling here; per-tier caps are
		// applied after the body is read in UploadBlob.
		if maxSize := services.Settings().GetMaxUploadSizeBytes(); maxSize > 0 {
			if cl := ctx.Request.ContentLength; cl > 0 && cl > int64(maxSize) {
				clerrors.BadRequest(clerrors.CodeInvalidInput,
					fmt.Sprintf("content-length %d exceeds the maximum upload size of %d bytes", cl, maxSize),
				).Abort(ctx)
				return
			}
		}

		release, ok := reserveBody(ctx, int64(services.Settings().GetMaxUploadSizeBytes()))
		if !ok {
			return
		}
		defer release()
		bodyBytes, err := io.ReadAll(ctx.Request.Body)
		defer func(body io.ReadCloser) {
			err := body.Close()
			if err != nil {

			}
		}(ctx.Request.Body)
		if err != nil {
			abortBodyError(ctx, err)
			return
		}

		// Determine encryption mode from header
		// Valid values: "none", "server", "e2e"
		// Default to "none" which will use server encryption if enabled
		encryptionMode := core.EncryptionModeNone
		if encHeader := ctx.GetHeader("X-Encryption"); encHeader != "" {
			switch encHeader {
			case "server":
				encryptionMode = core.EncryptionModeServer
			case "e2e":
				encryptionMode = core.EncryptionModeE2E
			case "none":
				encryptionMode = core.EncryptionModeNone
			default:
				clerrors.BadRequest(clerrors.CodeInvalidInput, "invalid encryption mode: valid values are none, server, e2e").Abort(ctx)
				return
			}
		}

		// Validate optional X-Expiration header before storing anything so a
		// malformed value never leaves an orphaned blob behind.
		expiresAt, hasExpiration, ok := parseUploadExpiration(ctx)
		if !ok {
			return
		}

		blobDescriptor, err := bud02.UploadBlob(
			ctx.Request.Context(),
			services,
			cdnBaseUrl,
			ctx.GetString("x"),
			ctx.GetString("pk"),
			bodyBytes,
			encryptionMode,
			ctx.GetHeader("Content-Type"),
		)
		if err != nil {
			metrics.UploadsTotal.WithLabelValues("error", string(encryptionMode)).Inc()
			if errors.Is(err, core.ErrBlobUnavailable) {
				abortLookupUnavailable(ctx)
				return
			}
			if abortOnScreenRefusal(ctx, err) || abortOnAccount(ctx, err) {
				return
			}
			clerrors.BadRequest(clerrors.CodeUploadFailed, err.Error()).Abort(ctx)
			return
		}

		// Record successful upload metrics
		metrics.UploadsTotal.WithLabelValues("success", string(blobDescriptor.EncryptionMode)).Inc()
		metrics.UploadBytes.Add(float64(len(bodyBytes)))

		// Honor the requested expiration (best-effort; blob is already stored).
		applyUploadExpiration(ctx, services, blobDescriptor.Sha256, expiresAt, hasExpiration)

		// Publish to federation if enabled (async, non-blocking)
		if federation := services.Federation(); federation != nil && federation.IsEnabled() {
			go federation.PublishBlobAsync(ctx.Request.Context(), blobDescriptor)
		}

		ctx.JSON(
			http.StatusOK,
			fromDomainBlobDescriptor(blobDescriptor),
		)
	}
}

func listBlobs(
	services core.Services,
) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		pubkey := ctx.Param("pubkey")

		if ctx.GetString("pk") != pubkey {
			ctx.AbortWithStatus(http.StatusForbidden)
			return
		}

		// Parse filter parameters from query string
		filter := parseBlobFilter(ctx)

		// Use filtered query if any filters are specified
		if filter != nil {
			result, err := services.Blob().GetFromPubkeyWithFilter(
				ctx.Request.Context(),
				pubkey,
				filter,
			)
			if err != nil {
				// Filters are parsed above; a failure here is the database.
				abortLookupUnavailable(ctx)
				return
			}

			// Return response with pagination info
			ctx.JSON(http.StatusOK, blobListResponse{
				Blobs: fromSliceDomainBlobDescriptor(result.Blobs),
				Total: result.Total,
			})
			return
		}

		// Fall back to original behavior for backwards compatibility
		blobs, err := bud02.ListBlobs(
			ctx.Request.Context(),
			services,
			pubkey,
		)
		if err != nil {
			// An unreadable list is not an empty one, nor the caller's fault.
			abortLookupUnavailable(ctx)
			return
		}

		ctx.JSON(
			http.StatusOK,
			fromSliceDomainBlobDescriptor(blobs),
		)
	}
}

// blobListResponse is the response for filtered blob listings.
type blobListResponse struct {
	Blobs []*blobDescriptor `json:"blobs"`
	Total int64             `json:"total"`
}

// parseBlobFilter extracts filter parameters from query string.
// Returns nil if no filter parameters are specified.
func parseBlobFilter(ctx *gin.Context) *core.BlobFilter {
	filter := &core.BlobFilter{}
	hasFilter := false

	// Type prefix filter (e.g., "image/", "video/", "application/pdf")
	if t := ctx.Query("type"); t != "" {
		filter.TypePrefix = t
		hasFilter = true
	}

	// Since timestamp filter
	if since := ctx.Query("since"); since != "" {
		if ts, err := strconv.ParseInt(since, 10, 64); err == nil && ts > 0 {
			filter.Since = ts
			hasFilter = true
		}
	}

	// Until timestamp filter
	if until := ctx.Query("until"); until != "" {
		if ts, err := strconv.ParseInt(until, 10, 64); err == nil && ts > 0 {
			filter.Until = ts
			hasFilter = true
		}
	}

	// Limit for pagination
	if limit := ctx.Query("limit"); limit != "" {
		if l, err := strconv.Atoi(limit); err == nil && l > 0 && l <= 1000 {
			filter.Limit = l
			hasFilter = true
		}
	}

	// Offset for pagination
	if offset := ctx.Query("offset"); offset != "" {
		if o, err := strconv.Atoi(offset); err == nil && o >= 0 {
			filter.Offset = o
			hasFilter = true
		}
	}

	// Sort order (default: ascending by created)
	if sort := ctx.Query("sort"); sort == "desc" {
		filter.SortDesc = true
		hasFilter = true
	}

	if !hasFilter {
		return nil
	}

	return filter
}

func deleteBlob(
	services core.Services,
) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		if err := bud02.DeleteBlob(
			ctx.Request.Context(),
			services,
			ctx.GetString("pk"),
			ctx.Param("hash"),
			ctx.GetString("x"),
		); err != nil {
			if abortOnLookupFailure(ctx, err) {
				return
			}
			clerrors.BadRequest(clerrors.CodeInvalidInput, err.Error()).Abort(ctx)
			return
		}

		ctx.Status(http.StatusOK)
	}
}

// abortOnScreenRefusal answers for an upload the content scan refused and
// reports whether it did. The scan runs inside the blob service on every
// save, so every upload route maps its refusals the same way.
func abortOnScreenRefusal(ctx *gin.Context, err error) bool {
	switch {
	case errors.Is(err, core.ErrContentBlocked):
		clerrors.Forbidden(clerrors.CodeAccessDenied, core.ErrContentBlocked.Error()).Abort(ctx)
	case errors.Is(err, core.ErrContentQuarantined):
		ctx.AbortWithStatusJSON(http.StatusAccepted, gin.H{
			"message": core.ErrContentQuarantined.Error(),
			"status":  "quarantined",
		})
	default:
		return false
	}
	return true
}

// abortOnAccount answers for what every upload path asks about an account,
// and reports whether it did: 402 QUOTA_EXCEEDED when it has no room for the
// file, so an app can tell its user that their storage is full, and 503 with
// Retry-After when the account could not be checked.
func abortOnAccount(ctx *gin.Context, err error) bool {
	switch {
	case errors.Is(err, core.ErrQuotaExceeded):
		clerrors.New(clerrors.CodeQuotaExceeded, core.ErrQuotaExceeded.Error(), http.StatusPaymentRequired).Abort(ctx)
	case errors.Is(err, core.ErrAccountUnavailable):
		abortLookupUnavailable(ctx)
	default:
		return false
	}
	return true
}

// abortOnUploadRefusal answers for a save the blob service refused before
// storing anything, and reports whether it did: 503 when the removed list
// could not be read, 403 for a removed hash, and the scan's own answers.
func abortOnUploadRefusal(ctx *gin.Context, err error) bool {
	switch {
	case errors.Is(err, core.ErrBlobUnavailable):
		abortLookupUnavailable(ctx)
	case errors.Is(err, core.ErrHashRemoved):
		clerrors.Forbidden(clerrors.CodeAccessDenied, core.ErrHashRemoved.Error()).Abort(ctx)
	default:
		return abortOnScreenRefusal(ctx, err)
	}
	return true
}
