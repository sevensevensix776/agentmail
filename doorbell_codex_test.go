package main

import (
	"slices"
	"testing"
	"time"
)

func TestCodexTabIdleOnlyWithAnEmptyBoxAndNoWork(t *testing.T) {
	foot := "\n\n  GPT-6.3-Astra high · ~/code\n  ← for agents · ? for shortcuts\n"
	for _, c := range []struct {
		name, screen string
		want         bool
	}{
		{"empty box", "  Local\n\n› Ask Codex to do anything" + foot, true},
		{"working", "• Working (12s • esc to interrupt)\n\n› Ask Codex to do anything" + foot, false},
		{"Operator is typing", "  Local\n\n› please look at" + foot, false},
	} {
		if got := looksIdle(c.screen); got != c.want {
			t.Errorf("%s: idle=%v, want %v", c.name, got, c.want)
		}
	}
}

type draftRex struct {
	fakeRex
	draft string
}

func (f *draftRex) Capture(Target) (string, error) {
	if len(f.sent) == 2 {
		return "• Working (esc to interrupt)\n────\n› Ask Codex to do anything\n────\nGPT\nshortcuts", nil
	}
	if len(f.sent) == 0 {
		return f.capture, nil
	}
	return "────\n› " + f.draft + "\n────\nGPT\nshortcuts", nil
}

func TestDoorbellSubmitsOnlyUnchangedCodexDraft(t *testing.T) {
	const line = "agentmail: you have 1 new (agentmail inbox)"
	for _, c := range []struct {
		agent, draft string
		want         []string
		rang         bool
	}{
		{"codex", line, []string{line, "\r"}, true},
		{"codex", line + " my text", []string{line}, false},
		{"codex", line + "\nmy text", []string{line}, false},
		{"neon", "", []string{line + "\r"}, true},
	} {
		clk := newClock()
		s := newStore(t, clk)
		if _, err := s.SendMessage("claude", c.agent, "", "hello"); err != nil {
			t.Fatal(err)
		}
		r := &draftRex{draft: c.draft}
		r.capture = "────\n› Ask Codex to do anything\n────\nGPT\nshortcuts"
		if c.agent == "neon" {
			r.capture = "╭────╮\n│ ❯  │\n╰────╯"
		}
		b := NewDoorbell(map[string]Target{c.agent: {}}, "", r, s, clk, func(string, ...any) {})
		if rang, why := b.Check(c.agent, false); rang != c.rang || !slices.Equal(r.sent, c.want) {
			t.Errorf("%s %q: %q (%s)", c.agent, c.draft, r.sent, why)
		}
	}
}

// Rex on a workstation shows a borderless prompt, a blank and two footer lines.
const codexFoot = "\n\n  GPT-6 medium · ~/code\n  ← for agents · ? for shortcuts\n"
const idleCodex = "Ready\n\n› Ask Codex to do anything" + codexFoot

type repaintRex struct {
	fakeRex
	frames []string
}

func (r *repaintRex) Capture(Target) (string, error) {
	frame := r.frames[0]
	if len(r.frames) > 1 {
		r.frames = r.frames[1:]
	}
	return frame, nil
}

func TestCodexRepaint(t *testing.T) {
	const line = "agentmail: you have 1 new (agentmail inbox)"
	const draft = "Ready\n\n› " + line
	const working = "• Working (1s • esc to interrupt)\n\n› Ask Codex to do anything" + codexFoot
	for _, tc := range []struct {
		name             string
		frames           []string
		enter, confirmed bool
	}{
		{"delayed borderless draft", []string{idleCodex, draft + codexFoot, draft + codexFoot, working}, true, true},
		{"shortcut hint disappears", []string{draft + "\n\n  GPT-6 medium · ~/code\n", draft + "\n\n  GPT-6 medium · ~/code\n", working}, true, true},
		{"footer repaint", []string{draft + "\n", draft + codexFoot, draft + codexFoot, working}, true, true},
		{"edited before submit", []string{draft + codexFoot, draft + " plus a note" + codexFoot}, false, false},
		{"second line", []string{draft + "\nmy own text" + codexFoot}, false, false},
		{"busy", []string{"• Working (esc to interrupt)\n" + draft + codexFoot}, false, false},
		{"no evidence the turn started", []string{draft + codexFoot}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &repaintRex{frames: append([]string{idleCodex}, tc.frames...)}
			clk := newClock()
			s := newStore(t, clk)
			if _, err := s.SendMessage("claude", "codex", "", "hello"); err != nil {
				t.Fatal(err)
			}
			b := NewDoorbell(map[string]Target{"codex": {}}, "", r, s, clk, t.Logf)
			rang, why := b.Check("codex", false)
			want := []string{line}
			if tc.enter {
				want = append(want, "\r")
			}
			if rang != tc.confirmed || !slices.Equal(r.sent, want) {
				t.Fatalf("rang=%t, reason=%s, sent=%q", rang, why, r.sent)
			}
			if tc.enter {
				clk.Advance(3 * time.Minute)
				r.frames = []string{idleCodex}
				if again, _ := b.Check("codex", false); again || !slices.Equal(r.sent, want) {
					t.Fatal("same mail submitted twice")
				}
			}
		})
	}
}

