package gin

import (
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
	wholeFileWait   = 10 * time.Second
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
