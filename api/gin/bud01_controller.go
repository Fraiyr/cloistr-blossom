package gin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/media"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/membudget"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/metrics"
	bud01 "git.aegis-hq.xyz/coldforge/cloistr-blossom/src/bud-01"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	clerrors "git.aegis-hq.xyz/coldforge/cloistr-common/errors"
	"github.com/gabriel-vasile/mimetype"
	"github.com/gin-gonic/gin"
)

// variantCacheKey generates a cache key for a processed image variant.
func variantCacheKey(hash string, opts media.ProcessOptions) string {
	return fmt.Sprintf("variant:%s_%dx%d_%s_%v", hash, opts.Width, opts.Height, opts.Format, opts.Crop)
}

// blobContentType returns the Content-Type to serve for a blob: the stored
// type when it parses as a media type, otherwise a sniff of the content,
// otherwise application/octet-stream. content is only called when the stored
// type is unusable, so HEAD can avoid loading the bytes in the common case.
//
// The stored type is not trusted for safety: the inline/attachment decision,
// nosniff and the sandbox CSP in setSecurityHeaders are applied to whatever
// this returns.
func blobContentType(stored string, content func() []byte) string {
	if mt, params, err := mime.ParseMediaType(stored); err == nil && strings.Contains(mt, "/") {
		if formatted := mime.FormatMediaType(mt, params); formatted != "" {
			return formatted
		}
	}
	if data := content(); data != nil {
		return mimetype.Detect(data).String()
	}
	return "application/octet-stream"
}

// setSecurityHeaders sets security headers for blob responses. contentType
// must be the Content-Type actually served. Safe media types (images except
// SVG, video, audio, PDF) are served inline for preview; everything else is
// forced to download to prevent XSS/execution.
func setSecurityHeaders(ctx *gin.Context, contentType, hash string) {
	// Always prevent MIME sniffing
	ctx.Header("X-Content-Type-Options", "nosniff")

	// Sandbox content to prevent script execution even if rendered
	ctx.Header("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'; media-src 'self'")

	// Determine if content is safe to display inline
	safeForInline := isSafeForInline(contentType)

	if safeForInline {
		ctx.Header("Content-Disposition", "inline")
	} else {
		// Force download for potentially dangerous content
		ctx.Header("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", hash))
	}
}

// isSafeForInline returns true for media types that are safe to render in
// browser. It is an allowlist: unparseable types, any +xml type and any SVG
// variant (SVG can carry scripts) are not safe.
func isSafeForInline(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil || strings.HasSuffix(mt, "+xml") || strings.HasPrefix(mt, "image/svg") {
		return false
	}
	if strings.HasPrefix(mt, "image/") || strings.HasPrefix(mt, "video/") || strings.HasPrefix(mt, "audio/") {
		return true
	}
	// PDF (rendered by browser PDF viewer, sandboxed)
	return mt == "application/pdf"
}

// processOptionsFromQuery reads the image processing parameters of a blob
// request and reports whether any processing was requested.
func processOptionsFromQuery(ctx *gin.Context) (media.ProcessOptions, bool) {
	width, _ := strconv.Atoi(ctx.Query("width"))
	height, _ := strconv.Atoi(ctx.Query("height"))

	opts := media.ProcessOptions{
		Width:  media.SnapSize(width),
		Height: media.SnapSize(height),
	}

	// Handle thumbnail presets
	switch ctx.Query("thumbnail") {
	case "small":
		opts.Width, opts.Height, opts.Crop = 150, 150, true
	case "medium":
		opts.Width, opts.Height, opts.Crop = 300, 300, true
	case "large":
		opts.Width, opts.Height, opts.Crop = 600, 600, true
	}

	// Handle format conversion
	switch ctx.Query("format") {
	case "jpeg", "jpg":
		opts.Format = media.FormatJPEG
	case "png":
		opts.Format = media.FormatPNG
	case "webp":
		opts.Format = media.FormatWebP
	}
	// "gif" is not an output any more: an animated original is served as it
	// is, and a resize of a GIF comes back as PNG.

	return opts, opts.Width > 0 || opts.Height > 0 || opts.Format != ""
}

