package membudget

import (
	"errors"
	"sync"
	"time"
)

// A whole file is read into memory before it is sent (until downloads are
// streamed), and held until the reader has it: about twice its size per
// download. This budget bounds that over all requests in a pod, including
// calls from inside the cluster that never pass the edge. A request waits
// for room, then is told to try again.
const (
	wholeFileBudget = 1 << 30 // bytes of memory, counted at twice the file size
	// Wait is how long a request waits for room before it is told to try
	// again.
	Wait = 10 * time.Second
	// SmallFile: a file under this size passes beside the budget, so a page
	// of small pictures never waits behind a few large downloads.
	SmallFile = 1 << 20
)

type byteBudget struct {
	mu    sync.Mutex
	used  int64
	limit int64
	freed chan struct{} // closed and replaced on every release
}

func newByteBudget(limit int64) *byteBudget {
	return &byteBudget{limit: limit, freed: make(chan struct{})}
}

var wholeFiles = newByteBudget(wholeFileBudget)

// smallFiles is the budget of files under SmallFile: their own, so that a
// page of small pictures never waits behind a few large downloads, yet is
// bounded too.
var smallFiles = newByteBudget(512 << 20)

// uploads is the budget of request bodies read whole. Their own, so that a
// signed caller who sends slowly cannot starve downloads.
var uploads = newByteBudget(768 << 20)

// ReserveUpload makes room for a request body of the given size, counted at
// twice its size, in the uploads' own budget.
func ReserveUpload(size int64) (release func(), ok bool) {
	return uploads.reserve(2*size, Wait)
}

// ReserveFile makes room for reading a whole file of the given size, counted
// at twice its size; small files pass beside the budget. ok is false when no
// room came free within Wait: the caller answers 503 with Retry-After.
// Small files have a budget of their own.
func ReserveFile(size int64) (release func(), ok bool) {
	if size < SmallFile {
		return smallFiles.reserve(2*size, Wait)
	}
	return wholeFiles.reserve(2*size, Wait)
}

// ErrBusy is what a service answers when ReserveFile found no room.
var ErrBusy = errors.New("many large files are being read right now; try again in a few seconds")

// reserve takes n bytes, waiting up to wait for room. A request larger than
// the whole budget takes all of it. It reports false when no room came free.
func (b *byteBudget) reserve(n int64, wait time.Duration) (release func(), ok bool) {
	if n > b.limit {
		n = b.limit
	}
	if n <= 0 {
		return func() {}, true
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		b.mu.Lock()
		if b.used+n <= b.limit {
			b.used += n
			b.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					b.mu.Lock()
					b.used -= n
					close(b.freed)
					b.freed = make(chan struct{})
					b.mu.Unlock()
				})
			}, true
		}
		freed := b.freed
		b.mu.Unlock()
		select {
		case <-freed:
		case <-deadline.C:
			return nil, false
		}
	}
}
