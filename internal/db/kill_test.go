package db

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/ApolloF/syncer-server/internal/blobstore"
)

// A commit writes the manifest, then commits its rows. These tests kill a
// child process (this test binary, running TestKillChild) at the points
// between, then check that a fresh open of the data folder passes verify.

const killEnv = "SYNCER_DB_KILL" // "<point>:<dir>"

const (
	killBeforeCommit = "before-commit" // manifest on disk, transaction not committed
	killAfterCommit  = "after-commit"  // manifest and rows on disk
)

func TestKillChild(t *testing.T) {
	spec := os.Getenv(killEnv)
	if spec == "" {
		t.Skip("only runs as the child of TestKillDuringCommit")
	}
	point, dir, _ := strings.Cut(spec, ":")
	f := newFixture(t, dir)
	f.putBlobs(t, saveFiles)
	if point == killBeforeCommit {
		f.db.beforeCommit = killSelf
	}
	err := f.commit(t, sid, saveFiles)
	if point == killAfterCommit && err == nil {
		killSelf()
	}
	t.Fatalf("the commit returned (%v) instead of being killed at %s", err, point)
}

func killSelf() {
	p, _ := os.FindProcess(os.Getpid())
	_ = p.Kill()
	select {}
}

func TestKillDuringCommit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		point string
		rows  int
	}{
		{killBeforeCommit, 0},
		{killAfterCommit, 1},
	} {
		t.Run(tc.point, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run=^TestKillChild$", "-test.count=1")
			cmd.Env = append(os.Environ(), killEnv+"="+tc.point+":"+dir)
			out, err := cmd.CombinedOutput()
			if err == nil || cmd.ProcessState.ExitCode() != -1 {
				t.Fatalf("child was not killed (err %v):\n%s", err, out)
			}

			f := newFixture(t, dir)
			if _, err := f.store.ReadManifest("u1", blobstore.GameKey("stardew"), sid); err != nil {
				t.Fatalf("the manifest was written before the kill: %v", err)
			}
			if n := count(t, f.db, `SELECT count(*) FROM snapshots`); n != tc.rows {
				t.Fatalf("%d snapshot rows, want %d", n, tc.rows)
			}
			for _, table := range []string{"heads", "games"} {
				if n := count(t, f.db, `SELECT count(*) FROM `+table); n != tc.rows {
					t.Fatalf("%d %s rows, want %d", n, table, tc.rows)
				}
			}
			if p := verify(t, f); len(p) != 0 {
				t.Fatalf("verify: %v", p)
			}
			// The cut-short commit can be made again; its manifest id is new.
			if tc.point == killBeforeCommit {
				if err := f.commit(t, "20261128T100001Z-00000002", saveFiles); err != nil {
					t.Fatal(err)
				}
				if p := verify(t, f); len(p) != 0 {
					t.Fatalf("verify after retry: %v", p)
				}
			}
		})
	}
}
