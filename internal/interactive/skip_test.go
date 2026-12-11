package interactive

import (
	"testing"
	"time"
)

func TestSkipperCombinesRapidPresses(t *testing.T) {
	seeks := make(chan int, 4)
	s := &skipper{seek: func(delta int) { seeks <- delta }}
	s.add(30)
	s.add(30)
	s.add(-10)
	if got := s.pending(); got != 50 {
		t.Fatalf("pending = %d, want 50", got)
	}
	select {
	case got := <-seeks:
		if got != 50 {
			t.Fatalf("seek delta = %d, want 50", got)
		}
	case <-time.After(5 * skipSettle):
		t.Fatal("skip never fired")
	}
	select {
	case extra := <-seeks:
		t.Fatalf("presses produced a second seek: %d", extra)
	case <-time.After(2 * skipSettle):
	}
}

func TestSkipperCoalescesPressesDuringSeek(t *testing.T) {
	seeks := make(chan int, 4)
	release := make(chan struct{})
	first := true
	s := &skipper{seek: func(delta int) {
		seeks <- delta
		if first {
			first = false
			<-release // a restart still loading
		}
	}}
	s.add(30)
	if got := <-seeks; got != 30 {
		t.Fatalf("first seek delta = %d, want 30", got)
	}
	// Two settled groups of presses while the first seek runs.
	s.add(30)
	time.Sleep(2 * skipSettle)
	s.add(30)
	time.Sleep(2 * skipSettle)
	close(release)
	select {
	case got := <-seeks:
		if got != 60 {
			t.Fatalf("follow-up seek delta = %d, want 60", got)
		}
	case <-time.After(5 * skipSettle):
		t.Fatal("presses during the seek were dropped")
	}
	select {
	case extra := <-seeks:
		t.Fatalf("presses during the seek produced another seek: %d", extra)
	case <-time.After(2 * skipSettle):
	}
}
