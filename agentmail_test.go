package main

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (f *fakeClock) Now() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.t }
func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	f.t = f.t.Add(d)
	f.mu.Unlock()
}

func newClock() *fakeClock { return &fakeClock{t: time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)} }

func newStore(t *testing.T, clk Clock) *Store {
	t.Helper()
	s, err := OpenStore(filepath.Join(t.TempDir(), "am.db"), clk)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// 1. Two concurrent claims of one task: exactly one wins, the other gets task_claimed.
func TestConcurrentClaimOneWinner(t *testing.T) {
	s := newStore(t, newClock())
	task, err := s.CreateTask("claude", "any", "do it", "body", 0)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, who := range []string{"opencode", "pi"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = s.Claim(who, ClaimReq{TaskID: task.ID, Key: who})
		}()
	}
	wg.Wait()
	wins, lost := 0, 0
	for _, e := range errs {
		switch {
		case e == nil:
			wins++
		case errors.Is(e, ErrTaskClaimed):
			lost++
		default:
			t.Fatalf("unexpected error %v", e)
		}
	}
	if wins != 1 || lost != 1 {
		t.Fatalf("wins=%d lost=%d, want 1 and 1", wins, lost)
	}
}

// 2. Fencing: a lapsed lease lets another agent claim; the first agent's done is claim_lost.
func TestFencingAfterLeaseLapse(t *testing.T) {
	clk := newClock()
	s := newStore(t, clk)
	task, _ := s.CreateTask("claude", "any", "t", "b", 0)
	first, err := s.Claim("opencode", ClaimReq{TaskID: task.ID, Lease: 2 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(3 * time.Minute)
	second, err := s.Claim("pi", ClaimReq{TaskID: task.ID})
	if err != nil {
		t.Fatalf("second claim after lapse: %v", err)
	}
	if _, err := s.Finish("opencode", task.ID, "done", first.Token, "late", 0); !errors.Is(err, ErrClaimLost) {
		t.Fatalf("stale done err = %v, want claim_lost", err)
	}
	tasks, _ := s.Tasks("pi", TaskFilter{})
	if len(tasks) != 1 || tasks[0].Holder != "pi" || tasks[0].State != "claimed" || tasks[0].Epoch != 2 {
		t.Fatalf("task after stale done: %+v", tasks)
	}
	if _, err := s.Finish("pi", task.ID, "done", second.Token, "ok", 0); err != nil {
		t.Fatalf("holder done: %v", err)
	}
}

// 3. Idempotent claim: a retry with the same key returns the same token.
func TestIdempotentClaimRetry(t *testing.T) {
	s := newStore(t, newClock())
	task, _ := s.CreateTask("claude", "opencode", "t", "b", 0)
	a, err := s.Claim("opencode", ClaimReq{TaskID: task.ID, Key: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Claim("opencode", ClaimReq{TaskID: task.ID, Key: "k1"})
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if a.Token == "" || a.Token != b.Token {
		t.Fatalf("tokens differ: %q vs %q", a.Token, b.Token)
	}
	if _, err := s.Claim("opencode", ClaimReq{TaskID: task.ID, Key: "other"}); !errors.Is(err, ErrTaskClaimed) {
		t.Fatalf("different key must lose, got %v", err)
	}
}

// 4. wait --re catches a reply posted BEFORE wait started (real server and client).
func TestWaitCatchesEarlierReply(t *testing.T) {
	s := newStore(t, newClock())
	ag := NewAgents(filepath.Join(t.TempDir(), "agents.json"))
	tokC, _ := ag.Add("claude")
	tokO, _ := ag.Add("opencode")
	srv := httptest.NewServer((&Server{Store: s, Agents: ag}).Handler())
	defer srv.Close()
	claude, opencode := NewClient(srv.URL, tokC), NewClient(srv.URL, tokO)

	q, err := claude.Send("opencode", "", "ready?")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := opencode.Send("claude", q.ID, "yes"); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	got, err := claude.Wait(q.ID, "", 5*time.Second)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if got.Body != "yes" || time.Since(start) > 2*time.Second {
		t.Fatalf("got %+v after %v", got, time.Since(start))
	}
	if _, err := claude.Wait("nonexistent", "", 300*time.Millisecond); !errors.Is(err, ErrWaitTimeout) {
		t.Fatalf("timeout err = %v", err)
	}
}

// 5. claim --next --from claude skips a task from opencode.
func TestClaimNextSkipsOtherSenders(t *testing.T) {
	s := newStore(t, newClock())
	s.CreateTask("opencode", "pi", "from opencode", "repo: /tmp/r\n\nb", 0)
	want, _ := s.CreateTask("claude", "pi", "from claude", "repo: /tmp/r\n\nb", 0)
	res, err := s.Claim("pi", ClaimReq{Next: true, From: []string{"claude", "operator"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Task == nil || res.Task.ID != want.ID || res.Skipped != 1 {
		t.Fatalf("got %+v", res)
	}
	res, err = s.Claim("pi", ClaimReq{Next: true, From: []string{"claude"}})
	if err != nil || res.Task != nil || res.Skipped != 1 {
		t.Fatalf("second claim should find nothing: %+v %v", res, err)
	}
}

type fakeRex struct {
	mu      sync.Mutex
	capture string
	sent    []string
}

func (f *fakeRex) Capture(Target) (string, error) { return f.capture, nil }
func (f *fakeRex) Send(_ Target, line string) error {
	f.mu.Lock()
	f.sent = append(f.sent, line)
	f.mu.Unlock()
	return nil
}

// 6. Doorbell: idle tab gets exactly one ring with no message text; busy tab gets none.
func TestDoorbellIdleRingsOnceBusyNever(t *testing.T) {
	clk := newClock()
	s := newStore(t, clk)
	cfg := map[string]Target{"neon": {Session: "drive", Window: "neon"}}
	secretText := "private plan for tomorrow"
	if _, err := s.SendMessage("claude", "neon", "", secretText); err != nil {
		t.Fatal(err)
	}
	logf := func(string, ...any) {}

	busy := &fakeRex{capture: "working\n  Thinking...\nesc to interrupt\n❯"}
	b := NewDoorbell(cfg, "", busy, s, clk, logf)
	if rang, _ := b.Check("neon", false); rang || len(busy.sent) != 0 {
		t.Fatalf("busy tab rang: %v", busy.sent)
	}

	idle := &fakeRex{capture: "done.\n\n╭────╮\n│ ❯  │\n╰────╯"}
	d := NewDoorbell(cfg, "", idle, s, clk, logf)
	if rang, why := d.Check("neon", false); !rang {
		t.Fatalf("idle tab did not ring: %s", why)
	}
	d.Check("neon", false)
	clk.Advance(3 * time.Minute)
	d.Check("neon", false) // nothing new since the ring: stays quiet
	if len(idle.sent) != 1 {
		t.Fatalf("rings = %d, want 1: %q", len(idle.sent), idle.sent)
	}
	line := idle.sent[0]
	if !strings.Contains(line, "agentmail: you have 1 new") || strings.Contains(line, secretText) {
		t.Fatalf("bad ring line %q", line)
	}
}

// 7. A body with an AWS-key-shaped string is refused (messages and tasks).
func TestSecretBodyRefused(t *testing.T) {
	s := newStore(t, newClock())
	body := "use AKIA" + "ABCDEFGHIJKLMNOP" + " for the bucket"
	if _, err := s.SendMessage("claude", "pi", "", body); !errors.Is(err, ErrSecret) {
		t.Fatalf("message err = %v", err)
	}
	if _, err := s.CreateTask("claude", "pi", "t", body, 0); !errors.Is(err, ErrSecret) {
		t.Fatalf("task err = %v", err)
	}
	if _, err := s.SendMessage("claude", "pi", "", "plain text"); err != nil {
		t.Fatalf("plain text refused: %v", err)
	}
}

// 8. SweepLapsed pings the sender via "courier", no double notice, stale token fenced.
func TestSweepLapsedNotifiesSender(t *testing.T) {
	clk := newClock()
	s := newStore(t, clk)
	task, err := s.CreateTask("claude", "neon", "do it", "body", 0)
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.Claim("neon", ClaimReq{TaskID: task.ID, Lease: 2 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	oldToken := first.Token

	if l, err := s.SweepLapsed(); err != nil || len(l) != 0 {
		t.Fatalf("sweep before lapse: %+v err=%v, want 0", l, err)
	}
	clk.Advance(3 * time.Minute)
	l, err := s.SweepLapsed()
	if err != nil {
		t.Fatal(err)
	}
	if len(l) != 1 || l[0].ID != task.ID || l[0].Holder != "neon" {
		t.Fatalf("sweep after lapse = %+v, want 1 held by neon", l)
	}
	if l, err := s.SweepLapsed(); err != nil || len(l) != 0 {
		t.Fatalf("second sweep: %+v err=%v, want 0 (no double notice)", l, err)
	}

	msgs, err := s.Inbox("claude", false)
	if err != nil {
		t.Fatal(err)
	}
	var courier int
	for _, m := range msgs {
		if m.From != "courier" {
			continue
		}
		courier++
		if m.Re != task.ID || !strings.Contains(m.Body, "lease lapsed") || !strings.Contains(m.Body, "neon") {
			t.Fatalf("bad courier message: %+v", m)
		}
	}
	if courier != 1 {
		t.Fatalf("courier messages = %d, want 1", courier)
	}

	if _, err := s.Finish("neon", task.ID, "done", oldToken, "late", 0); !errors.Is(err, ErrClaimLost) {
		t.Fatalf("stale finish err = %v, want claim_lost", err)
	}
	if _, err := s.Claim("pi", ClaimReq{TaskID: task.ID}); err != nil {
		t.Fatalf("re-claim after sweep: %v", err)
	}
}

// 9. A task whose lease is renewed just before it would lapse is not swept:
// SweepLapsed returns nothing and the sender gets no "courier" notice.
func TestSweepSkipsRenewedTask(t *testing.T) {
	clk := newClock()
	s := newStore(t, clk)
	task, err := s.CreateTask("claude", "neon", "do it", "body", 0)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := s.Claim("neon", ClaimReq{TaskID: task.ID, Lease: 2 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(1 * time.Minute) // still inside the lease
	if _, err := s.Finish("neon", task.ID, "renew", claim.Token, "", 10*time.Minute); err != nil {
		t.Fatalf("renew: %v", err)
	}
	clk.Advance(3 * time.Minute) // 4 min in, but lease now runs 10 min from the renewal
	if l, err := s.SweepLapsed(); err != nil || len(l) != 0 {
		t.Fatalf("sweep = %+v err=%v, want 0", l, err)
	}
	msgs, err := s.Inbox("claude", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.From == "courier" {
			t.Fatalf("unexpected courier message: %+v", m)
		}
	}
}

// 10. CLI: `claim --next` with no positional task id is not a usage error.
func TestRunClaimNextNoPositional(t *testing.T) {
	s := newStore(t, newClock())
	ag := NewAgents(filepath.Join(t.TempDir(), "agents.json"))
	tok, _ := ag.Add("pi")
	srv := httptest.NewServer((&Server{Store: s, Agents: ag}).Handler())
	defer srv.Close()

	if _, err := s.CreateTask("claude", "pi", "do it", "repo: /tmp/r\n\nbody", 0); err != nil {
		t.Fatal(err)
	}

	t.Setenv("AGENTMAIL_URL", srv.URL)
	t.Setenv("AGENTMAIL_TOKEN", tok)
	t.Setenv("AGENTMAIL_STATE_DIR", t.TempDir())

	var out, errw bytes.Buffer
	if err := run([]string{"claim", "--next"}, &out, &errw); err != nil {
		t.Fatalf("claim --next: %v (errw=%q)", err, errw.String())
	}
	if !strings.Contains(out.String(), "claimed ") {
		t.Fatalf("expected a claimed task in output, got %q", out.String())
	}
}

// A non-finish action (renew) must never notify the task's sender, even when
// the sender differs from the acting agent. Guards the `t.From != agent`
// branch of Finish: with `&&` a renew sends no message; the buggy `||` would
// send one.
func TestRenewDoesNotNotifySender(t *testing.T) {
	clk := newClock()
	s := newStore(t, clk)
	task, err := s.CreateTask("bob", "claude", "do it", "body", 0)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := s.Claim("claude", ClaimReq{TaskID: task.ID, Lease: 2 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Finish("claude", task.ID, "renew", claim.Token, "", 10*time.Minute); err != nil {
		t.Fatalf("renew: %v", err)
	}

	msgs, err := s.Inbox("bob", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.To == "bob" {
			t.Fatalf("renew notified sender: %+v", m)
		}
	}
}

// The old local regex let an OpenAI sk- key and a Slack token through; gokit's HasKey catches both.
func TestSecretBodyRefusedWideShapes(t *testing.T) {
	s := newStore(t, newClock())
	for _, body := range []string{
		"key sk-" + "Ab3dEf6hIj9kLm2nOp5qRs8t",
		"slack xo" + "xb-1234-Ab3dEf6hIj9kLm",
	} {
		if _, err := s.SendMessage("claude", "pi", "", body); !errors.Is(err, ErrSecret) {
			t.Errorf("%q: err = %v", body, err)
		}
	}
	if _, err := s.SendMessage("claude", "pi", "", "set API_KEY: missing in env"); err != nil {
		t.Fatalf("prose about a key refused: %v", err)
	}
}

// A task that goes back to ready (lease lapse or release) keeps its id, so the doorbell must ring again for it, once,
// and stay quiet on every later tick. Every Check below is 3 minutes after the last, so the 2-minute limit never
// hides a missing ring: only the "nothing new" rule can.
func TestDoorbellReRingsAfterLapseAndRelease(t *testing.T) {
	clk := newClock()
	s := newStore(t, clk)
	idle := &fakeRex{capture: "done.\n\n╭────╮\n│ ❯  │\n╰────╯"}
	d := NewDoorbell(map[string]Target{"neon": {Session: "drive", Window: "neon"}}, "", idle, s, clk, func(string, ...any) {})
	rings := func() int { idle.mu.Lock(); defer idle.mu.Unlock(); return len(idle.sent) }
	// ticks runs n Checks 3 minutes apart and returns how many rang.
	ticks := func(n int) int {
		before := rings()
		for i := 0; i < n; i++ {
			clk.Advance(3 * time.Minute)
			d.Check("neon", false)
		}
		return rings() - before
	}
	expect := func(what string, got, want int) {
		t.Helper()
		if got != want {
			t.Fatalf("%s: %d rings, want %d (sent %q)", what, got, want, idle.sent)
		}
	}

	task, err := s.CreateTask("claude", "neon", "do it", "body", 0)
	if err != nil {
		t.Fatal(err)
	}
	expect("new task", ticks(4), 1)

	// Claimed: nothing waits. Lease lapses, the doorbell sees it lazily and rings once.
	c, err := s.Claim("neon", ClaimReq{TaskID: task.ID, Lease: 2 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	expect("lapse seen before the sweep", ticks(1), 1)
	// The sweep then stores the lapse: the same event must not ring a second time.
	if _, err := s.SweepLapsed(); err != nil {
		t.Fatal(err)
	}
	expect("sweep of a lapse already rung", ticks(4), 0)

	// Claimed again, then released: rings once, then quiet.
	c, err = s.Claim("neon", ClaimReq{TaskID: task.ID})
	if err != nil {
		t.Fatal(err)
	}
	expect("claimed", ticks(1), 0)
	clk.Advance(time.Minute)
	if _, err := s.Finish("neon", task.ID, "release", c.Token, "", 0); err != nil {
		t.Fatal(err)
	}
	expect("release", ticks(4), 1)

	// An unread message OLDER than the task's return: the return still rings (once); reading it changes nothing.
	c, _ = s.Claim("neon", ClaimReq{TaskID: task.ID})
	ticks(1)
	s.SendMessage("claude", "neon", "", "old note")
	clk.Advance(time.Minute)
	s.Finish("neon", task.ID, "release", c.Token, "", 0)
	expect("release after an older unread message", ticks(3), 1)
	if _, err := s.Inbox("neon", false); err != nil {
		t.Fatal(err)
	}
	expect("reading the older message", ticks(3), 0)

	// An unread message NEWER than the task: rings once for the message; reading it must not ring again.
	s.SendMessage("claude", "neon", "", "new note")
	expect("newer message", ticks(3), 1)
	if _, err := s.Inbox("neon", false); err != nil {
		t.Fatal(err)
	}
	expect("reading the newer message", ticks(3), 0)

	// A later lapse is newer than that message and rings again, once.
	c, _ = s.Claim("neon", ClaimReq{TaskID: task.ID, Lease: 2 * time.Minute})
	expect("claimed again", ticks(1), 1) // lapsed 1 min before this tick
	s.SweepLapsed()
	expect("sweep", ticks(3), 0)
	_ = c
}

// The release endpoint rings the recipient at once, like a new task does.
func TestReleaseEndpointRingsRecipient(t *testing.T) {
	clk := newClock()
	s := newStore(t, clk)
	ag := NewAgents(filepath.Join(t.TempDir(), "agents.json"))
	tok, _ := ag.Add("neon")
	idle := &fakeRex{capture: "done.\n\n╭────╮\n│ ❯  │\n╰────╯"}
	bell := NewDoorbell(map[string]Target{"neon": {Session: "drive", Window: "neon"}}, "", idle, s, clk, func(string, ...any) {})
	srv := httptest.NewServer((&Server{Store: s, Agents: ag, Bell: bell}).Handler())
	defer srv.Close()
	task, _ := s.CreateTask("claude", "neon", "do it", "body", 0)
	bell.Check("neon", false)
	c, err := s.Claim("neon", ClaimReq{TaskID: task.ID})
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(3 * time.Minute)
	if _, err := NewClient(srv.URL, tok).Finish(task.ID, "release", c.Token, "", 0); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		idle.mu.Lock()
		n := len(idle.sent)
		idle.mu.Unlock()
		if n == 2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("release did not ring the recipient: sent %q", idle.sent)
}

// A finish that is retried (the answer was lost) with the same token, action and text returns the finished task and
// sends no second message; a different action or text is still claim_lost.
func TestFinishIdempotentRetry(t *testing.T) {
	s := newStore(t, newClock())
	task, _ := s.CreateTask("claude", "neon", "do it", "body", 0)
	c, err := s.Claim("neon", ClaimReq{TaskID: task.ID})
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.Finish("neon", task.ID, "done", c.Token, "ok", 0)
	if err != nil || first.State != "done" {
		t.Fatalf("first finish: %+v, %v", first, err)
	}
	again, err := s.Finish("neon", task.ID, "done", c.Token, "ok", 0)
	if err != nil || again.State != "done" || again.Result != "ok" || again.ID != task.ID {
		t.Fatalf("retry: %+v, %v; want the finished task", again, err)
	}
	msgs, _ := s.Inbox("claude", true)
	n := 0
	for _, m := range msgs {
		if m.Re == task.ID {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("completion messages = %d, want 1", n)
	}
	for _, tc := range []struct{ action, text string }{{"fail", "ok"}, {"block", "ok"}, {"done", "other result"}, {"release", ""}, {"renew", ""}} {
		if _, err := s.Finish("neon", task.ID, tc.action, c.Token, tc.text, 0); !errors.Is(err, ErrClaimLost) {
			t.Errorf("%s %q after done: err = %v, want claim_lost", tc.action, tc.text, err)
		}
	}
	if _, err := s.Finish("pi", task.ID, "done", c.Token, "ok", 0); !errors.Is(err, ErrClaimLost) {
		t.Errorf("another agent's retry: err = %v, want claim_lost", err)
	}
}

// A finish whose answer is lost on the way back (server did the work, client saw a 502) is retried by the client and
// comes out as success with one message, not as claim_lost.
// An answer cut off halfway is a lost answer, not a broken one.
func TestClientFinishRetriesHalfAnswer(t *testing.T) {
	s := newStore(t, newClock())
	ag := NewAgents(filepath.Join(t.TempDir(), "agents.json"))
	tok, _ := ag.Add("neon")
	real := (&Server{Store: s, Agents: ag}).Handler()
	cut := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/done") && cut == 0 {
			cut++
			real.ServeHTTP(httptest.NewRecorder(), r)
			w.Header().Set("Content-Length", "500")
			_, _ = w.Write([]byte("{\"id\":\"1a"))
			return
		}
		real.ServeHTTP(w, r)
	}))
	defer srv.Close()
	task, _ := s.CreateTask("claude", "neon", "do it", "body", 0)
	c, _ := s.Claim("neon", ClaimReq{TaskID: task.ID})
	if got, err := NewClient(srv.URL, tok).Finish(task.ID, "done", c.Token, "ok", 0); err != nil || got.State != "done" {
		t.Fatalf("finish = %+v, %v", got, err)
	}
}

// More than 500 messages in the window: the log keeps the newest, in order.
func TestLogKeepsTheNewestMessages(t *testing.T) {
	clk := newClock()
	s := newStore(t, clk)
	var last string
	for i := 0; i < 505; i++ {
		m, err := s.SendMessage("claude", "neon", "", "m")
		if err != nil {
			t.Fatal(err)
		}
		last = m.ID
		clk.Advance(time.Millisecond)
	}
	es, err := s.Log("", 0)
	if err != nil || len(es) != 500 || !strings.HasPrefix(es[len(es)-1].Text, last) {
		t.Fatalf("%d entries, %v; the newest message must be last", len(es), err)
	}
}

func TestClientFinishRetriesLostAnswer(t *testing.T) {
	s := newStore(t, newClock())
	ag := NewAgents(filepath.Join(t.TempDir(), "agents.json"))
	tok, _ := ag.Add("neon")
	real := (&Server{Store: s, Agents: ag}).Handler()
	drops := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/done") && drops == 0 {
			drops++
			real.ServeHTTP(httptest.NewRecorder(), r) // the work happens, the answer is lost
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		real.ServeHTTP(w, r)
	}))
	defer srv.Close()
	task, _ := s.CreateTask("claude", "neon", "do it", "body", 0)
	c, _ := s.Claim("neon", ClaimReq{TaskID: task.ID})
	got, err := NewClient(srv.URL, tok).Finish(task.ID, "done", c.Token, "ok", 0)
	if err != nil || got.State != "done" || drops != 1 {
		t.Fatalf("finish = %+v, %v (drops %d)", got, err, drops)
	}
	msgs, _ := s.Inbox("claude", true)
	if len(msgs) != 1 {
		t.Errorf("messages = %d, want 1", len(msgs))
	}
}

// ---- Courier hardening (2026-12-31): lost inbox answer ----

// lostFirst serves the first request whose path ends in suffix, drops its answer (the work happens, the client
// sees a half answer), and passes everything else through.
func lostFirst(real http.Handler, suffix string, drops *int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, suffix) && *drops == 0 {
			*drops++
			real.ServeHTTP(httptest.NewRecorder(), r)
			w.Header().Set("Content-Length", "500")
			_, _ = w.Write([]byte(`{"messages":[`))
			return
		}
		real.ServeHTTP(w, r)
	})
}

// A lost inbox answer must not hide the message: the reader acknowledges only what it decoded.
func TestInboxLostReplyNeverHidesUnreadMessage(t *testing.T) {
	s := newStore(t, newClock())
	ag := NewAgents(filepath.Join(t.TempDir(), "agents.json"))
	tokC, _ := ag.Add("claude")
	tokN, _ := ag.Add("neon")
	drops := 0
	srv := httptest.NewServer(lostFirst((&Server{Store: s, Agents: ag}).Handler(), "/inbox", &drops))
	defer srv.Close()

	sent, err := NewClient(srv.URL, tokC).Send("neon", "", "critical handoff")
	if err != nil {
		t.Fatal(err)
	}
	neon := NewClient(srv.URL, tokN)
	if _, err := neon.Inbox(false); err == nil {
		t.Fatal("first Inbox call should fail on the cut answer")
	}
	got, err := neon.Inbox(false)
	if err != nil {
		t.Fatalf("retry Inbox: %v", err)
	}
	if len(got) != 1 || got[0].ID != sent.ID {
		t.Fatalf("retry returned %+v, want message %s", got, sent.ID)
	}
	// The retry was acknowledged: now it is read.
	again, err := neon.Inbox(false)
	if err != nil || len(again) != 0 {
		t.Fatalf("third Inbox = %+v, %v; want empty (acknowledged)", again, err)
	}
}

// Same shape for `wait`: a lost reply is found again by the next wait with the same cursor.
func TestWaitLostReplyIsFoundAgain(t *testing.T) {
	s := newStore(t, newClock())
	ag := NewAgents(filepath.Join(t.TempDir(), "agents.json"))
	tokC, _ := ag.Add("claude")
	tokN, _ := ag.Add("neon")
	drops := 0
	srv := httptest.NewServer(lostFirst((&Server{Store: s, Agents: ag}).Handler(), "/wait", &drops))
	defer srv.Close()
	claude, neon := NewClient(srv.URL, tokC), NewClient(srv.URL, tokN)
	q, _ := claude.Send("neon", "", "status?")
	r, _ := neon.Send("claude", q.ID, "fine")
	got, err := claude.Wait(q.ID, "", 5*time.Second) // Wait retries the cut answer itself
	if err != nil || got.ID != r.ID {
		t.Fatalf("wait = %+v, %v; want %s", got, err, r.ID)
	}
	if drops != 1 {
		t.Fatalf("drops = %d, want 1", drops)
	}
	if n, _, _ := s.Pending("claude"); n != 0 {
		t.Fatalf("pending after acknowledged wait = %d, want 0", n)
	}
}

// An old client never acknowledges: a plain GET (no ack=client) still marks read, as before.
func TestLegacyInboxGetStillMarksRead(t *testing.T) {
	s := newStore(t, newClock())
	ag := NewAgents(filepath.Join(t.TempDir(), "agents.json"))
	tok, _ := ag.Add("neon")
	srv := httptest.NewServer((&Server{Store: s, Agents: ag}).Handler())
	defer srv.Close()
	if _, err := s.SendMessage("claude", "neon", "", "hi"); err != nil {
		t.Fatal(err)
	}
	get := func(path string) string {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var b bytes.Buffer
		_, _ = b.ReadFrom(resp.Body)
		return b.String()
	}
	if !strings.Contains(get("/v1/inbox"), `"hi"`) {
		t.Fatal("legacy inbox did not return the message")
	}
	if strings.Contains(get("/v1/inbox"), `"hi"`) {
		t.Fatal("legacy inbox GET must still mark read")
	}
}

// Reading twice without an acknowledgment must not ring the doorbell twice.
func TestUnackedRepeatReadDoesNotRingTwice(t *testing.T) {
	clk := newClock()
	s := newStore(t, clk)
	r := &fakeRex{capture: "╭────╮\n│ ❯  │\n╰────╯"}
	b := NewDoorbell(map[string]Target{"neon": {}}, "", r, s, clk, t.Logf)
	if _, err := s.SendMessage("claude", "neon", "", "hi"); err != nil {
		t.Fatal(err)
	}
	if rang, why := b.Check("neon", false); !rang {
		t.Fatal(why)
	}
	for i := 0; i < 2; i++ {
		if ms, err := s.InboxPeek("neon", false); err != nil || len(ms) != 1 {
			t.Fatalf("peek %d = %v, %v", i, ms, err)
		}
	}
	clk.Advance(5 * time.Minute)
	if rang, _ := b.Check("neon", false); rang || len(r.sent) != 1 {
		t.Fatalf("rang again for the same unacknowledged mail: sent=%q", r.sent)
	}
}

// An agent can acknowledge only mail it may read.
func TestAckIgnoresOthersMail(t *testing.T) {
	s := newStore(t, newClock())
	m, _ := s.SendMessage("claude", "pi", "", "for pi")
	if err := s.Ack("neon", []string{m.ID}); err != nil {
		t.Fatal(err)
	}
	if n, _, _ := s.Pending("pi"); n != 1 {
		t.Fatalf("pi pending = %d, want 1 (neon's ack must not count)", n)
	}
	if err := s.Ack("pi", []string{m.ID}); err != nil {
		t.Fatal(err)
	}
	if n, _, _ := s.Pending("pi"); n != 0 {
		t.Fatalf("pi pending = %d after its own ack, want 0", n)
	}
}

// ---- Courier hardening (2026-12-31): a clock that steps backward ----

// A message sent after a backward step must still sort above the one before it, so the doorbell's cursor moves forward.
func TestDoorbellRingsAfterBackwardClockStep(t *testing.T) {
	clk := newClock()
	s := newStore(t, clk)
	idle := &fakeRex{capture: "done.\n\n╭────╮\n│ ❯  │\n╰────╯"}
	d := NewDoorbell(map[string]Target{"neon": {Session: "drive", Window: "neon"}}, "", idle, s, clk, func(string, ...any) {})

	if _, err := s.SendMessage("claude", "neon", "", "first"); err != nil {
		t.Fatal(err)
	}
	if rang, why := d.Check("neon", false); !rang {
		t.Fatalf("first ring failed: %s", why)
	}
	clk.Advance(time.Second)
	if _, err := s.Inbox("neon", false); err != nil {
		t.Fatal(err)
	}
	d.Check("neon", false)

	clk.Advance(-6 * time.Second) // NTP steps the clock back; the second message gets an earlier timestamp
	if _, err := s.SendMessage("claude", "neon", "", "second"); err != nil {
		t.Fatal(err)
	}
	clk.Advance(5*time.Minute + 5*time.Second)
	if rang, why := d.Check("neon", false); !rang {
		t.Fatalf("doorbell never rang for a waiting message after a clock step back: %s (sent=%q)", why, idle.sent)
	}
	if len(idle.sent) != 2 {
		t.Fatalf("rings = %d, want 2: %q", len(idle.sent), idle.sent)
	}
}

// A big step back must not mute the doorbell for as long as the step: the 2-minute limit counts from the step, not from the future.
func TestDoorbellRateLimitSurvivesBigClockStepBack(t *testing.T) {
	clk := newClock()
	s := newStore(t, clk)
	idle := &fakeRex{capture: "╭────╮\n│ ❯  │\n╰────╯"}
	d := NewDoorbell(map[string]Target{"neon": {}}, "", idle, s, clk, func(string, ...any) {})
	s.SendMessage("claude", "neon", "", "first")
	if rang, why := d.Check("neon", false); !rang {
		t.Fatal(why)
	}
	s.Inbox("neon", false)
	clk.Advance(-2 * time.Hour)
	s.SendMessage("claude", "neon", "", "second")
	clk.Advance(3 * time.Minute)
	if rang, why := d.Check("neon", false); !rang {
		t.Fatalf("muted after a 2 h step back: %s", why)
	}
}

// wait --after must find a reply that was stored after a backward step.
func TestWaitAfterCursorSurvivesBackwardClockStep(t *testing.T) {
	clk := newClock()
	s := newStore(t, clk)
	ag := NewAgents(filepath.Join(t.TempDir(), "agents.json"))
	tokC, _ := ag.Add("claude")
	tokO, _ := ag.Add("opencode")
	srv := httptest.NewServer((&Server{Store: s, Agents: ag}).Handler())
	defer srv.Close()
	claude, opencode := NewClient(srv.URL, tokC), NewClient(srv.URL, tokO)

	q, err := claude.Send("opencode", "", "status?")
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(5 * time.Second)
	r1, _ := opencode.Send("claude", q.ID, "first reply")
	if got1, err := claude.Wait(q.ID, "", time.Second); err != nil || got1.ID != r1.ID {
		t.Fatalf("first wait = (%+v, %v), want %s", got1, err, r1.ID)
	}
	clk.Advance(-10 * time.Second)
	r2, err := opencode.Send("claude", q.ID, "second reply")
	if err != nil {
		t.Fatal(err)
	}
	got2, err := claude.Wait(q.ID, r1.ID, 300*time.Millisecond)
	if err != nil || got2.ID != r2.ID {
		t.Fatalf("wait after %s missed reply %s: %v", r1.ID, r2.ID, err)
	}
}

// Ids stay above the newest stored id across a restart whose clock is behind, for messages and tasks alike.
func TestIDsNeverFallBelowNewestStoredAcrossRestart(t *testing.T) {
	clk := newClock()
	path := filepath.Join(t.TempDir(), "am.db")
	s, err := OpenStore(path, clk)
	if err != nil {
		t.Fatal(err)
	}
	var newest string
	for i := 0; i < 5; i++ { // several in one millisecond, then a task
		m, _ := s.SendMessage("claude", "neon", "", "x")
		newest = max(newest, m.ID)
	}
	task, _ := s.CreateTask("claude", "neon", "t", "b", 0)
	newest = max(newest, task.ID)
	s.Close()

	clk.Advance(-time.Hour) // the machine restarts with its clock an hour behind
	s2, err := OpenStore(path, clk)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	for i := 0; i < 3; i++ {
		m, _ := s2.SendMessage("claude", "neon", "", "y")
		if m.ID <= newest {
			t.Fatalf("id %s <= newest stored %s after restart", m.ID, newest)
		}
		newest = m.ID
	}
	t2, _ := s2.CreateTask("claude", "neon", "t2", "b", 0)
	if t2.ID <= newest {
		t.Fatalf("task id %s <= %s", t2.ID, newest)
	}
}

// More than 4096 ids in one millisecond still sort strictly upward.
func TestIDsStayOrderedPastTheSequenceLimit(t *testing.T) {
	s := newStore(t, newClock())
	prev := ""
	for i := 0; i < 5000; i++ {
		id := s.newID()
		if id <= prev {
			t.Fatalf("id %d (%s) <= previous (%s)", i, id, prev)
		}
		prev = id
	}
}

// A task that becomes ready after a backward step still counts as news for the doorbell (its pending cursor rises).
func TestPendingCursorRisesForTaskAfterBackwardClockStep(t *testing.T) {
	clk := newClock()
	s := newStore(t, clk)
	m, _ := s.SendMessage("claude", "neon", "", "second")
	c1 := m.ID // the doorbell rang for it; neon read it
	s.Inbox("neon", false)
	clk.Advance(-time.Minute)
	if _, err := s.CreateTask("claude", "neon", "after the step", "b", 0); err != nil {
		t.Fatal(err)
	}
	if _, c2, _ := s.Pending("neon"); c2 <= c1 {
		t.Fatalf("task cursor %s <= earlier message cursor %s: the doorbell would call it old news", c2, c1)
	}
}

// ---- Courier hardening (2026-12-31): renew ----

// A plain renew must not cut short a longer lease the holder already has.
func TestRenewWithoutLeaseNeverShortensClaim(t *testing.T) {
	clk := newClock()
	s := newStore(t, clk)
	task, err := s.CreateTask("claude", "any", "long build", "body", 0) // the task's own lease: 15 min
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.Claim("opencode", ClaimReq{TaskID: task.ID, Key: "a", Lease: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(5 * time.Minute)
	if _, err := s.Finish("opencode", task.ID, "renew", first.Token, "", 0); err != nil {
		t.Fatalf("renew: %v", err)
	}
	clk.Advance(30 * time.Minute) // 35 min into a 2 h claim
	if _, err := s.Claim("pi", ClaimReq{TaskID: task.ID, Key: "b"}); !errors.Is(err, ErrTaskClaimed) {
		t.Fatalf("second claim 35 min into a renewed 2h lease: err = %v, want task_claimed (the task would run twice)", err)
	}
	if _, err := s.Finish("opencode", task.ID, "done", first.Token, "ok", 0); err != nil {
		t.Fatalf("holder's done: %v", err)
	}
}

// A plain renew pushes out by the claim's own lease, not the task's default.
func TestRenewUsesTheClaimsOwnLease(t *testing.T) {
	clk := newClock()
	s := newStore(t, clk)
	task, _ := s.CreateTask("claude", "any", "t", "b", 0)
	c, _ := s.Claim("opencode", ClaimReq{TaskID: task.ID, Lease: 2 * time.Hour})
	clk.Advance(110 * time.Minute)
	got, err := s.Finish("opencode", task.ID, "renew", c.Token, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if want := clk.Now().Add(2 * time.Hour).UnixMilli(); got.LeaseUntil != want {
		t.Fatalf("lease_until = %d, want %d (now + the claim's 2h)", got.LeaseUntil, want)
	}
	// An explicit shorter lease is the holder's choice and still applies.
	got, err = s.Finish("opencode", task.ID, "renew", c.Token, "", 10*time.Minute)
	if err != nil || got.LeaseUntil != clk.Now().Add(10*time.Minute).UnixMilli() {
		t.Fatalf("explicit renew = %+v, %v", got, err)
	}
}

// A database from before the claim_lease_ms column opens, keeps its rows, and a claimed row renews safely.
func TestOldDatabaseMigratesAndKeepsClaims(t *testing.T) {
	clk := newClock()
	path := filepath.Join(t.TempDir(), "old.db")
	s, err := OpenStore(path, clk)
	if err != nil {
		t.Fatal(err)
	}
	task, _ := s.CreateTask("claude", "any", "t", "b", 0)
	c, _ := s.Claim("opencode", ClaimReq{TaskID: task.ID, Lease: time.Hour})
	if _, err := s.db.Exec(`ALTER TABLE tasks DROP COLUMN claim_lease_ms`); err != nil { // back to the old shape
		t.Fatal(err)
	}
	s.Close()

	s2, err := OpenStore(path, clk) // migrates, twice is harmless
	if err != nil {
		t.Fatal(err)
	}
	s2.Close()
	s2, err = OpenStore(path, clk)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	clk.Advance(10 * time.Minute)
	got, err := s2.Finish("opencode", task.ID, "renew", c.Token, "", 0)
	if err != nil {
		t.Fatalf("renew on a migrated claim: %v", err)
	}
	if got.LeaseUntil < clk.Now().Add(50*time.Minute).UnixMilli() {
		t.Fatalf("renew on an old row shortened the lease: %d", got.LeaseUntil)
	}
}

// Run by hand against a COPY of the live database (sqlite3 live.db ".backup copy.db"):
// AGENTMAIL_DB_COPY=/path/copy.db go test -run TestMigrateCopyOfLiveDatabase -v
func TestMigrateCopyOfLiveDatabase(t *testing.T) {
	path := os.Getenv("AGENTMAIL_DB_COPY")
	if path == "" {
		t.Skip("set AGENTMAIL_DB_COPY to a copy of the live database")
	}
	count := func(s *Store, q string) (n int) {
		if err := s.db.QueryRow(q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	s, err := OpenStore(path, newClock()) // a clock far behind the data: ids must still rise above it
	if err != nil {
		t.Fatal(err)
	}
	msgs, tasks := count(s, "SELECT COUNT(*) FROM messages"), count(s, "SELECT COUNT(*) FROM tasks")
	var newest string
	_ = s.db.QueryRow("SELECT MAX(id) FROM messages").Scan(&newest)
	m, err := s.SendMessage("claude", "neon", "", "migration probe")
	if err != nil || m.ID <= newest {
		t.Fatalf("probe id %s vs newest %s: %v", m.ID, newest, err)
	}
	s.Close()
	s, err = OpenStore(path, newClock()) // second open: migration is idempotent
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := count(s, "SELECT COUNT(*) FROM messages"); got != msgs+1 {
		t.Fatalf("messages %d -> %d", msgs, got)
	}
	if got := count(s, "SELECT COUNT(*) FROM tasks"); got != tasks {
		t.Fatalf("tasks %d -> %d", tasks, got)
	}
	if got := count(s, "SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name='claim_lease_ms'"); got != 1 {
		t.Fatalf("claim_lease_ms column count = %d", got)
	}
	t.Logf("copy ok: %d messages, %d tasks kept; column added; probe id above newest %s", msgs, tasks, newest)
}