// redirectToCDN redirects an unprocessed blob request to the CDN when CDN
// redirects are enabled, and reports whether it did. GET and HEAD share it so
// both answer with the same status and Location.
func redirectToCDN(ctx *gin.Context, services core.Services, hash string) bool {
	if !services.CDN().ShouldRedirect() {
		return false
	}
	// The CDN serves the storage object, which for a server-encrypted blob is
	// ciphertext: serve those directly. If the mode cannot be read, do not
	// redirect either; the direct path decides.
	if desc, err := services.Blob().GetDescriptor(ctx.Request.Context(), hash); err != nil || desc.EncryptionMode == core.EncryptionModeServer {
		return false
	}
	cdnURL, err := services.CDN().GetBlobURL(ctx.Request.Context(), hash, "")
	if err != nil || cdnURL == "" {
		return false
	}
	ctx.Redirect(http.StatusFound, cdnURL)
	if ctx.Request.Method == http.MethodGet {
		metrics.DownloadsTotal.WithLabelValues("cdn_redirect").Inc()
	}
	return true
}

// lookupRetryAfterSeconds is the Retry-After sent when a blob lookup fails
// because the database or object store could not be reached.
const lookupRetryAfterSeconds = 5

// abortLookupUnavailable answers 503 with Retry-After for a lookup that failed
// for any reason other than the blob being absent. The message is fixed so no
// internal error text (addresses, driver messages) reaches the client.
func abortLookupUnavailable(ctx *gin.Context) {
	clerrors.ServiceUnavailable(clerrors.CodeServiceUnavailable,
		"storage is temporarily unavailable; try again shortly", lookupRetryAfterSeconds).Abort(ctx)
}

// abortOnLookupFailure answers for err when it is a lookup failure and reports
// whether it did: 503 for core.ErrBlobUnavailable, 404 for core.ErrBlobNotFound.
func abortOnLookupFailure(ctx *gin.Context, err error) bool {
	switch {
	case errors.Is(err, core.ErrBlobUnavailable):
		abortLookupUnavailable(ctx)
	case errors.Is(err, core.ErrBlobNotFound):
		clerrors.NotFound(clerrors.CodeResourceNotFound, core.ErrBlobNotFound.Error()).Abort(ctx)
	default:
		return false
	}
	return true
}

