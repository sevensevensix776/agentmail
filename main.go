package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	err := run(os.Args[1:], os.Stdout, os.Stderr)
	if err == nil {
		return
	}
	var ee exitErr
	if errors.As(err, &ee) {
		if ee.msg != "" {
			fmt.Fprintln(os.Stderr, ee.msg)
		}
		os.Exit(ee.code)
	}
	fmt.Fprintln(os.Stderr, "agentmail:", err)
	os.Exit(1)
}

func cmdAdmin(args []string, out io.Writer) error {
	if len(args) < 2 || args[0] != "add-agent" {
		return errors.New("usage: agentmail admin add-agent <name> [--write-token]")
	}
	fs := newFlags("add-agent")
	write := fs.Bool("write-token", false, "also write the token to ~/.config/agentmail/tokens/<name> (0600)")
	pos, err := parseMixed(fs, args[1:])
	if err != nil || len(pos) != 1 {
		return errors.New("usage: agentmail admin add-agent <name> [--write-token]")
	}
	tok, err := NewAgents(filepath.Join(configDir(), "agents.json")).Add(pos[0])
	if err != nil {
		return err
	}
	if *write {
		p := filepath.Join(configDir(), "tokens", pos[0])
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		if err := atomicWrite(p, tok+"\n"); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "token written to %s\n", p)
	}
	fmt.Fprintln(out, tok)
	return nil
}

func cmdServe(args []string) error {
	fs := newFlags("serve")
	listen := fs.String("listen", "", "comma list of host:port (default 127.0.0.1:8792)")
	if _, err := parseMixed(fs, args); err != nil {
		return err
	}
	addrs := splitList(*listen)
	if len(addrs) == 0 {
		addrs = []string{"127.0.0.1:8792"}
	}
	clk := realClock{}
	if err := ensureDir(dbPath()); err != nil {
		return err
	}
	store, err := OpenStore(dbPath(), clk)
	if err != nil {
		return err
	}
	bell, err := LoadDoorbell(filepath.Join(configDir(), "doorbell.json"), execRex{}, store, clk, log.Printf)
	if err != nil {
		return err
	}
	srv := &Server{Store: store, Agents: NewAgents(filepath.Join(configDir(), "agents.json")), Bell: bell}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var servers []*http.Server
	for _, a := range addrs {
		ln, err := net.Listen("tcp", a)
		if err != nil {
			return fmt.Errorf("listen %s: %w", a, err)
		}
		hs := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
		servers = append(servers, hs)
		log.Printf("SERVE listening on %s (db %s)", a, dbPath())
		go func() {
			if err := hs.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
				log.Printf("ERROR serve %s: %v", a, err)
			}
		}()
	}
	go func() { // doorbell retries every 30 s; prune once a day
		tick, day := time.NewTicker(30*time.Second), time.NewTicker(24*time.Hour)
		for {
			select {
			case <-tick.C:
				lapsed, err := store.SweepLapsed()
				if err != nil {
					log.Printf("ERROR sweep: %v", err)
					bell.Tick()
					continue
				}
				for _, t := range lapsed {
					log.Printf("LAPSE task=%s holder=%s sender=%s", t.ID, t.Holder, t.From)
					if bell != nil {
						bell.Check(t.From, false)
					}
				}
				bell.Tick()
			case <-day.C:
				m, t, err := store.Prune(time.Now().AddDate(0, 0, -90))
				log.Printf("PRUNE messages=%d tasks=%d err=%v", m, t, err)
			case <-ctx.Done():
				return
			}
		}
	}()
	<-ctx.Done()
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, hs := range servers {
		if err := hs.Shutdown(sctx); err != nil {
			log.Printf("ERROR shutdown: %v", err)
		}
	}
	return store.Close()
}
