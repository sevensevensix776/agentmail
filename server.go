package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Server is the HTTP JSON API. Every route except /healthz needs a bearer token; the
// authenticated name is the sender. A client never sets `from`.
type Server struct {
	Store  *Store
	Agents *Agents
	Bell   *Doorbell // nil = no doorbell
}

type ctxKey struct{}

func who(r *http.Request) string { return r.Context().Value(ctxKey{}).(string) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("ERROR writeJSON: %v", err)
	}
}

func writeErr(w http.ResponseWriter, err error) {
	var ae *APIError
	if !errors.As(err, &ae) {
		log.Printf("ERROR internal: %v", err)
		ae = &APIError{Status: 500, Code: "internal", Msg: "internal error"}
	}
	writeJSON(w, ae.Status, map[string]*APIError{"error": ae})
}

func decode(r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(nil, r.Body, MaxBody+4096)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		return apiErr(ErrBadRequest, "bad JSON: "+err.Error())
	}
	return nil
}

func (s *Server) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		name, found := s.Agents.Auth(tok)
		if !ok || !found {
			writeJSON(w, 401, map[string]*APIError{"error": {Status: 401, Code: "unauthorized", Msg: "missing or unknown token"}})
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, name)))
	}
}

// clientAcks: the caller marks mail read itself, with POST /v1/inbox/ack, after it has decoded the answer.
func clientAcks(r *http.Request) bool { return r.URL.Query().Get("ack") == "client" }

