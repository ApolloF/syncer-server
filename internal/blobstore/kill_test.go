package blobstore

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The kill-point tests run a write in a child process (this test binary,
// running TestKillChild) that kills itself with SIGKILL at a hook point, then
// check what a fresh Open finds.

const killEnv = "SYNCER_BLOBSTORE_KILL" // "<op>:<point>:<dir>"

var killData = []byte("Saves/Farm_1 contents")

func TestKillChild(t *testing.T) {
	spec := os.Getenv(killEnv)
	if spec == "" {
		t.Skip("only runs as the child of TestKillDuringWrite")
	}
	op, rest, _ := strings.Cut(spec, ":")
	point, dir, _ := strings.Cut(rest, ":")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.hook = func(p string) {
		if p == point {
			killSelf()
		}
	}
	switch op {
	case "blob":
		_, err = s.Put(user, hashOf(killData), int64(len(killData)), bytes.NewReader(killData))
	case "manifest":
		err = s.WriteManifest(user, GameKey("g"), killSnapshotID, []byte(`{"format":1}`))
	}
	t.Fatalf("the write returned (%v) instead of being killed at %s", err, point)
}

const killSnapshotID = "20261128T030000Z-0badf00d"

func killSelf() {
	p, _ := os.FindProcess(os.Getpid())
	_ = p.Kill()
	select {} // the kill lands before anything else runs
}

func runKilledChild(t *testing.T, env string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestKillChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), env)
	out, err := cmd.CombinedOutput()
	if err == nil || cmd.ProcessState.ExitCode() != -1 {
		t.Fatalf("child was not killed (err %v):\n%s", err, out)
	}
}

func TestKillDuringWrite(t *testing.T) {
	for _, tc := range []struct {
		op, point string
		visible   bool
	}{
		{"blob", HookTempWritten, false},
		{"blob", HookRenamed, true},
		{"manifest", HookTempWritten, false},
		{"manifest", HookRenamed, true},
	} {
		t.Run(tc.op+"/"+tc.point, func(t *testing.T) {
			dir := t.TempDir()
			runKilledChild(t, killEnv+"="+tc.op+":"+tc.point+":"+dir)

			left := files(t, filepath.Join(dir, "tmp"))
			if tc.point == HookTempWritten && len(left) != 1 {
				t.Fatalf("the kill should have left one temp file, tmp/ has %v", left)
			}
			s := open(t, dir)
			if got := files(t, s.TmpDir()); len(got) != 0 {
				t.Fatalf("Open left temp files: %v", got)
			}
			probs, err := s.VerifyFiles(context.Background())
			if err != nil || len(probs) != 0 {
				t.Fatalf("verify: %v %v", probs, err)
			}
			var visible bool
			switch tc.op {
			case "blob":
				visible, _ = s.HasBlob(user, hashOf(killData))
			case "manifest":
				_, err := s.ReadManifest(user, GameKey("g"), killSnapshotID)
				visible = err == nil
			}
			if visible != tc.visible {
				t.Fatalf("visible = %v, want %v", visible, tc.visible)
			}
		})
	}
}
