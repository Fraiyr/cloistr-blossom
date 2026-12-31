package gin

import (
	"slices"
	"strings"

	"github.com/gin-gonic/gin"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	clerrors "git.aegis-hq.xyz/coldforge/cloistr-common/errors"
)

// ownerOnly guards what makes the server work on a file (conversion): the
// signed token must name this very file, and the caller must own it. It runs
// after nostrAuthMiddleware.
func ownerOnly(services core.Services) gin.HandlerFunc {
	return ownerGuard(services, false)
}

// stewardOnly guards what changes a file's extras for everybody: subtitles,
// pin and torrent. Owning the same bytes is not enough, since anybody can
// upload a public file again; only the steward may (see BlobStorage.Steward).
func stewardOnly(services core.Services) gin.HandlerFunc {
	return ownerGuard(services, true)
}

func ownerGuard(services core.Services, steward bool) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		hash := ctx.Param("hash")
		if !sha256Regex.MatchString(hash) || hash != strings.ToLower(hash) {
			clerrors.BadRequest(clerrors.CodeInvalidInput, "hash must be 64 lowercase hex characters").Abort(ctx)
			return
		}
		named, _ := ctx.Get("xs")
		if xs, _ := named.([]string); !slices.Contains(xs, hash) {
			clerrors.Forbidden(clerrors.CodeAccessDenied, "the token does not name this file").Abort(ctx)
			return
		}
		exists, err := services.Blob().Exists(ctx.Request.Context(), hash)
		if err != nil {
			abortLookupUnavailable(ctx)
			return
		}
		if !exists {
			clerrors.NotFound(clerrors.CodeResourceNotFound, core.ErrBlobNotFound.Error()).Abort(ctx)
			return
		}
		if steward {
			who, err := services.Blob().Steward(ctx.Request.Context(), hash)
			if err != nil {
				abortLookupUnavailable(ctx)
				return
			}
			if who == "" || who != ctx.GetString("pk") {
				clerrors.Forbidden(clerrors.CodeAccessDenied, "only the file's first uploader, or its oldest owner once they have deleted it, can change this").Abort(ctx)
			}
			return
		}
		owns, err := services.Blob().HasReference(ctx.Request.Context(), ctx.GetString("pk"), hash)
		if err != nil {
			abortLookupUnavailable(ctx)
			return
		}
		if !owns {
			clerrors.Forbidden(clerrors.CodeAccessDenied, "only an owner of this file can do that").Abort(ctx)
		}
	}
}
