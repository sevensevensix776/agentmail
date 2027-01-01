package main

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/sevensevensix776/agentmail/internal/gokit/pitask"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/sevensevensix776/agentmail/internal/gokit/sqlitex"
)

// Store is the one SQLite database. The server process is its only writer: every
// write holds mu and runs in one transaction with conditional UPDATEs, so a second
// claimant loses cleanly instead of overwriting.
type Store struct {
	db  *sql.DB
	clk Clock
	mu  sync.Mutex

	// idmu guards the id clock: lastMS/lastSeq are the stamp of the newest id handed out or stored.
	idmu    sync.Mutex
	lastMS  int64
	lastSeq int

	cmu     sync.Mutex
	changed chan struct{} // closed and replaced on every new message
	salt    string
}

const schema = `
CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS messages(
  id TEXT PRIMARY KEY, sender TEXT NOT NULL, recipient TEXT NOT NULL,
  re TEXT NOT NULL DEFAULT '', thread TEXT NOT NULL, body TEXT NOT NULL, created INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS messages_to ON messages(recipient, id);
CREATE INDEX IF NOT EXISTS messages_re ON messages(re, id);
CREATE INDEX IF NOT EXISTS messages_thread ON messages(thread, id);
CREATE TABLE IF NOT EXISTS reads(
  msg_id TEXT NOT NULL, agent TEXT NOT NULL, read_at INTEGER NOT NULL, PRIMARY KEY(msg_id, agent));
CREATE TABLE IF NOT EXISTS tasks(
  id TEXT PRIMARY KEY, sender TEXT NOT NULL, recipient TEXT NOT NULL, title TEXT NOT NULL,
  body TEXT NOT NULL, state TEXT NOT NULL, holder TEXT NOT NULL DEFAULT '',
  epoch INTEGER NOT NULL DEFAULT 0, token_hash TEXT NOT NULL DEFAULT '',
  lease_until INTEGER NOT NULL DEFAULT 0, lease_ms INTEGER NOT NULL,
  result TEXT NOT NULL DEFAULT '', attempts INTEGER NOT NULL DEFAULT 0,
  claim_key TEXT NOT NULL DEFAULT '', created INTEGER NOT NULL, updated INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS tasks_to ON tasks(recipient, state, id);
`

