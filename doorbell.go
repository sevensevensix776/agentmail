package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/sevensevensix776/agentmail/internal/gokit/atomicfile"
)

// Target says where an agent's terminal tab lives in Rex.
type Target struct {
	Host    string `json:"host"`    // rex -S value; "" = local
	Session string `json:"session"` // rex -s
	Window  string `json:"window"`  // rex -w
	Off     bool   `json:"off,omitempty"`
}

// Rex is the terminal multiplexer, behind an interface so tests need no Rex.
type Rex interface {
	Capture(t Target) (string, error)
	Send(t Target, input string) error // exact input, including any carriage return
}

// Pending is what the doorbell asks the store.
type Pending interface {
	Pending(agent string) (n int, newest string, err error)
}

const (
	ringEvery  = 2 * time.Minute
	ringGiveUp = 30 * time.Minute
)

type bellState struct {
	lastRing   time.Time
	lastNewest string // newest id covered by the last ring
	wantSince  time.Time
	gaveUp     string // newest id we stopped trying for
	seen       string // newest id the patience clock started for
	lastReason string // fixed label only, never terminal contents
}

// Doorbell types one short line into an idle agent tab: never message text.
type Doorbell struct {
	mu    sync.Mutex
	cfg   map[string]Target
	path  string
	rex   Rex
	pend  Pending
	clk   Clock
	logf  func(string, ...any)
	state map[string]*bellState
}

// NewDoorbell: path "" means do not persist `doorbell off`.
func NewDoorbell(cfg map[string]Target, path string, rex Rex, p Pending, clk Clock, logf func(string, ...any)) *Doorbell {
	if cfg == nil {
		cfg = map[string]Target{}
	}
	return &Doorbell{cfg: cfg, path: path, rex: rex, pend: p, clk: clk, logf: logf, state: map[string]*bellState{}}
}

// LoadDoorbell reads doorbell.json; a missing file means no doorbells.
func LoadDoorbell(path string, rex Rex, p Pending, clk Clock, logf func(string, ...any)) (*Doorbell, error) {
	cfg := map[string]Target{}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	return NewDoorbell(cfg, path, rex, p, clk, logf), nil
}

// SetOff turns one agent's doorbell off or on and saves the file.
func (d *Doorbell) SetOff(agent string, off bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	t, ok := d.cfg[agent]
	if !ok {
		return apiErr(ErrNotFound, "no doorbell entry for "+agent)
	}
	t.Off = off
	d.cfg[agent] = t
	if d.path == "" {
		return nil
	}
	data, _ := json.MarshalIndent(d.cfg, "", "  ")
	return atomicfile.Write(d.path, data, 0o600)
}

var (
	busyMarks = []string{"esc to cancel", "esc to interrupt", "Thinking", "Running"}
	promptRe  = regexp.MustCompile(`^[>❯›»$%#]$`)
)

