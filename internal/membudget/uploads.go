package membudget

import (
	"sort"
	"sync"
	"time"
)

// Request bodies read whole have budgets of their own, one for small and one
// for large uploads, so that neither downloads nor small pictures wait
// behind them. Room is taken in steps as bytes arrive (UploadStep), never
// from the announced length.
var (
	uploadsSmall = newStepBudget(256 << 20)
	uploadsLarge = newStepBudget(768 << 20)
)

// UploadStep is how much room an upload takes at a time, as bytes arrive.
const UploadStep = 1 << 20

// stepBudget hands out room in steps without letting uploads block each
// other: several large ones, each holding half of what it needs, would all
// wait for the other half and all fail. A step is given only if every upload
// that holds room could still finish, one after the other, with what is left
// (the banker's algorithm); the others wait their turn.
type stepBudget struct {
	mu      sync.Mutex
	used    int64
	limit   int64
	holders map[*Upload]struct{} // uploads holding room
	freed   chan struct{}        // closed and replaced on every release
}

func newStepBudget(limit int64) *stepBudget {
	return &stepBudget{limit: limit, holders: map[*Upload]struct{}{}, freed: make(chan struct{})}
}

// Upload is one request body's room in the uploads' budget. It is used by one
// request at a time.
type Upload struct {
	b    *stepBudget
	most int64 // the most it can need, counted at twice the bytes
	held int64
}

// StartUpload begins a body of at most size bytes. It takes no room yet.
func StartUpload(size int64) *Upload {
	if size < SmallFile {
		return uploadsSmall.start(size)
	}
	return uploadsLarge.start(size)
}

func (b *stepBudget) start(size int64) *Upload {
	return &Upload{b: b, most: b.room(size)}
}

// room is what size bytes count for: twice the size in whole steps, and no
// more than the whole budget.
func (b *stepBudget) room(size int64) int64 {
	if size >= b.limit/2 {
		return b.limit
	}
	return 2 * ((max(size, 0) + UploadStep - 1) / UploadStep) * UploadStep
}

// Grow makes sure the upload holds room for got bytes, waiting up to Wait.
// ok is false when none came free: the caller answers 503 with Retry-After.
func (u *Upload) Grow(got int64) (ok bool) { return u.grow(got, Wait) }

func (u *Upload) grow(got int64, wait time.Duration) bool {
	need := u.b.room(got)
	if need <= u.held {
		return true
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		u.b.mu.Lock()
		if u.b.give(u, need) {
			u.b.mu.Unlock()
			return true
		}
		freed := u.b.freed
		u.b.mu.Unlock()
		select {
		case <-freed:
		case <-deadline.C:
			return false
		}
	}
}

// give raises u's room to need if that leaves a way for everyone to finish.
func (b *stepBudget) give(u *Upload, need int64) bool {
	more := need - u.held
	if b.used+more > b.limit {
		return false
	}
	u.most = max(u.most, need)
	type claim struct{ held, missing int64 }
	claims := []claim{{need, u.most - need}}
	for h := range b.holders {
		if h != u {
			claims = append(claims, claim{h.held, h.most - h.held})
		}
	}
	sort.Slice(claims, func(i, j int) bool { return claims[i].missing < claims[j].missing })
	left := b.limit - b.used - more
	for _, c := range claims {
		if c.missing > left {
			return false
		}
		left += c.held
	}
	b.used += more
	u.held = need
	b.holders[u] = struct{}{}
	return true
}

// Done says that the body was read whole: it needs no more room than it holds.
// A body of unknown length would otherwise keep others waiting for room it
// might still have needed.
func (u *Upload) Done() {
	u.b.mu.Lock()
	defer u.b.mu.Unlock()
	if u.most == u.held {
		return
	}
	u.most = u.held
	u.b.wake()
}

// wake lets those who wait look again. The caller holds mu.
func (b *stepBudget) wake() {
	close(b.freed)
	b.freed = make(chan struct{})
}

// Release gives all room back. Calling it again does nothing.
func (u *Upload) Release() {
	u.b.mu.Lock()
	defer u.b.mu.Unlock()
	if u.held == 0 {
		return
	}
	u.b.used -= u.held
	u.held = 0
	delete(u.b.holders, u)
	u.b.wake()
}
