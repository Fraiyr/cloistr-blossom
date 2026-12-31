package service

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/metrics"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// orphanAge is how old an object without a record must be to count. A save
// writes the object before its record becomes visible.
const orphanAge = 24 * time.Hour

const orphanHashes = 100

var (
	fileObject = regexp.MustCompile(`^[a-f0-9]{64}$`)
	partObject = regexp.MustCompile(`^(?:hls|dash|subtitles)/([a-f0-9]{64})/.`)
	tusObject  = regexp.MustCompile(`^tus-`) // parts of uploads; they have their own sweep
)

func countObject(c *core.ObjectCount, hash string, size int64) {
	c.Count++
	c.Bytes += size
	if n := len(c.Hashes); n < orphanHashes && (n == 0 || c.Hashes[n-1] != hash) {
		c.Hashes = append(c.Hashes, hash)
	}
}

// Orphans compares object storage with the database and changes nothing.
func (s *gcService) Orphans(ctx context.Context) (*core.OrphanReport, error) {
	lister, ok := s.storage.(storage.Lister)
	if !ok {
		return nil, errors.New("this object store cannot be listed")
	}
	report := &core.OrphanReport{
		Removals:    core.ObjectCount{Hashes: []string{}},
		Unexplained: core.ObjectCount{Hashes: []string{}},
		Missing:     core.ObjectCount{Hashes: []string{}},
	}
	// The records first and once more after the listing: a file saved while the
	// bucket is listed is in the second read, one deleted meanwhile in neither
	// and too young, on the list, or gone by the next report.
	before, err := s.queries.ListBlobHashes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list files: %w", err)
	}
	type orphan struct {
		name, hash string
		size       int64
	}
	var candidates []orphan
	stored := map[string]bool{}
	cutoff := time.Now().Add(-orphanAge)
	err = lister.List(ctx, func(o storage.Object) error {
		report.Objects++
		hash := ""
		switch {
		case fileObject.MatchString(o.Name):
			hash = o.Name
			stored[hash] = true
		case partObject.MatchString(o.Name):
			hash = partObject.FindStringSubmatch(o.Name)[1]
		case tusObject.MatchString(o.Name):
			return nil
		default:
			report.Unknown++
			return nil
		}
		if o.Modified.After(cutoff) {
			candidates = append(candidates, orphan{o.Name, hash, -1})
		} else {
			candidates = append(candidates, orphan{o.Name, hash, o.Size})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list objects: %w", err)
	}
	after, err := s.queries.ListBlobHashes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list files: %w", err)
	}
	removals, err := s.queries.ListObjectRemovalHashes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list object removals: %w", err)
	}
	mirrored, err := s.queries.ListFederatedHashes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list federated files: %w", err)
	}
	onRecord, onList, federated := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, h := range mirrored {
		federated[h] = true
	}
	for _, h := range after {
		onRecord[h] = true
	}
	for _, h := range removals {
		onList[h] = true
	}
	for _, o := range candidates {
		switch {
		case onRecord[o.hash]:
		case onList[o.hash]:
			countObject(&report.Removals, o.hash, max(o.size, 0))
		case federated[o.hash]:
			report.Federated++
		case o.size < 0:
			report.Young++
		default:
			// A delete that was finished while we were listing is not one.
			if exists, err := s.storage.Exists(ctx, o.name); err != nil {
				return nil, fmt.Errorf("check object: %w", err)
			} else if exists {
				countObject(&report.Unexplained, o.hash, o.size)
			}
		}
	}
	for _, h := range before {
		// On record before and after, and still not seen in between.
		if onRecord[h] && !stored[h] {
			countObject(&report.Missing, h, 0)
		}
	}
	metrics.OrphanObjects.WithLabelValues("removal").Set(float64(report.Removals.Count))
	metrics.OrphanObjects.WithLabelValues("unexplained").Set(float64(report.Unexplained.Count))
	metrics.OrphanObjects.WithLabelValues("federated").Set(float64(report.Federated))
	metrics.OrphanObjects.WithLabelValues("unknown").Set(float64(report.Unknown))
	metrics.OrphanObjects.WithLabelValues("missing").Set(float64(report.Missing.Count))
	return report, nil
}

// runOrphanReport logs the comparison once a day, counts only.
func runOrphanReport(ctx context.Context, gc core.GCService) {
	log := zap.NewNop()
	if g, ok := gc.(*gcService); ok {
		log = g.log
	}
	timer := time.NewTimer(10 * time.Minute) // not while everything starts
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if r, err := gc.Orphans(ctx); err != nil {
			log.Warn("orphan report failed", zap.Error(err))
		} else {
			log.Info("orphan report",
				zap.Int64("objects", r.Objects),
				zap.Int64("waiting_for_removal", r.Removals.Count),
				zap.Int64("unexplained", r.Unexplained.Count),
				zap.Int64("unexplained_bytes", r.Unexplained.Bytes),
				zap.Int64("federated", r.Federated),
				zap.Int64("unknown", r.Unknown),
				zap.Int64("missing", r.Missing.Count))
		}
		timer.Reset(24 * time.Hour)
	}
}