func getBlob(
	services core.Services,
) gin.HandlerFunc {
	processor := media.NewImageProcessor()

	return func(ctx *gin.Context) {
		pathParts := strings.Split(ctx.Param("hash"), ".")
		hash := pathParts[0]
		if !sha256Regex.MatchString(hash) {
			metrics.DownloadsTotal.WithLabelValues("error").Inc()
			clerrors.BadRequest(clerrors.CodeInvalidInput, "hash must be 64 hex characters").Abort(ctx)
			return
		}

		opts, needsProcessing := processOptionsFromQuery(ctx)

		if !needsProcessing && redirectToCDN(ctx, services, hash) {
			return
		}

		// Check cache for processed variants, which are served only while the
		// file itself is: a deleted file must not live on in the cache.
		exists := false
		if needsProcessing {
			var err error
			if exists, err = services.Blob().Exists(ctx.Request.Context(), hash); err != nil {
				metrics.DownloadsTotal.WithLabelValues("error").Inc()
				abortLookupUnavailable(ctx)
				return
			}
		}
		if exists {
			// Too large to process: serve the original, decided from the
			// recorded size before the file is fetched.
			if desc, err := services.Blob().GetDescriptor(ctx.Request.Context(), hash); err == nil && desc.Size > media.MaxProcessBytes {
				needsProcessing, exists = false, false
			}
		}
		if exists {
			cacheKey := variantCacheKey(hash, opts)
			if cached, ok := services.Cache().Get(ctx.Request.Context(), cacheKey); ok {
				contentType := media.FormatToContentType(opts.Format)
				if contentType == "" {
					contentType = "image/jpeg"
				}
				setSecurityHeaders(ctx, contentType, hash)
				ctx.Header("Content-Type", contentType)
				ctx.Header("Content-Length", strconv.Itoa(len(cached)))
				ctx.Header("X-Cache", "HIT")
				_, _ = ctx.Writer.Write(cached)
				ctx.Status(http.StatusOK)
				metrics.DownloadsTotal.WithLabelValues("success").Inc()
				metrics.DownloadBytes.Add(float64(len(cached)))
				return
			}
		}

		// A plain download is streamed from the object store: Range, HEAD-like
		// conditional requests and Content-Length come from ServeContent, and
		// memory stays at the copy buffer. What cannot be streamed (a file
		// this server encrypted, one held only in the database) goes on below,
		// whole and under the budget.
		if !needsProcessing {
			if st, err := services.Blob().OpenStream(ctx.Request.Context(), hash); err == nil {
				defer st.Content.Close()
				contentType := blobContentType(st.Blob.Type, func() []byte {
					head := make([]byte, 3072)
					n, _ := io.ReadFull(st.Content, head)
					_, _ = st.Content.Seek(0, io.SeekStart)
					return head[:n]
				})
				setSecurityHeaders(ctx, contentType, hash)
				ctx.Header("Content-Type", contentType)
				ctx.Header("ETag", `"`+hash+`"`)
				// One range per request: each range is its own read from the
				// store, so a request naming hundreds would cost hundreds.
				// With more than one, the whole file is the answer (RFC 9110
				// lets a server ignore Range).
				if strings.Contains(ctx.Request.Header.Get("Range"), ",") {
					ctx.Request.Header.Del("Range")
				}
				content := &failedReads{ReadSeeker: st.Content}
				counted := &countingResponse{ResponseWriter: ctx.Writer}
				http.ServeContent(counted, ctx.Request, "", time.Unix(st.Blob.Uploaded, 0), content)
				metrics.DownloadBytes.Add(float64(counted.n)) // what was sent: a range, or nothing for a 304
				if content.err != nil && ctx.Request.Context().Err() == nil {
					metrics.DownloadsTotal.WithLabelValues("error").Inc()
					if counted.n == 0 {
						// The store has the file but would not give it. Nothing has
						// been sent (gin sends the status with the first byte of
						// the body): say so, not 200 without a body.
						for _, h := range []string{"Accept-Ranges", "Content-Disposition", "Content-Length", "Content-Range", "Content-Type", "ETag", "Last-Modified"} {
							ctx.Writer.Header().Del(h)
						}
						abortLookupUnavailable(ctx)
					}
					return
				}
				metrics.DownloadsTotal.WithLabelValues("success").Inc()
				return
			}
		}

		// Room in the memory budget for the whole file, before it is read.
		if desc, err := services.Blob().GetDescriptor(ctx.Request.Context(), hash); err == nil && desc != nil {
			release, ok := membudget.ReserveFile(desc.Size)
			if !ok {
				abortDownloadsBusy(ctx)
				return
			}
			defer release()
		}
		// Take the place in the decode queue before fetching the file, so a
		// request that waits holds no memory.
		// The slot is given back as soon as the picture is made, and before
		// any answer is written: a slow reader must not hold it.
		releaseDecode := func() {}
		fetchCtx := ctx.Request.Context()
		if needsProcessing && exists {
			release, err := media.Reserve()
			if err != nil {
				abortImageLimit(ctx, err)
				return
			}
			var once sync.Once
			releaseDecode = func() { once.Do(release) }
			defer releaseDecode()
			opts.SlotHeld = true
			// Nor may a hanging object store.
			var cancel context.CancelFunc
			fetchCtx, cancel = context.WithTimeout(fetchCtx, slotFetchTimeout)
			defer cancel()
		}
		blob, err := bud01.GetBlob(
			fetchCtx,
			services,
			hash,
		)
		if err != nil {
			releaseDecode()
		}
		if errors.Is(err, bud01.ErrBlobUndecryptable) {
			// A key problem on this server, not a missing blob: say so
			// loudly instead of 404, and never fall back to the stored bytes.
			metrics.DownloadsTotal.WithLabelValues("error").Inc()
			clerrors.InternalError(clerrors.CodeDownloadFailed, err.Error()).Abort(ctx)
			return
		}
		if err != nil && !errors.Is(err, core.ErrBlobNotFound) {
			// The database or object store could not answer. That is not
			// "gone": a client told 404 would offer to forget the file.
			metrics.DownloadsTotal.WithLabelValues("error").Inc()
			abortLookupUnavailable(ctx)
			return
		}
		if err != nil {
			// Check federation for fallback URLs
			if federation := services.Federation(); federation != nil && federation.IsEnabled() {
				fallbackURLs, fallbackErr := federation.GetFallbackURLs(ctx.Request.Context(), hash)
				if fallbackErr == nil && len(fallbackURLs) > 0 {
					// Return 404 with fallback URLs in header
					ctx.Header("X-Fallback-URLs", strings.Join(fallbackURLs, ", "))
					metrics.DownloadsTotal.WithLabelValues("fallback").Inc()
					clerrors.NotFound(clerrors.CodeResourceNotFound, "blob not found locally, check X-Fallback-URLs header for alternative sources").Abort(ctx)
					return
				}
			}

			metrics.DownloadsTotal.WithLabelValues("error").Inc()
			clerrors.NotFound(clerrors.CodeResourceNotFound, core.ErrBlobNotFound.Error()).Abort(ctx)
			return
		}

		fileBytes := blob.Blob
		writeOriginal := func() {
			releaseDecode()
			contentType := blobContentType(blob.Type, func() []byte { return fileBytes })
			setSecurityHeaders(ctx, contentType, hash)
			ctx.Header("Content-Type", contentType)
			ctx.Header("Content-Length", strconv.Itoa(len(fileBytes)))
			_, _ = ctx.Writer.Write(fileBytes)
			ctx.Status(http.StatusOK)
			metrics.DownloadsTotal.WithLabelValues("success").Inc()
			metrics.DownloadBytes.Add(float64(len(fileBytes)))
		}

		// If no processing requested, return original
		if !needsProcessing {
			writeOriginal()
			return
		}

		// Only image content is processed; the decision is made on the bytes.
		if !media.IsImage(mimetype.Detect(fileBytes).String()) {
			writeOriginal()
			return
		}

		// Process image
		result, err := processor.Process(bytes.NewReader(fileBytes), opts)
		releaseDecode()
		if errors.Is(err, media.ErrImageBusy) {
			abortImageLimit(ctx, err)
			return
		}
		if err != nil {
			// On processing error, a picture over a decode limit included,
			// return the original: serving it costs no decode.
			writeOriginal()
			return
		}

		// Cache the processed result (1 hour TTL). Never for a server-encrypted
		// blob: the variant is plaintext, and the cache is shared with other
		// services, so caching it would undo encryption at rest.
		if blob.EncryptionMode != core.EncryptionModeServer {
			cacheKey := variantCacheKey(hash, opts)
			services.Cache().Set(ctx.Request.Context(), cacheKey, result.Data, time.Hour)
		}

		setSecurityHeaders(ctx, result.ContentType, hash)
		ctx.Header("Content-Type", result.ContentType)
		ctx.Header("Content-Length", strconv.Itoa(len(result.Data)))
		ctx.Header("X-Cache", "MISS")
		ctx.Header("X-Image-Width", strconv.Itoa(result.Width))
		ctx.Header("X-Image-Height", strconv.Itoa(result.Height))
		_, _ = ctx.Writer.Write(result.Data)
		ctx.Status(http.StatusOK)
		metrics.DownloadsTotal.WithLabelValues("success").Inc()
		metrics.DownloadBytes.Add(float64(len(result.Data)))
	}
}

