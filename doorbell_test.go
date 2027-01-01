package main

import (
	"os"
	"testing"
	"time"
)

// TestDoorbellTickAfterLapseRingsAgain: after a ring, once the ring period lapses and
// new mail arrives, Tick detects the lapse and rings again.
func TestDoorbellTickAfterLapseRingsAgain(t *testing.T) {
	clk := newClock()
	s := newStore(t, clk)
	if _, err := s.SendMessage("claude", "neon", "", "first"); err != nil {
		t.Fatal(err)
	}
	r := &fakeRex{capture: "╭────╮\n│ ❯  │\n╰────╯"}
	b := NewDoorbell(map[string]Target{"neon": {}}, "", r, s, clk, func(string, ...any) {})

	// Initial ring via Check.
	if rang, why := b.Check("neon", false); !rang {
		t.Fatalf("first Check did not ring: %s", why)
	}
	if len(r.sent) != 1 {
		t.Fatalf("expected 1 send, got %d", len(r.sent))
	}

	// Simulate a lapse: time passes beyond the ring period and new mail arrives.
	clk.Advance(ringEvery + time.Minute)
	if _, err := s.SendMessage("claude", "neon", "", "second"); err != nil {
		t.Fatal(err)
	}

	// Tick must detect the lapse and ring again.
	b.Tick()
	if len(r.sent) != 2 {
		t.Fatalf("Tick after lapse did not ring again: sent=%q", r.sent)
	}
}

// Synthetic wrapped prompts with long footers and a busy marker.
func TestLooksIdleAgy(t *testing.T) {
	for file, want := range map[string]bool{"testdata/agy_idle.txt": true, "testdata/agy_idle_live.txt": true, "testdata/agy_busy.txt": false} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if got := looksIdle(string(b)); got != want {
			t.Errorf("%s: looksIdle = %v, want %v", file, got, want)
		}
	}
}
