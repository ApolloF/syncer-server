package db

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
)

// Security events, appended to security.log so that restoring an older copy
// of the database cannot bring back a removed PC or user or an old password.
const (
	EventPCRemoved       = "pc-removed"
	EventUserRemoved     = "user-removed"
	EventPasswordChanged = "password-changed"
)

// SecurityEvent is one line of security.log. ID is the PC id for
// pc-removed and the user id for the others; At is unix seconds.
type SecurityEvent struct {
	At    int64  `json:"at"`
	Event string `json:"event"`
	ID    string `json:"id"`
}

func (e SecurityEvent) valid() bool {
	switch e.Event {
	case EventPCRemoved, EventUserRemoved, EventPasswordChanged:
		return e.ID != "" && e.At > 0
	}
	return false
}

// SecurityLog is the append-only, fsynced security.log.
//
// A change is appended here first and committed to the database second,
// with the same At (for a password change: users.pw_changed = At). A crash
// in between then errs on the safe side at the next start's replay.
type SecurityLog struct {
	path string
	mu   sync.Mutex
}

// NewSecurityLog names the log file; it is created at the first Append.
func NewSecurityLog(path string) *SecurityLog { return &SecurityLog{path: path} }

// Append writes ev as one line and fsyncs the file before it returns.
func (l *SecurityLog) Append(ev SecurityEvent) error {
	if !ev.valid() {
		return fmt.Errorf("security log: invalid event %+v", ev)
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.OpenFile(l.path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	// A line torn by a crash gets its own end, so this one starts clean.
	if fi, err := f.Stat(); err != nil {
		return err
	} else if fi.Size() > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, fi.Size()-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	return f.Sync()
}

// ReplaySecurityLog applies every event of the log at path to the database,
// in one transaction. It runs at every start and changes nothing on a
// database that already has them. A missing log is an empty one. The last
// line is skipped when a crash tore it (no newline); any other line that does
// not parse stops the start, since skipping it could bring access back.
func (d *DB) ReplaySecurityLog(ctx context.Context, path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	events, err := parseSecurityLog(data)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return d.Tx(ctx, func(tx *sql.Tx) error {
		for _, ev := range events {
			if err := applySecurityEvent(ctx, tx, ev); err != nil {
				return err
			}
		}
		return nil
	})
}

func parseSecurityLog(data []byte) ([]SecurityEvent, error) {
	if i := bytes.LastIndexByte(data, '\n'); i != len(data)-1 {
		data = data[:i+1] // torn last line
	}
	var events []SecurityEvent
	r := bufio.NewReader(bytes.NewReader(data))
	for n := 1; ; n++ {
		line, err := r.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return events, nil
		}
		if err != nil {
			return nil, err
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var ev SecurityEvent
		if err := json.Unmarshal(line, &ev); err != nil || !ev.valid() {
			return nil, fmt.Errorf("line %d is not a security event", n)
		}
		events = append(events, ev)
	}
}

func applySecurityEvent(ctx context.Context, tx *sql.Tx, ev SecurityEvent) error {
	var stmts []string
	switch ev.Event {
	case EventPCRemoved:
		stmts = []string{`UPDATE pcs SET removed = :at WHERE id = :id AND removed = 0`}
	case EventUserRemoved:
		stmts = []string{
			`DELETE FROM sessions WHERE user = :id`,
			`DELETE FROM invites WHERE user = :id`,
			`DELETE FROM pair_codes WHERE user = :id`,
			`UPDATE pcs SET removed = :at WHERE user = :id AND removed = 0`,
			`DELETE FROM users WHERE id = :id`,
		}
	case EventPasswordChanged:
		// Only a database older than the change: its sessions and open
		// invites go (an invite used after the copy must not work twice) and
		// the old password stops working until user reset-password sets a new one.
		stmts = []string{
			`DELETE FROM sessions WHERE user = :id AND EXISTS (SELECT 1 FROM users WHERE id = :id AND pw_changed < :at)`,
			`DELETE FROM invites WHERE user = :id AND EXISTS (SELECT 1 FROM users WHERE id = :id AND pw_changed < :at)`,
			`UPDATE users SET pw_hash = '', pw_changed = :at WHERE id = :id AND pw_changed < :at`,
		}
	}
	for _, s := range stmts {
		if _, err := tx.ExecContext(ctx, s, sql.Named("id", ev.ID), sql.Named("at", ev.At)); err != nil {
			return err
		}
	}
	return nil
}
