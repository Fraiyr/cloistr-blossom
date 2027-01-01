package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// RangeGetter is an optional interface for reading part of a stored file, so
// a download can be streamed, and a Range request answered, without holding
// the whole file in memory.
type RangeGetter interface {
	// GetRange returns length bytes starting at offset.
	GetRange(ctx context.Context, hash string, offset, length int64) (io.ReadCloser, error)
}

func (s *S3Storage) GetRange(ctx context.Context, hash string, offset, length int64) (io.ReadCloser, error) {
	if length <= 0 {
		return io.NopCloser(eofReader{}), nil
	}
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.objectKey(hash)),
		Range:  aws.String(fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)),
	})
	if err != nil {
		var noSuchKey *types.NoSuchKey
		if errors.As(err, &noSuchKey) {
			return nil, ErrBlobNotFound
		}
		return nil, fmt.Errorf("get S3 object range: %w", err)
	}
	return out.Body, nil
}

func (s *LocalStorage) GetRange(ctx context.Context, hash string, offset, length int64) (io.ReadCloser, error) {
	f, err := os.Open(s.blobPath(hash))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrBlobNotFound
	}
	if err != nil {
		return nil, err
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		f.Close()
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(f, length), f}, nil
}

type eofReader struct{}

func (eofReader) Read([]byte) (int, error) { return 0, io.EOF }

// rangeReadSeeker reads a stored file of known size from any position,
// opening a range from the store on the first read after each seek. Only one
// range is open at a time, so memory stays at the copy buffer's size.
type rangeReadSeeker struct {
	ctx  context.Context
	rg   RangeGetter
	hash string
	size int64
	pos  int64
	cur  io.ReadCloser
}

// NewRangeReadSeeker streams a stored file of the given size.
func NewRangeReadSeeker(ctx context.Context, rg RangeGetter, hash string, size int64) io.ReadSeekCloser {
	return &rangeReadSeeker{ctx: ctx, rg: rg, hash: hash, size: size}
}

func (r *rangeReadSeeker) Read(p []byte) (int, error) {
	if r.pos >= r.size {
		return 0, io.EOF
	}
	if r.cur == nil {
		body, err := r.rg.GetRange(r.ctx, r.hash, r.pos, r.size-r.pos)
		if err != nil {
			return 0, err
		}
		r.cur = body
	}
	n, err := r.cur.Read(p)
	r.pos += int64(n)
	if errors.Is(err, io.EOF) && r.pos < r.size {
		return n, io.ErrUnexpectedEOF // the store gave less than the record says
	}
	return n, err
}

func (r *rangeReadSeeker) Seek(offset int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = r.pos + offset
	case io.SeekEnd:
		next = r.size + offset
	default:
		return r.pos, errors.New("seek: bad whence")
	}
	if next < 0 {
		return r.pos, errors.New("seek: negative position")
	}
	if next != r.pos && r.cur != nil {
		r.cur.Close()
		r.cur = nil
	}
	r.pos = next
	return next, nil
}

func (r *rangeReadSeeker) Close() error {
	if r.cur != nil {
		err := r.cur.Close()
		r.cur = nil
		return err
	}
	return nil
}
