package media

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"

	"github.com/disintegration/imaging"
)

// ImageFormat represents an output image format.
type ImageFormat string

const (
	FormatJPEG ImageFormat = "jpeg"
	FormatPNG  ImageFormat = "png"
	FormatWebP ImageFormat = "webp"
	FormatGIF  ImageFormat = "gif"
)

// ThumbnailSize represents a standard thumbnail size.
type ThumbnailSize struct {
	Name   string
	Width  int
	Height int
}

// Standard thumbnail sizes.
var (
	ThumbnailSmall  = ThumbnailSize{Name: "small", Width: 150, Height: 150}
	ThumbnailMedium = ThumbnailSize{Name: "medium", Width: 300, Height: 300}
	ThumbnailLarge  = ThumbnailSize{Name: "large", Width: 600, Height: 600}

	DefaultThumbnailSizes = []ThumbnailSize{
		ThumbnailSmall,
		ThumbnailMedium,
		ThumbnailLarge,
	}
)

// ImageProcessor handles image transformations.
type ImageProcessor struct {
	// Quality for JPEG encoding (1-100)
	JPEGQuality int
	// Quality for WebP encoding (1-100)
	WebPQuality int
}

// NewImageProcessor creates a new image processor with default settings.
func NewImageProcessor() *ImageProcessor {
	return &ImageProcessor{
		JPEGQuality: 85,
		WebPQuality: 80,
	}
}

// ProcessOptions defines options for image processing.
type ProcessOptions struct {
	Width   int         // Target width (0 = preserve aspect ratio)
	Height  int         // Target height (0 = preserve aspect ratio)
	Format  ImageFormat // Output format
	Quality int         // Output quality (1-100, 0 = default)
	Crop    bool        // Center crop to exact dimensions
	// SlotHeld: the caller took the decode slot with Reserve before fetching
	// the file.
	SlotHeld bool
}

// ProcessResult contains the result of image processing.
type ProcessResult struct {
	Data        []byte
	Width       int
	Height      int
	Format      ImageFormat
	ContentType string
}

// IsImage checks if the MIME type is a supported image format.
func IsImage(mimeType string) bool {
	switch mimeType {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return true
	default:
		return false
	}
}

// Process transforms an image according to the given options.
func (p *ImageProcessor) Process(data io.Reader, opts ProcessOptions) (*ProcessResult, error) {
	src, err := io.ReadAll(data)
	if err != nil {
		return nil, fmt.Errorf("read image: %w", err)
	}
	if len(src) > MaxProcessBytes {
		return nil, fmt.Errorf("%w: %d bytes", ErrImageTooLarge, len(src))
	}
	_, format, err := checkDecodable(src)
	if err != nil {
		return nil, err
	}
	// The slot covers decoding, resizing and encoding: each costs memory in
	// proportion to the picture. A caller that fetched the file after
	// Reserve already holds it.
	if opts.SlotHeld {
		return p.process(src, format, opts)
	}
	return withDecodeSlot(func() (*ProcessResult, error) { return p.process(src, format, opts) })
}

