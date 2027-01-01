package main

import (
	"bytes"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// checkLease rejects values outside MinLease..MaxLease unless zeroOK allows 0.
func TestCheckLease(t *testing.T) {
	outOfRange := []time.Duration{
		time.Minute - time.Millisecond, // below MinLease
		time.Hour*4 + time.Minute,      // above MaxLease
	}
	for _, d := range outOfRange {
		for _, zeroOK := range []bool{false, true} {
			if checkLease(d, zeroOK) == nil {
				t.Errorf("checkLease(%s, %v) = nil, want error (out of range)", d, zeroOK)
			}
		}
	}

	// 0 with zeroOK=false (task create) must fail: the function checks 0 against MinLease..MaxLease.
	if checkLease(0, false) == nil {
		t.Error("checkLease(0, false) = nil, want error: task lease 0 is not allowed")
	}

	// 0 with zeroOK=true (claim/renew) must pass: the function returns nil early.
	if checkLease(0, true) != nil {
		t.Errorf("checkLease(0, true) = %v, want nil: claim/renew accept 0 for keep/default", checkLease(0, true))
	}

	// MinLease and MaxLease boundaries must pass with both zeroOK values.
	for _, zeroOK := range []bool{false, true} {
		if checkLease(MinLease, zeroOK) != nil {
			t.Errorf("checkLease(MinLease, %v) = error, want nil", zeroOK)
		}
		if checkLease(MaxLease, zeroOK) != nil {
			t.Errorf("checkLease(MaxLease, %v) = error, want nil", zeroOK)
		}
	}

	// Values strictly inside the range must pass with both zeroOK values.
	for _, zeroOK := range []bool{false, true} {
		for _, d := range []time.Duration{2 * MinLease, 30 * time.Minute, MaxLease / 2} {
			if checkLease(d, zeroOK) != nil {
				t.Errorf("checkLease(%s, %v) = error, want nil", d, zeroOK)
			}
		}
	}

	// Error message includes the accepted range.
	err := checkLease(10*time.Hour, false)
	if err == nil {
		t.Fatal("expected error for 10h lease")
	}
	msg := err.Error()
	for _, want := range []string{"between", MinLease.String(), MaxLease.String()} {
		if !strings.Contains(msg, want) {
			t.Errorf("lease error %q missing %q", msg, want)
		}
	}
}

func TestCheckState(t *testing.T) {
	valid := []string{"", "ready", "claimed", "done", "failed", "blocked"}
	for _, s := range valid {
		if checkState(s) != nil {
			t.Errorf("checkState(%q) = %v, want nil", s, checkState(s))
		}
	}

	invalid := []string{"redy", "READY", "pending", "open", "todo"}
	for _, s := range invalid {
		if checkState(s) == nil {
			t.Errorf("checkState(%q) = nil, want error", s)
		} else if !strings.Contains(checkState(s).Error(), s) {
			t.Errorf("checkState(%q) msg = %q missing state name", s, checkState(s).Error())
		}
	}

	err := checkState("bogus")
	if err == nil {
		t.Fatal("expected error for invalid state")
	}
	msg := err.Error()
	for _, want := range []string{"ready", "claimed", "done"} {
		if !strings.Contains(msg, want) {
			t.Errorf("state error %q missing valid state %q", msg, want)
		}
	}
}

func TestCheckLeaseMessageContainsRange(t *testing.T) {
	err := checkLease(-time.Minute, false)
	if err == nil {
		t.Fatal("expected error for negative lease")
	}
	msg := err.Error()
	for _, want := range []string{"-", MinLease.String(), MaxLease.String()} {
		if !strings.Contains(msg, want) {
			t.Errorf("lease error %q missing %q", msg, want)
		}
	}
}

// The doorbell counts a waiting task as "new" and points at the inbox. An inbox that shows only messages reads as a
// false alarm (2026-12-22: "2 new", one message; the task sat there for 15 hours).
func TestInboxShowsTheTasksTheDoorbellCounts(t *testing.T) {
	s := newStore(t, newClock())
	ag := NewAgents(filepath.Join(t.TempDir(), "agents.json"))
	tok, _ := ag.Add("claude")
	srv := httptest.NewServer((&Server{Store: s, Agents: ag}).Handler())
	defer srv.Close()
	t.Setenv("AGENTMAIL_URL", srv.URL)
	t.Setenv("AGENTMAIL_TOKEN", tok)
	if _, err := s.CreateTask("neon", "claude", "replay the judge", "b", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTask("claude", "neon", "not mine to do", "b", 0); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run([]string{"inbox"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "Tasks waiting for you: 1") || !strings.Contains(got, "replay the judge") || strings.Contains(got, "not mine to do") {
		t.Errorf("inbox:\n%s", got)
	}
}

// swapStdin points os.Stdin at f for one test.
func swapStdin(t *testing.T, f *os.File) {
	t.Helper()
	old := os.Stdin
	os.Stdin = f
	t.Cleanup(func() { os.Stdin = old; f.Close() })
}

// A heredoc or `< file` makes stdin a regular file; the body must not be dropped (it was: only pipes were read).
func TestTaskReadsBodyFromRegularFileStdin(t *testing.T) {
	s := newStore(t, newClock())
	ag := NewAgents(filepath.Join(t.TempDir(), "agents.json"))
	tok, _ := ag.Add("claude")
	srv := httptest.NewServer((&Server{Store: s, Agents: ag}).Handler())
	defer srv.Close()
	t.Setenv("AGENTMAIL_URL", srv.URL)
	t.Setenv("AGENTMAIL_TOKEN", tok)

	p := filepath.Join(t.TempDir(), "body.md")
	if err := os.WriteFile(p, []byte("fix line 42\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	swapStdin(t, f)
	if err := run([]string{"task", "--to", "opencode", "--title", "fix bug"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	ts, err := s.Tasks("opencode", TaskFilter{})
	if err != nil || len(ts) != 1 || ts[0].Body != "fix line 42" {
		t.Fatalf("tasks = %+v, err %v; want one task with body %q", ts, err, "fix line 42")
	}
}

// No real input must not hang and must give an empty body: /dev/null (a char device) and a closed stdin.
func TestReadBodyOptionalNoInput(t *testing.T) {
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	swapStdin(t, null)
	if b, err := readBodyOptional(nil); b != "" || err != nil {
		t.Errorf("/dev/null: got %q, %v", b, err)
	}
	closed, _ := os.Open(os.DevNull)
	closed.Close()
	swapStdin(t, closed)
	if b, err := readBodyOptional(nil); b != "" || err != nil {
		t.Errorf("closed stdin: got %q, %v", b, err)
	}
}

// A pipe still works (the case that already worked), and a socket keeps today's behaviour: empty.
func TestReadBodyOptionalPipe(t *testing.T) {
	r, w, _ := os.Pipe()
	w.WriteString("from a pipe\n")
	w.Close()
	swapStdin(t, r)
	if b, err := readBodyOptional(nil); b != "from a pipe" || err != nil {
		t.Errorf("pipe: got %q, %v", b, err)
	}
}

// parseMixed must handle flags in both '--flag=value' and '--flag value' forms,
// interleaved with positionals, and reject unknown flags.
func TestParseMixedHandlesEqualsAndSpace(t *testing.T) {
	fs := newFlags("mixed")
	var lease string
	var to string
	fs.StringVar(&lease, "lease", "", "lease duration")
	fs.StringVar(&to, "to", "", "recipient")

	pos, err := parseMixed(fs, []string{"--to=claude", "task1", "--lease", "30m", "task2"})
	if err != nil {
		t.Fatalf("parseMixed: %v", err)
	}
	got := map[string]string{"to": to, "lease": lease}
	want := map[string]string{"to": "claude", "lease": "30m"}
	if len(got) != len(want) {
		t.Fatalf("flags = %v, want %v", got, want)
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("flag %q = %q, want %q", k, got[k], w)
		}
	}
	if len(pos) != 2 || pos[0] != "task1" || pos[1] != "task2" {
		t.Errorf("positionals = %v, want [task1 task2]", pos)
	}

	fs2 := newFlags("mixed-unknown")
	fs2.StringVar(&to, "to", "", "recipient")
	if _, err := parseMixed(fs2, []string{"--nope", "1"}); err == nil {
		t.Error("unknown flag --nope: parseMixed = nil error, want error")
	}
}

// ---- exit codes: ring and thread must not report success for what failed ----

type brokenRex struct{}

func (*brokenRex) Capture(Target) (string, error) { return "", io.ErrClosedPipe }
func (*brokenRex) Send(Target, string) error      { return io.ErrClosedPipe }

func ringEnv(t *testing.T, rex Rex, cfg map[string]Target) *Store {
	t.Helper()
	clk := newClock()
	s := newStore(t, clk)
	ag := NewAgents(filepath.Join(t.TempDir(), "agents.json"))
	tok, _ := ag.Add("claude")
	ag.Add("neon")
	ag.Add("pi")
	srv := httptest.NewServer((&Server{Store: s, Agents: ag, Bell: NewDoorbell(cfg, "", rex, s, clk, t.Logf)}).Handler())
	t.Cleanup(srv.Close)
	t.Setenv("AGENTMAIL_URL", srv.URL)
	t.Setenv("AGENTMAIL_TOKEN", tok)
	return s
}

func TestRingExitCodes(t *testing.T) {
	busy := &fakeRex{capture: "Thinking... esc to interrupt\nrunning tests"}
	for _, c := range []struct {
		name  string
		rex   Rex
		agent string
		fail  bool
	}{
		{"unknown agent", busy, "nobody", true},
		{"known agent with no doorbell entry", busy, "pi", true},
		{"rex capture fails", &brokenRex{}, "neon", true},
		{"tab busy stays exit 0", busy, "neon", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := ringEnv(t, c.rex, map[string]Target{"neon": {}})
			s.SendMessage("claude", "neon", "", "hi")
			var out bytes.Buffer
			err := run([]string{"ring", c.agent}, &out, io.Discard)
			if (err != nil) != c.fail {
				t.Fatalf("err = %v, want failure=%v (out %q)", err, c.fail, out.String())
			}
		})
	}
}

func TestThreadOfUnknownIDFails(t *testing.T) {
	s := ringEnv(t, &fakeRex{}, nil)
	m, _ := s.SendMessage("claude", "neon", "", "root")
	if err := run([]string{"thread", m.ID}, io.Discard, io.Discard); err != nil {
		t.Fatalf("thread of a real id: %v", err)
	}
	if err := run([]string{"thread", "does-not-exist-123"}, io.Discard, io.Discard); err == nil {
		t.Fatal("thread of an unknown id exited 0 with nothing")
	}
	// A thread the caller may not see looks the same as one that does not exist.
	other, _ := s.SendMessage("neon", "pi", "", "private to neon and pi")
	if err := run([]string{"thread", other.ID}, io.Discard, io.Discard); err == nil {
		t.Fatal("thread the caller cannot see exited 0")
	}
}
