package gin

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