// process is Process after the header checks, inside the decode slot.
func (p *ImageProcessor) process(src []byte, format string, opts ProcessOptions) (*ProcessResult, error) {
	// Re-encoding drops EXIF, so apply its orientation to the pixels first or
	// a portrait phone photo comes back sideways.
	img, err := decodeAs(format, src)
	if err != nil {
		return nil, fmt.Errorf("decode image: %w", err)
	}

	// Determine output format
	outputFormat := opts.Format
	if outputFormat == "" {
		outputFormat = ImageFormat(format)
	}

	// Resize if dimensions specified
	if opts.Width > 0 || opts.Height > 0 {
		bounds := img.Bounds()
		origWidth := bounds.Dx()
		origHeight := bounds.Dy()

		targetWidth := opts.Width
		targetHeight := opts.Height

		// If only one dimension specified, calculate the other to preserve aspect ratio
		if targetWidth > 0 && targetHeight == 0 {
			targetHeight = origHeight * targetWidth / origWidth
			if targetHeight == 0 {
				targetHeight = 1
			}
		} else if targetHeight > 0 && targetWidth == 0 {
			targetWidth = origWidth * targetHeight / origHeight
			if targetWidth == 0 {
				targetWidth = 1
			}
		}

		if opts.Crop {
			// Cut the source to the target's shape first, then resize. Fill
			// scales the short side up before cropping, so a 40,000 x 1 strip
			// became a 6,000,000 x 150 picture in memory.
			if int64(targetWidth)*int64(targetHeight) > MaxDecodePixels {
				return nil, fmt.Errorf("%w: %dx%d requested", ErrImageTooLarge, targetWidth, targetHeight)
			}
			cropW, cropH := origWidth, origHeight
			if int64(origWidth)*int64(targetHeight) > int64(origHeight)*int64(targetWidth) {
				cropW = int(int64(origHeight) * int64(targetWidth) / int64(targetHeight))
			} else {
				cropH = int(int64(origWidth) * int64(targetHeight) / int64(targetWidth))
			}
			cropW, cropH = max(cropW, 1), max(cropH, 1)
			img = imaging.CropAnchor(img, cropW, cropH, imaging.Center)
			img = imaging.Resize(img, targetWidth, targetHeight, imaging.Lanczos)
		} else {
			img = imaging.Fit(img, targetWidth, targetHeight, imaging.Lanczos)
		}
	}

	// Encode to output format
	var buf bytes.Buffer
	quality := opts.Quality
	if quality == 0 {
		quality = p.JPEGQuality
	}

	switch outputFormat {
	case FormatJPEG:
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality})
	case FormatPNG:
		encoder := png.Encoder{CompressionLevel: png.DefaultCompression}
		err = encoder.Encode(&buf, img)
	case FormatGIF:
		// Not an output: encoding a GIF quantizes every pixel and took 12 s
		// at the pixel limit. PNG keeps what a still GIF shows.
		err = (&png.Encoder{CompressionLevel: png.DefaultCompression}).Encode(&buf, img)
		outputFormat = FormatPNG
	case FormatWebP:
		// WebP encoding not directly supported by standard library
		// Fall back to JPEG for now
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality})
		outputFormat = FormatJPEG
	default:
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality})
		outputFormat = FormatJPEG
	}

	if err != nil {
		return nil, fmt.Errorf("encode image: %w", err)
	}

	bounds := img.Bounds()
	return &ProcessResult{
		Data:        buf.Bytes(),
		Width:       bounds.Dx(),
		Height:      bounds.Dy(),
		Format:      outputFormat,
		ContentType: FormatToContentType(outputFormat),
	}, nil
}

// GenerateThumbnail creates a square thumbnail of the specified size.
func (p *ImageProcessor) GenerateThumbnail(data io.Reader, size ThumbnailSize) (*ProcessResult, error) {
	return p.Process(data, ProcessOptions{
		Width:  size.Width,
		Height: size.Height,
		Crop:   true,
		Format: FormatJPEG,
	})
}

// Resize resizes an image to fit within the given dimensions while preserving aspect ratio.
func (p *ImageProcessor) Resize(data io.Reader, width, height int) (*ProcessResult, error) {
	return p.Process(data, ProcessOptions{
		Width:  width,
		Height: height,
		Crop:   false,
	})
}

// ConvertFormat converts an image to a different format.
func (p *ImageProcessor) ConvertFormat(data io.Reader, format ImageFormat) (*ProcessResult, error) {
	return p.Process(data, ProcessOptions{
		Format: format,
	})
}

// GetDimensions returns the dimensions of an image without processing it.
func (p *ImageProcessor) GetDimensions(data io.Reader) (width, height int, err error) {
	config, _, err := image.DecodeConfig(data)
	if err != nil {
		return 0, 0, fmt.Errorf("decode image config: %w", err)
	}
	return config.Width, config.Height, nil
}

// DecodeWebP decodes a WebP image, under the same limits as Process.
func DecodeWebP(data io.Reader) (image.Image, error) {
	src, err := io.ReadAll(data)
	if err != nil {
		return nil, err
	}
	if _, _, err := checkDecodable(src); err != nil {
		return nil, err
	}
	return withDecodeSlot(func() (image.Image, error) { return decodeAs("webp", src) })
}

// FormatToContentType converts an ImageFormat to its MIME content type.
func FormatToContentType(format ImageFormat) string {
	switch format {
	case FormatJPEG:
		return "image/jpeg"
	case FormatPNG:
		return "image/png"
	case FormatGIF:
		return "image/gif"
	case FormatWebP:
		return "image/webp"
	default:
		return "image/jpeg"
	}
}

// MimeTypeToFormat converts a MIME type to an ImageFormat.
func MimeTypeToFormat(mimeType string) ImageFormat {
	switch mimeType {
	case "image/jpeg":
		return FormatJPEG
	case "image/png":
		return FormatPNG
	case "image/gif":
		return FormatGIF
	case "image/webp":
		return FormatWebP
	default:
		return FormatJPEG
	}
}
