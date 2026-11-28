package db

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func seedUsers(t *testing.T, d *DB) {
	t.Helper()
	for _, q := range []string{
		`INSERT INTO users (id, name, pw_hash, role, quota_bytes, created, pw_changed) VALUES
			('u1', 'florian', 'h1', 'admin', 1, 1, 1), ('u2', 'sam', 'h2', 'user', 1, 1, 1), ('u3', 'kim', 'h3', 'user', 1, 1, 1)`,
		`INSERT INTO sessions (hash, user, csrf, created, seen) VALUES ('s1', 'u1', 'c', 1, 1), ('s2', 'u2', 'c', 1, 1), ('s3', 'u3', 'c', 1, 1)`,
		`INSERT INTO pcs (id, user, name, token_hash, created) VALUES ('p1', 'u1', 'desk', 't1', 1), ('p2', 'u1', 'laptop', 't2', 1), ('p3', 'u2', 'pc', 't3', 1)`,
		`INSERT INTO invites (hash, user, expires) VALUES ('i2', 'u2', 99), ('i3', 'u3', 99)`,
		`INSERT INTO pair_codes (hash, user, expires) VALUES ('c2', 'u2', 99)`,
	} {
		mustExec(t, d, q)
	}
}

// The live database gets the changes after the log, as the callers do; the
// copy taken before them gets them only from the replay.
func TestSecurityLogReplayedOntoOlderCopy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	live := openDB(t, filepath.Join(dir, "syncer-server.db"))
	seedUsers(t, live)
	old, _, err := live.Backup(ctx, filepath.Join(dir, "db-backups"), time.Date(2026, 11, 27, 3, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}

	log := NewSecurityLog(filepath.Join(dir, "security.log"))
	const at = 1_800_000_000
	for _, ev := range []SecurityEvent{
		{At: at, Event: EventPCRemoved, ID: "p1"},
		{At: at, Event: EventUserRemoved, ID: "u2"},
		{At: at, Event: EventPasswordChanged, ID: "u3"},
	} {
		if err := log.Append(ev); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(t, live, `UPDATE pcs SET removed = ? WHERE id = 'p1'`, at)
	mustExec(t, live, `DELETE FROM users WHERE id = 'u2'`)
	mustExec(t, live, `UPDATE pcs SET removed = ? WHERE user = 'u2'`, at)
	mustExec(t, live, `DELETE FROM sessions WHERE user IN ('u2', 'u3')`)
	mustExec(t, live, `UPDATE users SET pw_hash = 'new', pw_changed = ? WHERE id = 'u3'`, at)
	mustExec(t, live, `INSERT INTO sessions (hash, user, csrf, created, seen) VALUES ('s3b', 'u3', 'c', ?, ?)`, at, at)

	// Every start replays: the live database already has it all.
	for range 2 {
		if err := live.ReplaySecurityLog(ctx, log.path); err != nil {
			t.Fatal(err)
		}
	}
	var hash string
	_ = live.QueryRowContext(ctx, `SELECT pw_hash FROM users WHERE id = 'u3'`).Scan(&hash)
	if hash != "new" || count(t, live, `SELECT count(*) FROM sessions WHERE user = 'u3'`) != 1 {
		t.Fatal("replay changed the live database")
	}

	c := openDB(t, old)
	if n := count(t, c, `SELECT count(*) FROM pcs WHERE removed = 0`); n != 3 {
		t.Fatalf("before the replay the copy should have all 3 PCs active, has %d", n)
	}
	for range 2 {
		if err := c.ReplaySecurityLog(ctx, log.path); err != nil {
			t.Fatal(err)
		}
	}
	for q, want := range map[string]int{
		`SELECT count(*) FROM pcs WHERE id = 'p1' AND removed = 1800000000`: 1,
		`SELECT count(*) FROM pcs WHERE id = 'p2' AND removed = 0`:          1,
		`SELECT count(*) FROM pcs WHERE id = 'p3' AND removed > 0`:          1,
		`SELECT count(*) FROM users WHERE id = 'u2'`:                        0,
		`SELECT count(*) FROM sessions WHERE user = 'u2'`:                   0,
		`SELECT count(*) FROM invites WHERE user = 'u2'`:                    0,
		`SELECT count(*) FROM pair_codes WHERE user = 'u2'`:                 0,
		`SELECT count(*) FROM users WHERE id = 'u3' AND pw_hash = ''`:       1,
		`SELECT count(*) FROM sessions WHERE user = 'u3'`:                   0,
		`SELECT count(*) FROM invites WHERE user = 'u3'`:                    0,
		`SELECT count(*) FROM users WHERE id = 'u1' AND pw_hash = 'h1'`:     1,
		`SELECT count(*) FROM sessions WHERE user = 'u1'`:                   1,
	} {
		if got := count(t, c, q); got != want {
			t.Errorf("%s = %d, want %d", q, got, want)
		}
	}
}

func TestSecurityLogTornLine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d := openDB(t, filepath.Join(dir, "x.db"))
	seedUsers(t, d)
	path := filepath.Join(dir, "security.log")
	torn := `{"at":5,"event":"pc-removed","id":"p1"}` + "\n" + `{"at":6,"event":"pc-rem`
	if err := os.WriteFile(path, []byte(torn), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.ReplaySecurityLog(ctx, path); err != nil {
		t.Fatal(err)
	}
	if count(t, d, `SELECT count(*) FROM pcs WHERE removed > 0`) != 1 {
		t.Fatal("the whole line before the torn one was not replayed")
	}
	// The next append starts on a line of its own.
	if err := NewSecurityLog(path).Append(SecurityEvent{At: 7, Event: EventPCRemoved, ID: "p2"}); err != nil {
		t.Fatal(err)
	}
	if err := d.ReplaySecurityLog(ctx, path); err == nil || !strings.Contains(err.Error(), "line 2") {
		// the torn line is now a whole bad line in the middle
		t.Fatalf("want an error naming line 2, got %v", err)
	}
	b, _ := os.ReadFile(path)
	if !strings.HasSuffix(string(b), "\n"+`{"at":7,"event":"pc-removed","id":"p2"}`+"\n") {
		t.Fatalf("log is %q", b)
	}
}

func TestSecurityLogRefusesBadInput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d := openDB(t, filepath.Join(dir, "x.db"))
	if err := d.ReplaySecurityLog(ctx, filepath.Join(dir, "missing.log")); err != nil {
		t.Fatalf("a missing log is an empty one: %v", err)
	}
	log := NewSecurityLog(filepath.Join(dir, "security.log"))
	for _, ev := range []SecurityEvent{{At: 1, Event: "pc-added", ID: "p"}, {At: 1, Event: EventPCRemoved}, {Event: EventPCRemoved, ID: "p"}} {
		if err := log.Append(ev); err == nil {
			t.Errorf("appended %+v", ev)
		}
	}
	p := filepath.Join(dir, "bad.log")
	_ = os.WriteFile(p, []byte(`{"at":1,"event":"pc-added","id":"p"}`+"\n"), 0o600)
	if err := d.ReplaySecurityLog(ctx, p); err == nil {
		t.Fatal("replayed an unknown event")
	}
	if fi, err := os.Stat(log.path); err == nil {
		t.Fatalf("invalid events created the log (%d bytes)", fi.Size())
	}
}