// ---- the doorbell was interrupted between our line and Enter (server restart, failed capture) ----

func TestCodexRingFinishesAfterCrashBeforeEnter(t *testing.T) {
	const line = "agentmail: you have 1 new (agentmail inbox)"
	clk := newClock()
	s := newStore(t, clk)
	if _, err := s.SendMessage("claude", "codex", "", "hello"); err != nil {
		t.Fatal(err)
	}
	r := &draftRex{draft: line}
	r.sent = []string{line} // what the dead process left: the text was typed, Enter was not
	b := NewDoorbell(map[string]Target{"codex": {}}, "", r, s, clk, func(string, ...any) {})
	rang, why := false, ""
	for i := 0; i < 80 && !rang; i++ { // 40 minutes of 30-second ticks
		rang, why = b.Check("codex", false)
		clk.Advance(30 * time.Second)
	}
	if want := []string{line, "\r"}; !rang || !slices.Equal(r.sent, want) {
		t.Fatalf("message still waits, doorbell never rang: rang=%v why=%q sent=%q, want %q", rang, why, r.sent, want)
	}
}

// Enter only on our own line, alone in the box. A person's draft, ours plus anything, or a busy Codex gets none.
func TestCodexLeftoverLineGetsEnterOnlyWhenItIsExactlyOurs(t *testing.T) {
	const line = "agentmail: you have 3 new (agentmail inbox)"
	for _, c := range []struct {
		name, screen string
		enter        bool
	}{
		{"exactly ours, bordered", "────\n› " + line + "\n────\nGPT\nshortcuts", true},
		{"exactly ours, borderless", "Ready\n\n› " + line + codexFoot, true},
		{"ours plus a word", "────\n› " + line + " please\n────\nGPT\nshortcuts", false},
		{"ours plus a character", "────\n› " + line + "x\n────\nGPT\nshortcuts", false},
		{"ours plus a trailing space", "────\n› " + line + " \n────\nGPT\nshortcuts", false},
		{"a word before ours", "────\n› hi " + line + "\n────\nGPT\nshortcuts", false},
		{"ours plus a second line", "────\n› " + line + "\nmy own text\n────\nGPT\nshortcuts", false},
		{"operator's own words", "────\n› please look at the diff\n────\nGPT\nshortcuts", false},
		{"codex is working", "• Working (esc to interrupt)\n────\n› " + line + "\n────\nGPT\nshortcuts", false},
		{"our line only in the scrollback", "› " + line + "\n• Working (esc to interrupt)\n\nGPT\nshortcuts", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			clk := newClock()
			s := newStore(t, clk)
			s.SendMessage("claude", "codex", "", "hello")
			r := &repaintRex{frames: []string{c.screen, c.screen, c.screen, "• Working (1s • esc to interrupt)\n\n› Ask Codex to do anything" + codexFoot}}
			b := NewDoorbell(map[string]Target{"codex": {}}, "", r, s, clk, t.Logf)
			b.Check("codex", false)
			if got := slices.Contains(r.sent, "\r"); got != c.enter {
				t.Fatalf("Enter sent=%v, want %v (sent %q)", got, c.enter, r.sent)
			}
			if slices.Contains(r.sent, line) {
				t.Fatal("must never retype the line")
			}
		})
	}
}

// If the draft changes while we wait for it to be stable, nothing is sent.
func TestCodexLeftoverLineChangedWhileWaitingGetsNoEnter(t *testing.T) {
	const line = "agentmail: you have 1 new (agentmail inbox)"
	box := func(d string) string { return "────\n› " + d + "\n────\nGPT\nshortcuts" }
	clk := newClock()
	s := newStore(t, clk)
	s.SendMessage("claude", "codex", "", "hello")
	r := &repaintRex{frames: []string{box(line), box(line), box(line + " and then Operator typed")}}
	b := NewDoorbell(map[string]Target{"codex": {}}, "", r, s, clk, t.Logf)
	b.Check("codex", false)
	if len(r.sent) != 0 {
		t.Fatalf("sent %q", r.sent)
	}
}