// poke rings the recipient's doorbell soon after something arrives for them.
func (s *Server) poke(to string) {
	if s.Bell == nil {
		return
	}
	go func() {
		if to == "all" {
			s.Bell.Tick()
			return
		}
		s.Bell.Check(to, false)
	}()
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]bool{"ok": true}) })

	mux.HandleFunc("GET /v1/whoami", s.auth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"agent": who(r)})
	}))

	mux.HandleFunc("POST /v1/messages", s.auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ To, Re, Body string }
		if err := decode(r, &in); err != nil {
			writeErr(w, err)
			return
		}
		if in.To != "all" && !s.Agents.Has(in.To) {
			writeErr(w, apiErr(ErrBadRequest, "unknown agent "+strconv.Quote(in.To)))
			return
		}
		m, err := s.Store.SendMessage(who(r), in.To, in.Re, in.Body)
		if err != nil {
			writeErr(w, err)
			return
		}
		s.poke(in.To)
		writeJSON(w, 200, m)
	}))

	mux.HandleFunc("GET /v1/inbox", s.auth(func(w http.ResponseWriter, r *http.Request) {
		// ack=client: the reader acknowledges what it decoded (POST /v1/inbox/ack). Without it (an old client) the
		// read mark is set here, as before, so an old reader keeps working.
		ms, err := s.Store.inbox(who(r), r.URL.Query().Get("all") == "1", !clientAcks(r))
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"messages": ms})
	}))

	mux.HandleFunc("POST /v1/inbox/ack", s.auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ IDs []string }
		if err := decode(r, &in); err != nil {
			writeErr(w, err)
			return
		}
		if err := s.Store.Ack(who(r), in.IDs); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	}))

	mux.HandleFunc("GET /v1/messages/{id}", s.auth(func(w http.ResponseWriter, r *http.Request) {
		m, err := s.Store.message(who(r), r.PathValue("id"), !clientAcks(r))
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 200, m)
	}))

	mux.HandleFunc("GET /v1/threads/{id}", s.auth(func(w http.ResponseWriter, r *http.Request) {
		ms, err := s.Store.Thread(who(r), r.PathValue("id"))
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"messages": ms})
	}))

	// Long-poll: look first (backlog), then wait for a new message, up to `timeout` s (max 25).
	mux.HandleFunc("GET /v1/wait", s.auth(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		re, after := q.Get("re"), q.Get("after")
		if re == "" {
			writeErr(w, apiErr(ErrBadRequest, "re is required"))
			return
		}
		secs, _ := strconv.Atoi(q.Get("timeout"))
		deadline := time.NewTimer(time.Duration(min(max(secs, 0), 25)) * time.Second)
		defer deadline.Stop()
		for {
			ch := s.Store.Changed() // grab before looking, so nothing lands in the gap
			m, err := s.Store.FindReply(who(r), re, after, !clientAcks(r))
			if err != nil {
				writeErr(w, err)
				return
			}
			if m != nil {
				writeJSON(w, 200, m)
				return
			}
			select {
			case <-ch:
			case <-deadline.C:
				w.WriteHeader(http.StatusNoContent)
				return
			case <-r.Context().Done():
				return
			}
		}
	}))

	mux.HandleFunc("POST /v1/tasks", s.auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			To, Title, Body string
			Lease           time.Duration
		}
		if err := decode(r, &in); err != nil {
			writeErr(w, err)
			return
		}
		t, err := s.Store.CreateTask(who(r), in.To, in.Title, in.Body, in.Lease)
		if err != nil {
			writeErr(w, err)
			return
		}
		s.poke(in.To)
		writeJSON(w, 200, t)
	}))

	mux.HandleFunc("GET /v1/tasks", s.auth(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		ts, err := s.Store.Tasks(who(r), TaskFilter{Mine: q.Get("mine") == "1", FromMe: q.Get("from_me") == "1", State: q.Get("state")})
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"tasks": ts})
	}))

	mux.HandleFunc("POST /v1/tasks/claim", s.auth(func(w http.ResponseWriter, r *http.Request) {
		var in ClaimReq
		if err := decode(r, &in); err != nil {
			writeErr(w, err)
			return
		}
		res, err := s.Store.Claim(who(r), in)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 200, res)
	}))

	mux.HandleFunc("POST /v1/tasks/{id}/{action}", s.auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Token, Text string
			Lease       time.Duration
		}
		if err := decode(r, &in); err != nil {
			writeErr(w, err)
			return
		}
		t, err := s.Store.Finish(who(r), r.PathValue("id"), r.PathValue("action"), in.Token, in.Text, in.Lease)
		if err != nil {
			writeErr(w, err)
			return
		}
		if t.State == "done" || t.State == "failed" || t.State == "blocked" {
			s.poke(t.From)
		} else if t.State == "ready" { // release: the task is waiting for someone again
			s.poke(t.To)
		}
		writeJSON(w, 200, t)
	}))

	mux.HandleFunc("GET /v1/log", s.auth(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		since, _ := strconv.ParseInt(q.Get("since"), 10, 64)
		l, err := s.Store.Log(q.Get("agent"), since)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"log": l})
	}))

	mux.HandleFunc("POST /v1/ring", s.auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Agent string }
		if err := decode(r, &in); err != nil || s.Bell == nil {
			writeErr(w, apiErr(ErrBadRequest, "agent required, doorbell enabled"))
			return
		}
		if !s.Agents.Has(in.Agent) {
			writeErr(w, apiErr(ErrBadRequest, "unknown agent "+strconv.Quote(in.Agent)))
			return
		}
		rang, why, failed := s.Bell.Ring(in.Agent, true)
		writeJSON(w, 200, map[string]any{"rang": rang, "why": why, "failed": failed})
	}))

	mux.HandleFunc("POST /v1/doorbell", s.auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Agent string
			Off   bool
		}
		if err := decode(r, &in); err != nil || s.Bell == nil {
			writeErr(w, apiErr(ErrBadRequest, "agent required, doorbell enabled"))
			return
		}
		if err := s.Bell.SetOff(in.Agent, in.Off); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	}))

	mux.HandleFunc("POST /v1/prune", s.auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Days int }
		if err := decode(r, &in); err != nil {
			writeErr(w, err)
			return
		}
		if in.Days <= 0 {
			in.Days = 90
		}
		m, t, err := s.Store.Prune(s.Store.clk.Now().AddDate(0, 0, -in.Days))
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]int64{"messages": m, "tasks": t})
	}))
	return mux
}
