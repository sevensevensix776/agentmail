package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/sevensevensix776/agentmail/internal/gokit/httpx"
)

// Client talks to the server. Every call has a timeout (httpx).
type Client struct {
	base, token string
	hc          *http.Client
	slice       time.Duration // one long-poll slice (server caps at 25 s)
}

func NewClient(base, token string) *Client {
	return &Client{base: base, token: token, hc: httpx.New(45 * time.Second), slice: 25 * time.Second}
}

// do sends a request and decodes the JSON answer. A non-2xx answer becomes *APIError.
// A transport failure or 5xx is returned as *transientError so callers can retry.
func (c *Client) do(method, path string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, &transientError{err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil { // cut off halfway: the work may be done, the answer is not usable
		return resp.StatusCode, &transientError{err}
	}
	if resp.StatusCode >= 500 {
		return resp.StatusCode, &transientError{fmt.Errorf("server %d: %s", resp.StatusCode, bytes.TrimSpace(data))}
	}
	if resp.StatusCode >= 300 {
		var e struct{ Error *APIError }
		if json.Unmarshal(data, &e) == nil && e.Error != nil {
			e.Error.Status = resp.StatusCode
			return resp.StatusCode, e.Error
		}
		return resp.StatusCode, fmt.Errorf("server %d: %s", resp.StatusCode, bytes.TrimSpace(data))
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

type transientError struct{ err error }

func (e *transientError) Error() string { return e.err.Error() }
func (e *transientError) Unwrap() error { return e.err }

func (c *Client) Send(to, re, body string) (Message, error) {
	var m Message
	_, err := c.do("POST", "/v1/messages", map[string]string{"to": to, "re": re, "body": body}, &m)
	return m, err
}

func (c *Client) Inbox(all bool) ([]Message, error) {
	var out struct{ Messages []Message }
	p := "/v1/inbox?ack=client"
	if all {
		p += "&all=1"
	}
	if _, err := c.do("GET", p, nil, &out); err != nil {
		return nil, err
	}
	c.ack(out.Messages...)
	return out.Messages, nil
}

// ack tells the server which messages this client decoded; only then does it mark them read. A failed ack is not
// an error: the mail simply shows again next time (never lost). An old server marks on GET and has no ack route.
func (c *Client) ack(ms ...Message) {
	if len(ms) == 0 {
		return
	}
	ids := make([]string, len(ms))
	for i, m := range ms {
		ids[i] = m.ID
	}
	var err error
	for try := 0; try < 3; try++ {
		_, err = c.do("POST", "/v1/inbox/ack", map[string]any{"ids": ids}, nil)
		var tr *transientError
		if !errors.As(err, &tr) {
			break
		}
		time.Sleep(time.Duration(try+1) * 200 * time.Millisecond)
	}
	var ae *APIError
	if err != nil && !(errors.As(err, &ae) && ae.Status == 404) {
		log.Printf("WARN agentmail ack of %d message(s) failed, they will show again: %v", len(ids), err)
	}
}

func (c *Client) Message(id string) (Message, error) {
	var m Message
	if _, err := c.do("GET", "/v1/messages/"+url.PathEscape(id)+"?ack=client", nil, &m); err != nil {
		return m, err
	}
	c.ack(m)
	return m, nil
}

func (c *Client) Thread(id string) ([]Message, error) {
	var out struct{ Messages []Message }
	_, err := c.do("GET", "/v1/threads/"+url.PathEscape(id), nil, &out)
	return out.Messages, err
}

// Wait returns the first reply to `re` after the cursor. It asks for the backlog
// first (the server checks before it waits), then long-polls in slices. Transient
// errors (connection refused, 5xx) are retried with backoff until the deadline.
// On timeout it returns ErrWaitTimeout.
func (c *Client) Wait(re, after string, total time.Duration) (*Message, error) {
	deadline := time.Now().Add(total)
	backoff := time.Second
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return nil, ErrWaitTimeout
		}
		slice := min(c.slice, left)
		var m Message
		q := url.Values{"re": {re}, "after": {after}, "ack": {"client"}, "timeout": {strconv.Itoa(int(slice.Round(time.Second) / time.Second))}}
		if slice < time.Second {
			q.Set("timeout", "0") // sub-second budget: just look
		}
		status, err := c.do("GET", "/v1/wait?"+q.Encode(), nil, &m)
		var tr *transientError
		switch {
		case err == nil && status == 200:
			c.ack(m)
			return &m, nil
		case err == nil: // 204: slice ended with no reply
			if slice < time.Second {
				time.Sleep(slice)
			}
		case errors.As(err, &tr):
			time.Sleep(min(backoff, max(time.Until(deadline), 0)))
			backoff = min(backoff*2, 10*time.Second)
		default:
			return nil, err
		}
	}
}

func (c *Client) CreateTask(to, title, body string, lease time.Duration) (Task, error) {
	var t Task
	_, err := c.do("POST", "/v1/tasks", map[string]any{"to": to, "title": title, "body": body, "lease": lease}, &t)
	return t, err
}

func (c *Client) Tasks(mine, fromMe bool, state string) ([]Task, error) {
	var out struct{ Tasks []Task }
	q := url.Values{"state": {state}}
	if mine {
		q.Set("mine", "1")
	}
	if fromMe {
		q.Set("from_me", "1")
	}
	_, err := c.do("GET", "/v1/tasks?"+q.Encode(), nil, &out)
	return out.Tasks, err
}

func (c *Client) Claim(r ClaimReq) (ClaimResult, error) {
	var res ClaimResult
	// A retried POST carries the same key, so a lost answer cannot strand a claim.
	var err error
	for try := 0; try < 3; try++ {
		_, err = c.do("POST", "/v1/tasks/claim", r, &res)
		var tr *transientError
		if !errors.As(err, &tr) {
			break
		}
		time.Sleep(time.Duration(try+1) * time.Second)
	}
	return res, err
}

// Finish retries a transient failure (the server may have done the work and lost the answer). That is safe for
// done, fail, block (the store answers a repeat with the finished task) and renew; not for release, whose repeat
// would come back claim_lost although the first one worked.
func (c *Client) Finish(id, action, token, text string, lease time.Duration) (Task, error) {
	var t Task
	var err error
	tries := 3
	if action == "release" {
		tries = 1
	}
	for try := 0; try < tries; try++ {
		_, err = c.do("POST", "/v1/tasks/"+url.PathEscape(id)+"/"+action, map[string]any{"token": token, "text": text, "lease": lease}, &t)
		var tr *transientError
		if !errors.As(err, &tr) {
			break
		}
		if try < tries-1 {
			time.Sleep(time.Duration(try+1) * time.Second)
		}
	}
	return t, err
}

func (c *Client) Log(agent string, since time.Time) ([]LogEntry, error) {
	var out struct{ Log []LogEntry }
	q := url.Values{"agent": {agent}, "since": {strconv.FormatInt(since.UnixMilli(), 10)}}
	_, err := c.do("GET", "/v1/log?"+q.Encode(), nil, &out)
	return out.Log, err
}

func (c *Client) Whoami() (string, error) {
	var out struct{ Agent string }
	_, err := c.do("GET", "/v1/whoami", nil, &out)
	return out.Agent, err
}

func (c *Client) Ring(agent string) (rang bool, why string, failed bool, err error) {
	var out struct {
		Rang   bool
		Why    string
		Failed bool // the ring could not be attempted or carried out (an old server omits it: false)
	}
	_, err = c.do("POST", "/v1/ring", map[string]string{"agent": agent}, &out)
	return out.Rang, out.Why, out.Failed, err
}

func (c *Client) DoorbellOff(agent string, off bool) error {
	_, err := c.do("POST", "/v1/doorbell", map[string]any{"agent": agent, "off": off}, nil)
	return err
}

func (c *Client) Prune(days int) (map[string]int64, error) {
	out := map[string]int64{}
	_, err := c.do("POST", "/v1/prune", map[string]int{"days": days}, &out)
	return out, err
}
