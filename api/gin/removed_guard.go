package gin

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	clerrors "git.aegis-hq.xyz/coldforge/cloistr-common/errors"
)

// refuseRemovedHash answers the ordinary 404 for a :hash on the removed list,
// and 503 when the list cannot be read: unknown is not "allowed". The answer is
// the same whatever the hash was removed for.
func refuseRemovedHash(services core.Services) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		hash, _, _ := strings.Cut(ctx.Param("hash"), ".")
		hash = strings.ToLower(hash)
		if !sha256Regex.MatchString(hash) {
			return // the handler answers for a malformed hash
		}
		removed, err := services.Moderation().IsHashRemoved(ctx.Request.Context(), hash)
		switch {
		case err != nil:
			abortLookupUnavailable(ctx)
		case removed && ctx.Request.Method == http.MethodHead:
			ctx.AbortWithStatus(http.StatusNotFound)
		case removed:
			clerrors.NotFound(clerrors.CodeResourceNotFound, core.ErrBlobNotFound.Error()).Abort(ctx)
		}
	}
}

// refuseMissingFile guards what is made from a file (thumbnails, streams,
// subtitles, torrents): it is served only while the file itself is. Some of it
// comes from a cache or the object store and would otherwise outlive the file.
// A removed or preserved file counts as missing.
func refuseMissingFile(services core.Services) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		exists, err := services.Blob().Exists(ctx.Request.Context(), strings.ToLower(ctx.Param("hash")))
		switch {
		case err != nil:
			abortLookupUnavailable(ctx)
		case !exists:
			clerrors.NotFound(clerrors.CodeResourceNotFound, core.ErrBlobNotFound.Error()).Abort(ctx)
		}
	}
}