func hasBlob(
	services core.Services,
) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		pathParts := strings.Split(ctx.Param("hash"), ".")
		hash := pathParts[0]

		if _, needsProcessing := processOptionsFromQuery(ctx); !needsProcessing && redirectToCDN(ctx, services, hash) {
			return
		}

		blob, err := bud01.GetBlobDescriptor(
			ctx.Request.Context(),
			services,
			hash,
		)
		if errors.Is(err, core.ErrBlobNotFound) {
			ctx.AbortWithStatus(http.StatusNotFound)
			return
		}
		if err != nil {
			ctx.Header("Retry-After", strconv.Itoa(lookupRetryAfterSeconds))
			ctx.AbortWithStatus(http.StatusServiceUnavailable)
			return
		}

		// Send the same Content-Type and security headers GET would. The
		// content is loaded only when the stored type is unusable and GET
		// would sniff it.
		contentType := blobContentType(blob.Type, func() []byte {
			head, err := services.Blob().Peek(ctx.Request.Context(), hash, 3072)
			if err != nil {
				return nil
			}
			return head
		})
		setSecurityHeaders(ctx, contentType, hash)
		ctx.Header("Content-Type", contentType)
		ctx.Header("Content-Length", strconv.FormatInt(blob.Size, 10))
		ctx.Status(http.StatusOK)
	}
}

// abortDownloadsBusy answers when the memory budget for whole files stayed
// full: 503 with Retry-After, never a partial file.
func abortDownloadsBusy(ctx *gin.Context) {
	metrics.DownloadsTotal.WithLabelValues("busy").Inc()
	ctx.Header("Retry-After", "5")
	clerrors.New(clerrors.CodeServiceUnavailable, "the server is sending many large files right now; please try again in a few seconds", http.StatusServiceUnavailable).Abort(ctx)
}

// slotFetchTimeout bounds reading the stored file while the decode slot is
// held, so a hanging object store cannot block every thumbnail.
const slotFetchTimeout = 10 * time.Second

// failedReads remembers the error of a failed read.
type failedReads struct {
	io.ReadSeeker
	err error
}

func (f *failedReads) Read(p []byte) (int, error) {
	n, err := f.ReadSeeker.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		f.err = err
	}
	return n, err
}

// countingResponse counts the body bytes written, for the download figure.
type countingResponse struct {
	http.ResponseWriter
	n int64
}

func (c *countingResponse) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.n += int64(n)
	return n, err
}
