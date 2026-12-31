package gin

import (
	"slices"
	"strings"

	"github.com/gin-gonic/gin"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	clerrors "git.aegis-hq.xyz/coldforge/cloistr-common/errors"
)

// ownerOnly guards what changes a file's extras or makes the server work on it:
// subtitles, conversion, pins and torrents. The signed token must name this
// very file, and the caller must own it. It runs after nostrAuthMiddleware.
func ownerOnly(services core.Services) gin.HandlerFunc {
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