// logicalLines drops blank lines and joins lines rex wrapped at the pane width (it ends a wrapped line with "\").
func logicalLines(capture string) []string {
	var out []string
	carry := ""
	for _, l := range strings.Split(capture, "\n") {
		if strings.HasSuffix(l, `\`) {
			carry += strings.TrimSuffix(l, `\`)
			continue
		}
		l = carry + l
		carry = ""
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	if strings.TrimSpace(carry) != "" {
		out = append(out, carry)
	}
	return out
}

// isRule is a line of box-drawing rule: the top or bottom edge of an input box.
func isRule(l string) bool {
	l = strings.TrimSpace(l)
	return l != "" && strings.Trim(l, "─━-") == ""
}

// looksIdle: of the last 3 logical lines (wrapped lines joined), none shows a busy marker and one is an empty input
// prompt (a lone prompt glyph, possibly inside a box border). A prompt framed by rules above and below (agy's input
// box) also counts up to 6 lines from the end: its footer and banners sit under the box.
func looksIdle(capture string) bool {
	all := logicalLines(capture)
	lines := all
	if len(lines) > 3 {
		lines = lines[len(lines)-3:]
	}
	if codexIdle(all) {
		return true
	}
	prompt := false
	for _, l := range lines {
		for _, b := range busyMarks {
			if strings.Contains(l, b) {
				return false
			}
		}
		core := strings.TrimSpace(strings.Trim(strings.TrimSpace(l), "│┃|"))
		if promptRe.MatchString(core) {
			prompt = true
		}
	}
	if prompt {
		return true
	}
	for i := max(1, len(all)-6); i < len(all)-1; i++ {
		if promptRe.MatchString(strings.TrimSpace(all[i])) && isRule(all[i-1]) && isRule(all[i+1]) {
			return true
		}
	}
	return false
}

// codexIdle: Codex draws a hint in its empty input box, so the prompt glyph is never alone, and two footer lines sit
// under it. While it works, its "esc to interrupt" line is just above the box.
func codexIdle(all []string) bool {
	for i := len(all) - 1; i >= max(0, len(all)-4); i-- {
		if strings.TrimSpace(all[i]) != "› Ask Codex to do anything" {
			continue
		}
		return !codexWorking(all)
	}
	return false
}

func codexWorking(lines []string) bool {
	for _, l := range lines[max(0, len(lines)-8):] {
		if strings.Contains(l, "esc to interrupt") && strings.HasPrefix(strings.TrimSpace(l), "•") {
			return true
		}
	}
	return false
}

// Check rings agent if something new waits and the tab looks idle. force skips the
// 2-minute limit and the "only for news" rule (it still checks idleness).
func (d *Doorbell) Check(agent string, force bool) (bool, string) {
	rang, why, _ := d.Ring(agent, force)
	return rang, why
}

// Ring is Check plus failed: true when the ring could not be attempted or carried out (no doorbell entry, the store or
// rex errored). A tab that is busy, off or has nothing new is not a failure.
func (d *Doorbell) Ring(agent string, force bool) (rang bool, why string, failed bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	t, ok := d.cfg[agent]
	if !ok {
		return false, "no doorbell entry", true
	}
	if t.Off {
		return false, "doorbell off", false
	}
	n, newest, err := d.pend.Pending(agent)
	if err != nil {
		return false, "pending: " + err.Error(), true
	}
	st := d.state[agent]
	if st == nil {
		st = &bellState{}
		d.state[agent] = st
	}
	now := d.clk.Now()
	if n == 0 {
		st.wantSince, st.gaveUp = time.Time{}, ""
		return false, "nothing pending", false
	}
	if now.Before(st.lastRing) { // the clock stepped back: the last ring is "in the future"; forget it so the 2-minute limit cannot mute us for the whole step
		st.lastRing = time.Time{}
	}
	if !force {
		if newest <= st.lastNewest {
			return false, "nothing new since last ring", false
		}
		if newest == st.gaveUp {
			return false, "gave up", false
		}
		if !st.lastRing.IsZero() && now.Sub(st.lastRing) < ringEvery {
			return false, "rang under 2 min ago", false
		}
	}
	if newest != st.seen { // new news restarts the 30-minute patience clock
		st.seen, st.wantSince = newest, now
	}
	if !force && now.Sub(st.wantSince) > ringGiveUp {
		st.gaveUp = newest
		d.logf("DOORBELL give-up agent=%s pending=%d last=%s", agent, n, st.lastReason)
		return false, "gave up after 30 min", false
	}
	capture, err := d.rex.Capture(t)
	if err != nil {
		st.lastReason = "capture-error"
		return false, "capture: " + err.Error(), true
	}
	idle := looksIdle(capture)
	leftover := "" // Codex's box holds exactly our own line: a ring that was interrupted before its Enter
	if agent == "codex" {
		idle = codexIdle(logicalLines(capture)) && codexDraft(capture, "Ask Codex to do anything")
		if !idle {
			leftover = codexOwnDraft(capture)
		}
	}
	if !idle && leftover == "" {
		st.lastReason = "not-idle"
		return false, "tab busy", false
	}
	line := fmt.Sprintf("agentmail: you have %d new (agentmail inbox)", n)
	if agent == "codex" {
		var reason string
		if leftover != "" {
			// Finish the interrupted ring with Enter only; never retype the line (it would double it).
			d.logf("DOORBELL finishing interrupted ring agent=codex")
			reason = d.enterWhenStable(t, leftover)
		} else {
			reason = d.submitCodex(t, line)
		}
		if reason != "" {
			st.lastReason = reason
			d.logf("DOORBELL withheld agent=codex reason=%s", reason)
			return false, reason, strings.HasSuffix(reason, "-error")
		}
	} else if err := d.rex.Send(t, line+"\r"); err != nil {
		st.lastReason = "send-error"
		return false, "send: " + err.Error(), true
	}
	// Enter may have landed even when the next capture fails. Never replay it.
	st.lastRing, st.lastNewest, st.wantSince = now, newest, time.Time{}
	if agent == "codex" && !d.codexStarted(t) {
		d.logf("DOORBELL unconfirmed agent=codex pending=%d", n)
		return false, "Enter sent, Codex start unconfirmed", false
	}
	d.logf("DOORBELL ring agent=%s pending=%d", agent, n)
	return true, "rang", false
}

// Match the whole input, including its boundaries. A matching line in the
// scrollback or the first line of a multiline draft must never authorize Enter.
func codexDraft(screen, line string) bool {
	lines := strings.Split(strings.TrimRight(screen, "\n"), "\n")
	if codexWorking(logicalLines(screen)) {
		return false
	}
	for i := len(lines) - 2; i >= max(1, len(lines)-4); i-- {
		if lines[i] != "› "+line {
			continue
		}
		if isRule(lines[i-1]) && isRule(lines[i+1]) {
			return true
		}
		// The shortcuts line disappears when typing. A warning can remain.
		return i+2 < len(lines) && lines[i-1] == "" && lines[i+1] == "" &&
			strings.HasPrefix(strings.TrimSpace(lines[i+2]), "GPT-")
	}
	return false
}

// ownLineRe is Courier's whole notification line. Anchored: our line plus any other character is not ours.
var ownLineRe = regexp.MustCompile(`^agentmail: you have [0-9]+ new \(agentmail inbox\)$`)

// codexOwnDraft returns Courier's notification line when it is the WHOLE draft in Codex's input box and Codex is
// not working, else "". Same box rules as codexDraft (the line must sit in the input box, not in the scrollback).
// Enter on anything else would submit text a person typed.
func codexOwnDraft(screen string) string {
	lines := strings.Split(strings.TrimRight(screen, "\n"), "\n")
	for i := len(lines) - 2; i >= max(1, len(lines)-4); i-- {
		text, ok := strings.CutPrefix(lines[i], "› ")
		if ok && ownLineRe.MatchString(text) && codexDraft(screen, text) {
			return text
		}
	}
	return ""
}

func (d *Doorbell) submitCodex(t Target, line string) string {
	// Codex treats a trailing Enter in a burst of text as a pasted newline.
	if err := d.rex.Send(t, line); err != nil {
		return "text-send-error"
	}
	return d.enterWhenStable(t, line)
}

// enterWhenStable sends Enter once the box has held exactly line, unchanged, in two captures; "" means sent.
func (d *Doorbell) enterWhenStable(t Target, line string) string {
	stable := false
	for range 8 {
		time.Sleep(100 * time.Millisecond)
		screen, err := d.rex.Capture(t)
		if err != nil {
			return "draft-capture-error"
		}
		if !stable && (codexIdle(logicalLines(screen)) || strings.HasSuffix(strings.TrimRight(screen, "\n"), "\n› "+line)) {
			continue
		}
		if !codexDraft(screen, line) {
			return "draft-changed-or-busy"
		}
		if stable {
			if err := d.rex.Send(t, "\r"); err != nil {
				return "enter-send-error"
			}
			return ""
		}
		stable = true
	}
	return "draft-not-stable"
}

func (d *Doorbell) codexStarted(t Target) bool {
	for range 8 {
		time.Sleep(100 * time.Millisecond)
		screen, err := d.rex.Capture(t)
		if err != nil {
			return false
		}
		if codexWorking(logicalLines(screen)) {
			return true
		}
	}
	return false
}

// Tick checks every configured agent. The server calls it every 30 s.
func (d *Doorbell) Tick() {
	d.mu.Lock()
	var names []string
	for n := range d.cfg {
		names = append(names, n)
	}
	d.mu.Unlock()
	for _, n := range names {
		d.Check(n, false)
	}
}

// execRex runs the real `rex` binary.
type execRex struct{}

func (execRex) args(t Target, verb string, extra ...string) []string {
	var a []string
	if t.Host != "" {
		a = append(a, "-S", t.Host)
	}
	a = append(a, verb)
	if t.Session != "" {
		a = append(a, "-s", t.Session)
	}
	if t.Window != "" {
		a = append(a, "-w", t.Window)
	}
	return append(a, extra...)
}

func (e execRex) run(t Target, verb string, extra ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, rexBin(), e.args(t, verb, extra...)...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("rex %s: %w: %s", verb, err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func (e execRex) Capture(t Target) (string, error) { return e.run(t, "capture", "--trim") }

func (e execRex) Send(t Target, input string) error {
	_, err := e.run(t, "send", input)
	return err
}

// rexBin is the rex executable: $AGENTMAIL_REX, else "rex" on PATH. launchd's PATH is
// short, so the plist sets AGENTMAIL_REX.
func rexBin() string {
	if p := os.Getenv("AGENTMAIL_REX"); p != "" {
		return p
	}
	return "rex"
}