// migrate adds columns that older databases lack. Additive only: old rows stay valid (the new column defaults to 0).
func migrate(db *sql.DB) error {
	// claim_lease_ms: the lease length the holder claimed with, so a plain renew pushes out by that, not by the task's default.
	var have int
	if err := db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name='claim_lease_ms'").Scan(&have); err != nil {
		return err
	}
	if have == 0 {
		if _, err := db.Exec("ALTER TABLE tasks ADD COLUMN claim_lease_ms INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	return nil
}

func OpenStore(path string, clk Clock) (*Store, error) {
	db, err := sqlitex.Open("sqlite3", path, sqlitex.Options{})
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer; reads queue behind it, which is fine at this scale
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	s := &Store{db: db, clk: clk, changed: make(chan struct{})}
	if err := s.seedIDClock(); err != nil {
		db.Close()
		return nil, err
	}
	// The salt makes idempotent claim tokens unguessable from (task, agent, key) alone.
	if err := db.QueryRow(`SELECT v FROM meta WHERE k='salt'`).Scan(&s.salt); err != nil {
		s.salt = randHex(16)
		if _, err := db.Exec(`INSERT INTO meta(k,v) VALUES('salt',?)`, s.salt); err != nil {
			db.Close()
			return nil, err
		}
	}
	_ = os.Chmod(path, 0o600)
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func (s *Store) nowMS() int64 { return s.clk.Now().UnixMilli() }

// newID is strictly increasing: 11 hex digits of milliseconds, 3 of sequence, then a random tail. The stamp never goes
// below the newest id handed out or stored (seedIDClock reads it back at open), so a clock stepped backward, or a
// restart with a clock that is behind, cannot make a new message sort below an older one. Everything that compares ids
// (the doorbell cursor, wait --after, Pending) relies on that.
func (s *Store) newID() string {
	ms, seq := s.nextStamp()
	return fmt.Sprintf("%011x%03x%s", ms, seq, randHex(2))
}

func (s *Store) nextStamp() (int64, int) {
	s.idmu.Lock()
	defer s.idmu.Unlock()
	switch now := s.nowMS(); {
	case now > s.lastMS:
		s.lastMS, s.lastSeq = now, 0
	case s.lastSeq >= 0xfff: // more than 4096 in one millisecond: borrow the next one
		s.lastMS, s.lastSeq = s.lastMS+1, 0
	default:
		s.lastSeq++
	}
	return s.lastMS, s.lastSeq
}

// readyStamp dates "this task became ready" for Pending: wall time, but strictly above the newest id's millisecond, so
// the news rises in the doorbell's cursor even after a backward clock step (a task key is `<ms>.` and sorts below a
// message id of the same millisecond).
func (s *Store) readyStamp() int64 {
	s.idmu.Lock()
	defer s.idmu.Unlock()
	if now := s.nowMS(); now > s.lastMS {
		s.lastMS, s.lastSeq = now, 0
	} else {
		s.lastMS, s.lastSeq = s.lastMS+1, 0
	}
	return s.lastMS
}

// idStamp splits an id into its millisecond and sequence parts (0, 0 for a malformed id).
func idStamp(id string) (int64, int) {
	if len(id) < 14 {
		return 0, 0
	}
	ms, err1 := strconv.ParseInt(id[:11], 16, 64)
	seq, err2 := strconv.ParseInt(id[11:14], 16, 32)
	if err1 != nil || err2 != nil {
		return 0, 0
	}
	return ms, int(seq)
}

// seedIDClock starts the id clock at the newest id (and newest task stamp) already stored.
func (s *Store) seedIDClock() error {
	for _, q := range []string{"SELECT MAX(id) FROM messages", "SELECT MAX(id) FROM tasks"} {
		var id sql.NullString
		if err := s.db.QueryRow(q).Scan(&id); err != nil {
			return err
		}
		if ms, seq := idStamp(id.String); ms > s.lastMS || (ms == s.lastMS && seq > s.lastSeq) {
			s.lastMS, s.lastSeq = ms, seq
		}
	}
	var upd sql.NullInt64
	if err := s.db.QueryRow("SELECT MAX(updated) FROM tasks").Scan(&upd); err != nil {
		return err
	}
	if upd.Int64 > s.lastMS {
		s.lastMS, s.lastSeq = upd.Int64, 0
	}
	return nil
}

// Changed returns a channel closed on the next new message (for long-poll).
func (s *Store) Changed() <-chan struct{} {
	s.cmu.Lock()
	defer s.cmu.Unlock()
	return s.changed
}

func (s *Store) signal() {
	s.cmu.Lock()
	close(s.changed)
	s.changed = make(chan struct{})
	s.cmu.Unlock()
}

type execer interface {
	Exec(string, ...any) (sql.Result, error)
	QueryRow(string, ...any) *sql.Row
}

func (s *Store) insertMessage(x execer, from, to, re, body string) (Message, error) {
	m := Message{ID: s.newID(), From: from, To: to, Re: re, Body: body, Created: s.nowMS()}
	m.Thread = m.ID
	if re != "" {
		m.Thread = re // a reply to a task, or to an unknown id, roots at that id
		var th string
		if x.QueryRow(`SELECT thread FROM messages WHERE id=?`, re).Scan(&th) == nil {
			m.Thread = th
		}
	}
	_, err := x.Exec(`INSERT INTO messages(id,sender,recipient,re,thread,body,created) VALUES(?,?,?,?,?,?,?)`,
		m.ID, m.From, m.To, m.Re, m.Thread, m.Body, m.Created)
	return m, err
}

// SendMessage stores a message. The caller (server) has already authenticated `from`.
func (s *Store) SendMessage(from, to, re, body string) (Message, error) {
	if strings.TrimSpace(body) == "" || to == "" {
		return Message{}, apiErr(ErrBadRequest, "to and body are required")
	}
	if err := checkCodex(to, body); err != nil {
		return Message{}, err
	}
	if err := checkText(body); err != nil {
		return Message{}, err
	}
	s.mu.Lock()
	m, err := s.insertMessage(s.db, from, to, re, body)
	s.mu.Unlock()
	if err == nil {
		s.signal()
	}
	return m, err
}

const msgCols = `id,sender,recipient,re,thread,body,created`

func scanMessages(rows *sql.Rows) ([]Message, error) {
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.From, &m.To, &m.Re, &m.Thread, &m.Body, &m.Created); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) markRead(agent string, ms []Message) {
	if len(ms) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowMS()
	for _, m := range ms {
		if _, err := s.db.Exec(`INSERT OR IGNORE INTO reads(msg_id,agent,read_at) VALUES(?,?,?)`, m.ID, agent, now); err != nil {
			log.Printf("ERROR markRead msg=%s agent=%s: %v", m.ID, agent, err)
		}
	}
}

// Inbox returns messages addressed to agent (or "all"), oldest first, and marks
// them read. all=false: only unread. all=true: the 50 most recent, read or not.
// This is the legacy delivery: a lost answer loses the mail. Clients that acknowledge use InboxPeek and Ack.
func (s *Store) Inbox(agent string, all bool) ([]Message, error) { return s.inbox(agent, all, true) }

// InboxPeek is Inbox without marking: the reader marks the ids it decoded with Ack, so a lost answer loses nothing.
func (s *Store) InboxPeek(agent string, all bool) ([]Message, error) {
	return s.inbox(agent, all, false)
}

// Ack marks messages read for agent. Only mail agent may read counts; any other id is ignored.
func (s *Store) Ack(agent string, ids []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowMS()
	for _, id := range ids {
		if _, err := s.db.Exec("INSERT OR IGNORE INTO reads(msg_id,agent,read_at) "+
			"SELECT id,?,? FROM messages WHERE id=? AND (recipient=? OR recipient='all')", agent, now, id, agent); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) inbox(agent string, all, mark bool) ([]Message, error) {
	var rows *sql.Rows
	var err error
	if all {
		rows, err = s.db.Query(`SELECT `+msgCols+` FROM (SELECT `+msgCols+` FROM messages
			WHERE (recipient=? OR recipient='all') AND sender<>? ORDER BY id DESC LIMIT 50) ORDER BY id`, agent, agent)
	} else {
		rows, err = s.db.Query(`SELECT `+msgCols+` FROM messages m
			WHERE (recipient=? OR recipient='all') AND sender<>?
			AND NOT EXISTS(SELECT 1 FROM reads r WHERE r.msg_id=m.id AND r.agent=?) ORDER BY id LIMIT 200`, agent, agent, agent)
	}
	if err != nil {
		return nil, err
	}
	ms, err := scanMessages(rows)
	if err == nil && mark {
		s.markRead(agent, ms)
	}
	return ms, err
}

// visible reports whether agent may read m.
func visible(agent string, m Message) bool {
	return m.From == agent || m.To == agent || m.To == "all"
}

func (s *Store) Message(agent, id string) (Message, error) { return s.message(agent, id, true) }

// MessagePeek is Message without marking read (the reader acknowledges with Ack).
func (s *Store) MessagePeek(agent, id string) (Message, error) { return s.message(agent, id, false) }

func (s *Store) message(agent, id string, mark bool) (Message, error) {
	rows, err := s.db.Query(`SELECT `+msgCols+` FROM messages WHERE id=?`, id)
	if err != nil {
		return Message{}, err
	}
	ms, err := scanMessages(rows)
	if err != nil {
		return Message{}, err
	}
	if len(ms) == 0 || !visible(agent, ms[0]) {
		return Message{}, ErrNotFound
	}
	if mark {
		s.markRead(agent, ms[:1])
	}
	return ms[0], nil
}

// Thread returns every message in the thread of id that agent may see.
func (s *Store) Thread(agent, id string) ([]Message, error) {
	rows, err := s.db.Query(`SELECT `+msgCols+` FROM messages WHERE thread=? OR thread=(SELECT thread FROM messages WHERE id=?) ORDER BY id`, id, id)
	if err != nil {
		return nil, err
	}
	all, err := scanMessages(rows)
	var out []Message
	for _, m := range all {
		if visible(agent, m) {
			out = append(out, m)
		}
	}
	if err == nil && len(out) == 0 {
		return nil, ErrNotFound // unknown id, or a thread the caller may not see: the same answer, so ids do not leak
	}
	return out, err
}

// FindReply returns the first message to agent with re=<re> and id > after, marking it read when mark is set.
// It queries by re and cursor directly, so a reply posted before the caller started
// waiting is found (board #903 paged a feed and missed it).
func (s *Store) FindReply(agent, re, after string, mark bool) (*Message, error) {
	rows, err := s.db.Query(`SELECT `+msgCols+` FROM messages
		WHERE re=? AND id>? AND (recipient=? OR recipient='all') AND sender<>? ORDER BY id LIMIT 1`, re, after, agent, agent)
	if err != nil {
		return nil, err
	}
	ms, err := scanMessages(rows)
	if err != nil || len(ms) == 0 {
		return nil, err
	}
	if mark {
		s.markRead(agent, ms)
	}
	return &ms[0], nil
}

// Log returns messages and tasks touched since `since` (unix ms), optionally for one agent.
type LogEntry struct {
	At   int64  `json:"at"`
	Kind string `json:"kind"` // message | task
	Text string `json:"text"`
}

func (s *Store) Log(agent string, since int64) ([]LogEntry, error) {
	var out []LogEntry
	q := `SELECT ` + msgCols + ` FROM messages WHERE created>=?`
	args := []any{since}
	if agent != "" {
		q += ` AND (sender=? OR recipient=?)`
		args = append(args, agent, agent)
	}
	rows, err := s.db.Query(q+` ORDER BY id DESC LIMIT 500`, args...) // the newest 500; sortLog puts them in order
	if err != nil {
		return nil, err
	}
	ms, err := scanMessages(rows)
	if err != nil {
		return nil, err
	}
	for _, m := range ms {
		out = append(out, LogEntry{m.Created, "message", fmt.Sprintf("%s %s -> %s re=%s (%d bytes)", m.ID, m.From, m.To, m.Re, len(m.Body))})
	}
	// Filter by update time in SQL: the 500 newest ids are not the 500 most recently updated tasks.
	tq, targs := `SELECT `+taskCols+` FROM tasks WHERE updated>=?`, []any{since}
	if agent != "" {
		tq += ` AND (sender=? OR recipient=? OR holder=?)`
		targs = append(targs, agent, agent, agent)
	}
	trows, err := s.db.Query(tq+` ORDER BY updated DESC LIMIT 500`, targs...)
	if err != nil {
		return nil, err
	}
	ts, err := s.scanTasks(trows)
	if err != nil {
		return nil, err
	}
	for _, t := range ts {
		out = append(out, LogEntry{t.Updated, "task", fmt.Sprintf("%s %s -> %s [%s] holder=%s epoch=%d %q", t.ID, t.From, t.To, t.State, t.Holder, t.Epoch, t.Title)})
	}
	sortLog(out)
	return out, nil
}

func sortLog(l []LogEntry) {
	for i := 1; i < len(l); i++ {
		for j := i; j > 0 && l[j].At < l[j-1].At; j-- {
			l[j], l[j-1] = l[j-1], l[j]
		}
	}
}

// ---- tasks ----

const taskCols = `id,sender,recipient,title,body,state,holder,epoch,lease_until,lease_ms,result,attempts,created,updated`

func (s *Store) scanTasks(rows *sql.Rows) ([]Task, error) {
	defer rows.Close()
	now := s.nowMS()
	var out []Task
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.ID, &t.From, &t.To, &t.Title, &t.Body, &t.State, &t.Holder, &t.Epoch, &t.LeaseUntil, &t.LeaseMS, &t.Result, &t.Attempts, &t.Created, &t.Updated); err != nil {
			return nil, err
		}
		if t.State == "claimed" && t.LeaseUntil <= now {
			t.State, t.Holder = "ready", "" // lazy lease expiry, never stored
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SweepLapsed stores lease expiry: every task still 'claimed' whose lease_until <= now
// goes back to 'ready' with holder ”, and its sender gets a message from "courier"
// (re = task id) saying who held it and that it is back in the queue.
func (s *Store) SweepLapsed() ([]Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowMS()

	// Select the lapsed rows first. Scan by hand (not scanTasks, which rewrites the
	// stored state) so the returned tasks still carry the old holder.
	rows, err := s.db.Query(`SELECT `+taskCols+` FROM tasks WHERE state='claimed' AND lease_until<=?`, now)
	if err != nil {
		return nil, err
	}
	var lapsed []Task
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.ID, &t.From, &t.To, &t.Title, &t.Body, &t.State, &t.Holder, &t.Epoch, &t.LeaseUntil, &t.LeaseMS, &t.Result, &t.Attempts, &t.Created, &t.Updated); err != nil {
			rows.Close()
			return nil, err
		}
		lapsed = append(lapsed, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(lapsed) == 0 {
		return nil, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Return only the tasks whose UPDATE actually flipped the row: a task renewed or
	// claimed between our SELECT and the UPDATE leaves its epoch changed, so the
	// conditional UPDATE affects 0 rows and must not be reported (or notified).
	out := make([]Task, 0, len(lapsed))
	for i := range lapsed {
		t := &lapsed[i]
		// updated = when the lease lapsed, not when this sweep ran: Pending dates a lapsed claim by lease_until, and the
		// sweep must not move that date (the doorbell would ring a second time for the same lapse).
		res, err := tx.Exec(`UPDATE tasks SET state='ready', holder='', updated=lease_until
			WHERE id=? AND epoch=? AND state='claimed' AND lease_until<=?`, t.ID, t.Epoch, now)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			body := fmt.Sprintf("task %s lease lapsed: %s held it (attempt %d) and it is back in the queue: %s", t.ID, t.Holder, t.Attempts, t.Title)
			if _, err := s.insertMessage(tx, "courier", t.From, t.ID, body); err != nil {
				return nil, err
			}
			// Return the task as it is now: ready, but keep the old holder so the
			// caller can report who lapsed. Epoch is left untouched so the stale
			// token stays fenced.
			t.State, t.Updated = "ready", t.LeaseUntil
			out = append(out, *t)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if len(out) > 0 {
		s.signal()
	}
	return out, nil
}

// piRole: a recipient whose tasks pi-worker claims (pi, pi-second, pi-review, pi-docs).
func piRole(to string) bool { return to == "pi" || strings.HasPrefix(to, "pi-") }

func (s *Store) CreateTask(from, to, title, body string, lease time.Duration) (Task, error) {
	if strings.TrimSpace(title) == "" || to == "" || len(title) > 200 {
		return Task{}, apiErr(ErrBadRequest, "to and a title (max 200 chars) are required")
	}
	if err := checkCodex(to, title+"\n"+body); err != nil {
		return Task{}, err
	}
	if err := checkText(title + "\n" + body); err != nil {
		return Task{}, err
	}
	if piRole(to) {
		if _, err := pitask.ParseTaskBody(body); err != nil {
			return Task{}, apiErr(ErrBadRequest, "pi-worker cannot run this task, nothing queued: "+err.Error())
		}
	}
	lease = clampLease(lease)
	id := s.newID()
	now := s.readyStamp() // a task that turns ready after a backward clock step must still rise in Pending's cursor
	t := Task{ID: id, From: from, To: to, Title: title, Body: body, State: "ready", LeaseMS: lease.Milliseconds(), Created: now, Updated: now}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO tasks(id,sender,recipient,title,body,state,lease_ms,created,updated) VALUES(?,?,?,?,?,'ready',?,?,?)`,
		t.ID, from, to, title, body, t.LeaseMS, now, now)
	return t, err
}

type TaskFilter struct {
	Mine, FromMe bool
	State        string
}

func (s *Store) Tasks(agent string, f TaskFilter) ([]Task, error) {
	q := `SELECT ` + taskCols + ` FROM tasks WHERE 1=1`
	var args []any
	if f.Mine {
		q += ` AND (recipient=? OR holder=?)`
		args = append(args, agent, agent)
	}
	if f.FromMe {
		q += ` AND sender=?`
		args = append(args, agent)
	}
	// The state filter runs here, before the LIMIT, so an old ready task is not pushed out by 500 newer finished ones.
	// A lapsed claim counts as ready, the same rule scanTasks applies when it rewrites the state.
	switch f.State {
	case "":
	case "ready":
		q += ` AND (state='ready' OR (state='claimed' AND lease_until<=?))`
		args = append(args, s.nowMS())
	case "claimed":
		q += ` AND state='claimed' AND lease_until>?`
		args = append(args, s.nowMS())
	default:
		q += ` AND state=?`
		args = append(args, f.State)
	}
	rows, err := s.db.Query(q+` ORDER BY id DESC LIMIT 500`, args...)
	if err != nil {
		return nil, err
	}
	return s.scanTasks(rows)
}

func claimToken(salt string, t Task, agent, key string, epoch int64) string {
	return fmt.Sprintf("%d.%s", epoch, sha(strings.Join([]string{salt, t.ID, agent, key, strconv.FormatInt(epoch, 10)}, "|"))[:40])
}

func anyList(l []string) []any {
	out := make([]any, len(l))
	for i, v := range l {
		out[i] = v
	}
	return out
}

func inList(l []string, v string) bool {
	for _, x := range l {
		if x == v {
			return true
		}
	}
	return false
}

// Claim takes a task. Idempotent for the same agent and Key while the lease holds.
func (s *Store) Claim(agent string, r ClaimReq) (ClaimResult, error) {
	if r.Key == "" {
		r.Key = randHex(8)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowMS()

	// Retry of an earlier claim: same agent, same key, lease still valid -> same token.
	var rt Task
	var rEpoch int64
	err := s.db.QueryRow(`SELECT `+taskCols+` FROM tasks WHERE claim_key=? AND holder=? AND state='claimed' AND lease_until>?`, r.Key, agent, now).
		Scan(&rt.ID, &rt.From, &rt.To, &rt.Title, &rt.Body, &rt.State, &rt.Holder, &rEpoch, &rt.LeaseUntil, &rt.LeaseMS, &rt.Result, &rt.Attempts, &rt.Created, &rt.Updated)
	if err == nil {
		rt.Epoch = rEpoch
		return ClaimResult{Task: &rt, Token: claimToken(s.salt, rt, agent, r.Key, rEpoch)}, nil
	}

	if r.TaskID != "" {
		rows, err := s.db.Query(`SELECT `+taskCols+` FROM tasks WHERE id=?`, r.TaskID)
		if err != nil {
			return ClaimResult{}, err
		}
		ts, err := s.scanTasks(rows)
		if err != nil {
			return ClaimResult{}, err
		}
		if len(ts) == 0 {
			return ClaimResult{}, ErrNotFound
		}
		if len(r.From) > 0 && !inList(r.From, ts[0].From) {
			return ClaimResult{}, apiErr(ErrSender, fmt.Sprintf("task %s is from %s", ts[0].ID, ts[0].From))
		}
		return s.tryClaim(agent, ts[0], r.Key, r.Lease)
	}
	if !r.Next {
		return ClaimResult{}, apiErr(ErrBadRequest, "give a task id or next")
	}
	to := append([]string{agent}, r.Roles...)
	marks := strings.TrimSuffix(strings.Repeat("?,", len(to)), ",")
	args := []any{now}
	for _, a := range to {
		args = append(args, a)
	}
	waiting := `FROM tasks WHERE (state='ready' OR (state='claimed' AND lease_until<=?)) AND recipient IN (` + marks + `)`
	// The sender filter runs in SQL, before the LIMIT: 200 tasks from other senders must not hide a newer one that fits.
	candArgs := args
	if len(r.From) > 0 {
		from := strings.TrimSuffix(strings.Repeat("?,", len(r.From)), ",")
		waiting += ` AND sender IN (` + from + `)`
		candArgs = append(append([]any{}, args...), anyList(r.From)...)
	}
	rows, err := s.db.Query(`SELECT `+taskCols+` `+waiting+` ORDER BY id LIMIT 200`, candArgs...)
	if err != nil {
		return ClaimResult{}, err
	}
	ts, err := s.scanTasks(rows)
	if err != nil {
		return ClaimResult{}, err
	}
	// Skipped = waiting tasks the sender filter hid: those older than the one claimed, or all of them when none was.
	skipped := func(beforeID string) int {
		if len(r.From) == 0 {
			return 0
		}
		q := `SELECT COUNT(*) FROM tasks WHERE (state='ready' OR (state='claimed' AND lease_until<=?)) AND recipient IN (` + marks + `) AND sender NOT IN (` + strings.TrimSuffix(strings.Repeat("?,", len(r.From)), ",") + `)`
		a := append(append([]any{}, args...), anyList(r.From)...)
		if beforeID != "" {
			q += ` AND id<?`
			a = append(a, beforeID)
		}
		var n int
		_ = s.db.QueryRow(q, a...).Scan(&n)
		return n
	}
	res := ClaimResult{}
	for _, t := range ts {
		got, err := s.tryClaim(agent, t, r.Key, r.Lease)
		if err == nil {
			got.Skipped = skipped(t.ID)
			return got, nil
		}
		if !isCode(err, ErrTaskClaimed) {
			return ClaimResult{}, err
		}
	}
	res.Skipped = skipped("")
	return res, nil
}

func isCode(err error, base *APIError) bool {
	e, ok := err.(*APIError)
	return ok && e.Code == base.Code
}

// tryClaim is the conditional UPDATE: it wins only if the task is still ready (or its
// lease has lapsed) at the epoch we read. Caller holds s.mu.
// lease 0 means the task's own lease (what the CLI promises for --lease 0); an explicit one wins. Both are clamped.
func (s *Store) tryClaim(agent string, t Task, key string, lease time.Duration) (ClaimResult, error) {
	if lease <= 0 {
		lease = time.Duration(t.LeaseMS) * time.Millisecond
	}
	lease = clampLease(lease)
	now := s.nowMS()
	epoch := t.Epoch + 1
	token := claimToken(s.salt, t, agent, key, epoch)
	res, err := s.db.Exec(`UPDATE tasks SET state='claimed', holder=?, epoch=?, token_hash=?, lease_until=?, claim_lease_ms=?, attempts=attempts+1, claim_key=?, updated=?
		WHERE id=? AND epoch=? AND (state='ready' OR (state='claimed' AND lease_until<=?))`,
		agent, epoch, sha(token), now+lease.Milliseconds(), lease.Milliseconds(), key, now, t.ID, t.Epoch, now)
	if err != nil {
		return ClaimResult{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ClaimResult{}, ErrTaskClaimed
	}
	t.State, t.Holder, t.Epoch, t.LeaseUntil, t.Attempts, t.Updated = "claimed", agent, epoch, now+lease.Milliseconds(), t.Attempts+1, now
	return ClaimResult{Task: &t, Token: token}, nil
}

func tokenEpoch(token string) int64 {
	n, _, _ := strings.Cut(token, ".")
	e, _ := strconv.ParseInt(n, 10, 64)
	return e
}

var finishStates = map[string]string{"done": "done", "fail": "failed", "block": "blocked"}

// Finish applies renew|done|fail|block|release. Every one needs the claim token; the
// token carries its epoch, and the lease must still be running. Otherwise claim_lost
// and no row changes.
func (s *Store) Finish(agent, id, action, token, text string, lease time.Duration) (Task, error) {
	if err := checkText(text); err != nil {
		return Task{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowMS()
	var t Task
	var claimLease int64
	err := s.db.QueryRow(`SELECT id,sender,title,lease_ms,claim_lease_ms FROM tasks WHERE id=?`, id).Scan(&t.ID, &t.From, &t.Title, &t.LeaseMS, &claimLease)
	if err != nil {
		return Task{}, ErrNotFound
	}
	where := `WHERE id=? AND holder=? AND state='claimed' AND token_hash=? AND epoch=? AND lease_until>?`
	whereArgs := []any{id, agent, sha(token), tokenEpoch(token), now}
	tx, err := s.db.Begin()
	if err != nil {
		return Task{}, err
	}
	defer tx.Rollback()
	var res sql.Result
	switch action {
	case "renew":
		// A plain renew (no lease) pushes out by the lease this claim was made with (the task's own for a row from before
		// claim_lease_ms), and never moves the end earlier: MAX keeps a longer lease. An explicit lease is the holder's
		// choice and sets the end exactly.
		l := lease.Milliseconds()
		if lease <= 0 {
			l = claimLease
			if l <= 0 {
				l = t.LeaseMS
			}
		}
		l = min(max(l, MinLease.Milliseconds()), MaxLease.Milliseconds())
		end := "?"
		if lease <= 0 {
			end = "MAX(lease_until,?)"
		}
		res, err = tx.Exec(`UPDATE tasks SET lease_until=`+end+`, updated=? `+where, append([]any{now + l, now}, whereArgs...)...)
	case "release":
		res, err = tx.Exec(`UPDATE tasks SET state='ready', holder='', token_hash='', lease_until=0, updated=? `+where, append([]any{s.readyStamp()}, whereArgs...)...)
	case "done", "fail", "block":
		res, err = tx.Exec(`UPDATE tasks SET state=?, result=?, updated=? `+where, append([]any{finishStates[action], text, now}, whereArgs...)...)
	default:
		return Task{}, apiErr(ErrBadRequest, "unknown action "+action)
	}
	if err != nil {
		return Task{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// A retried done/fail/block (the answer was lost) finds the task already finished by this very claim, same
		// action and same text: that is success, with no second message. Anything else is still claim_lost.
		if want, ok := finishStates[action]; ok {
			rows, qerr := tx.Query(`SELECT `+taskCols+` FROM tasks WHERE id=? AND holder=? AND token_hash=? AND epoch=? AND state=? AND result=?`,
				id, agent, sha(token), tokenEpoch(token), want, text)
			if qerr != nil {
				return Task{}, qerr
			}
			if ts, serr := s.scanTasks(rows); serr == nil && len(ts) == 1 {
				return ts[0], nil
			}
		}
		return Task{}, ErrClaimLost
	}
	notify := false
	if _, ok := finishStates[action]; ok && t.From != agent {
		body := fmt.Sprintf("task %s %s: %s", id, finishStates[action], t.Title)
		if text != "" {
			body += "\n" + text
		}
		if _, err := s.insertMessage(tx, agent, t.From, id, body); err != nil {
			return Task{}, err
		}
		notify = true
	}
	if err := tx.Commit(); err != nil {
		return Task{}, err
	}
	if notify {
		s.signal()
	}
	rows, err := s.db.Query(`SELECT `+taskCols+` FROM tasks WHERE id=?`, id)
	if err != nil {
		return Task{}, err
	}
	ts, err := s.scanTasks(rows)
	if err != nil || len(ts) == 0 {
		return Task{}, err
	}
	return ts[0], nil
}

// Pending counts what waits for agent (unread messages plus ready tasks addressed by
// name) and returns the newest id among them, so the doorbell rings only for news.
func (s *Store) Pending(agent string) (int, string, error) {
	now := s.nowMS()
	var n1, n2 int
	var m1, m2 sql.NullString
	if err := s.db.QueryRow(`SELECT COUNT(*), MAX(id) FROM messages m WHERE (recipient=? OR recipient='all') AND sender<>?
		AND NOT EXISTS(SELECT 1 FROM reads r WHERE r.msg_id=m.id AND r.agent=?)`, agent, agent, agent).Scan(&n1, &m1); err != nil {
		return 0, "", err
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE recipient=? AND (state='ready' OR (state='claimed' AND lease_until<=?))`, agent, now).Scan(&n2); err != nil {
		return 0, "", err
	}
	if n2 > 0 {
		// A task's id never changes, but it can return to ready (lease lapse, release). Date each waiting task by when it
		// last became ready (updated, or lease_until for a claim that lapsed and is not swept yet), so a return is news and a
		// quiet tick is not. Same leading 11 hex digits of milliseconds as newID, so it compares with message ids.
		var at int64
		var id string
		var epoch int64
		if err := s.db.QueryRow(`SELECT CASE WHEN state='claimed' THEN lease_until ELSE updated END AS at, id, epoch FROM tasks
			WHERE recipient=? AND (state='ready' OR (state='claimed' AND lease_until<=?)) ORDER BY at DESC, id DESC, epoch DESC LIMIT 1`, agent, now).Scan(&at, &id, &epoch); errors.Is(err, sql.ErrNoRows) {
			n2 = 0 // claimed between the two reads
		} else if err != nil {
			return 0, "", err
		} else {
			m2.String = fmt.Sprintf("%011x.%s.%08x", at, id, epoch)
		}
	}
	return n1 + n2, max(m1.String, m2.String), nil
}

// Prune deletes records older than the cutoff. Tasks only once finished.
func (s *Store) Prune(before time.Time) (msgs, tasks int64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cut := before.UnixMilli()
	if _, err = s.db.Exec(`DELETE FROM reads WHERE msg_id IN (SELECT id FROM messages WHERE created<?)`, cut); err != nil {
		return
	}
	r1, err := s.db.Exec(`DELETE FROM messages WHERE created<?`, cut)
	if err != nil {
		return
	}
	r2, err := s.db.Exec(`DELETE FROM tasks WHERE updated<? AND state IN ('done','failed','blocked')`, cut)
	if err != nil {
		return
	}
	msgs, _ = r1.RowsAffected()
	tasks, _ = r2.RowsAffected()
	return
}

func ensureDir(path string) error { return os.MkdirAll(filepath.Dir(path), 0o700) }
