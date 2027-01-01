// Package sqlitex opens SQLite the same way in every tool: WAL, NORMAL sync,
// a 5 s busy wait, optional foreign keys, and a pool size you choose.
//
// It imports no driver. The caller imports one (modernc.org/sqlite registers
// "sqlite"; github.com/mattn/go-sqlite3 registers "sqlite3") and passes the
// name. The two drivers spell pragmas differently; DSN hides that.
package sqlitex

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Options tune Open. The zero value is a read-write pool of one connection
// with WAL, synchronous=NORMAL and busy_timeout=5000.
type Options struct {
	ReadOnly     bool  // open mode=ro; the file must exist
	ForeignKeys  bool  // PRAGMA foreign_keys=ON
	SyncFull     bool  // synchronous=FULL instead of NORMAL: no lost commit on power loss, for ledgers
	MaxOpenConns int   // 0 means 1: one writer avoids "database is locked" between pool conns
	HeapLimit    int64 // bytes; PRAGMA hard_heap_limit, so a runaway query fails instead of eating RAM (driver "sqlite" only)
}

const busyMillis = 5000

// DSN builds the connection string for driver ("sqlite" or "sqlite3") and path.
// ":memory:" and "file:" paths pass through with pragmas appended; WAL is
// skipped for memory because it has no meaning there.
func DSN(driver, path string, o Options) (string, error) {
	mem := path == ":memory:" || strings.Contains(path, "mode=memory")
	base := path
	if !strings.HasPrefix(base, "file:") {
		base = "file:" + base
	}
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	sync := "NORMAL"
	if o.SyncFull {
		sync = "FULL"
	}
	q := url.Values{}
	switch driver {
	case "sqlite":
		q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyMillis))
		if !mem && !o.ReadOnly { // a read-only open cannot switch the journal mode: it fails on a non-WAL file
			q.Add("_pragma", "journal_mode(WAL)")
		}
		q.Add("_pragma", "synchronous("+sync+")")
		if o.ForeignKeys {
			q.Add("_pragma", "foreign_keys(1)")
		}
		if o.HeapLimit > 0 {
			q.Add("_pragma", fmt.Sprintf("hard_heap_limit(%d)", o.HeapLimit))
		}
	case "sqlite3":
		if o.HeapLimit > 0 {
			return "", fmt.Errorf("sqlitex: HeapLimit needs driver sqlite (modernc); mattn sqlite3 has no DSN pragma for it")
		}
		q.Add("_busy_timeout", fmt.Sprint(busyMillis))
		if !mem && !o.ReadOnly {
			q.Add("_journal_mode", "WAL")
		}
		q.Add("_synchronous", sync)
		if o.ForeignKeys {
			q.Add("_foreign_keys", "1")
		}
	default:
		return "", fmt.Errorf("sqlitex: unknown driver %q (want sqlite or sqlite3)", driver)
	}
	if o.ReadOnly {
		q.Add("mode", "ro")
	}
	return base + sep + q.Encode(), nil
}

// Open creates the parent directory (private, 0700) for a plain file path,
// opens the database, and pings it so a bad path or a locked file fails here,
// not on the first query.
func Open(driver, path string, o Options) (*sql.DB, error) {
	if path == "" {
		return nil, fmt.Errorf("sqlitex: empty database path")
	}
	plain := path != ":memory:" && !strings.HasPrefix(path, "file:")
	if plain && !o.ReadOnly {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
	}
	dsn, err := DSN(driver, path, o)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, err
	}
	n := o.MaxOpenConns
	if n <= 0 {
		n = 1
	}
	db.SetMaxOpenConns(n)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}
