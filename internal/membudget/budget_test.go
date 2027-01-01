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
	var held []func()
	for {
		r, ok := uploadsLarge.reserve(2*UploadStep, 0)
		if !ok {
			break
		}
		held = append(held, r)
	}
	defer func() {
		for _, r := range held {
			r()
		}
	}()
	d, ok := ReserveFile(100 << 20)
	if !ok {
		t.Fatal("a download waited behind an upload")
	}
	d()
}
