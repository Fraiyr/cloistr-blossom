package membudget

import (
	"testing"
	"time"
)

func TestByteBudgetWaitsThenRefuses(t *testing.T) {
	b := newByteBudget(100)
	r1, ok := b.reserve(60, time.Second)
	if !ok {
		t.Fatal("first reservation refused")
	}
	if _, ok := b.reserve(60, 30*time.Millisecond); ok {
		t.Fatal("over the budget was allowed")
	}
	done := make(chan bool)
	go func() { _, ok := b.reserve(60, time.Second); done <- ok }()
	time.Sleep(20 * time.Millisecond)
	r1()
	r1() // twice is harmless
	if !<-done {
		t.Fatal("a waiting request did not get the freed room")
	}
	if r, ok := b.reserve(500, 30*time.Millisecond); ok {
		t.Fatal("a request larger than the budget must wait for all of it")
		r()
	}
}

func TestSmallFilesPassBeside(t *testing.T) {
	r, ok := ReserveFile(1 << 40) // takes the whole budget
	if !ok {
		t.Fatal("one file alone must get through")
	}
	defer r()
	if _, ok := ReserveFile(SmallFile - 1); !ok {
		t.Fatal("a small file waited behind a big one")
	}
}

// Uploads have a budget of their own: a full upload budget leaves large
// downloads untouched.
func TestUploadsDoNotTakeDownloadRoom(t *testing.T) {
	for i := 0; i < 200; i++ {
		u := StartUpload(4 << 20)
		defer u.Release()
		if !u.grow(4<<20, 0) {
			break
		}
	}
	d, ok := ReserveFile(100 << 20)
	if !ok {
		t.Fatal("a download waited behind an upload")
	}
	d()
}

// Ten 100 MB uploads at once need far more room than there is. Each must get
// through in its turn; they must not all stop halfway and fail together.
func TestManyLargeUploadsAtOnceAllFinish(t *testing.T) {
	b := newStepBudget(768 << 20)
	const size = 100 << 20
	stoppedAt := make(chan int64, 10)
	for i := 0; i < 10; i++ {
		go func() {
			u := b.start(size)
			at := int64(0)
			for got := int64(UploadStep); got <= size; got += UploadStep {
				if !u.grow(got, 5*time.Second) {
					at = got
					break
				}
				time.Sleep(50 * time.Microsecond) // let the others in between
			}
			u.Release()
			stoppedAt <- at
		}()
	}
	for i := 0; i < 10; i++ {
		if at := <-stoppedAt; at != 0 {
			t.Errorf("an upload found no room at %d MB", at>>20)
		}
	}
	if b.used != 0 {
		t.Errorf("%d bytes still held after all uploads ended", b.used)
	}
}

// A body of unknown length claims the maximum only until it was read whole.
func TestUnknownLengthStopsClaimingAtItsEnd(t *testing.T) {
	b := newStepBudget(8 * UploadStep) // room for 4 MB
	a, c := b.start(4<<20), b.start(4<<20)
	if !a.grow(1<<20, 0) {
		t.Fatal("first step refused")
	}
	if c.grow(4<<20, 0) {
		t.Fatal("more than there is was given")
	}
	done := make(chan bool)
	go func() { done <- c.grow(3<<20, 5*time.Second) }()
	select {
	case <-done:
		t.Fatal("room was given that the first may still need")
	case <-time.After(50 * time.Millisecond):
	}
	a.Done()
	if !<-done {
		t.Fatal("still waiting for an upload that was read whole")
	}
}
