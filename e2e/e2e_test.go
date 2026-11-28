package e2e

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ApolloF/syncer-server/client"
	"github.com/ApolloF/syncer-server/protocol"
)

const game = "Test Game--pc"

// A folder of 200 files, one of 40 MiB, goes up, is committed, comes back
// into an empty folder and is the same.
func TestFolderRoundTrip(t *testing.T) {
	t.Parallel()
	srv := newServer(t)
	pc := srv.pair("PC one", http.DefaultTransport, client.Options{})
	src := filepath.Join(t.TempDir(), "saves")
	writeSaves(t, src, fullFolder)

	snap, sent := backup(t, pc, game, src)
	if snap.Files != fullFolder {
		t.Fatalf("the snapshot has %d files, want %d", snap.Files, fullFolder)
	}
	distinct := map[string]bool{} // files with the same content are one blob
	for _, f := range scan(t, src) {
		distinct[f.Hash] = true
	}
	if sent != len(distinct) {
		t.Errorf("%d blobs sent, want %d", sent, len(distinct))
	}

	dst := filepath.Join(t.TempDir(), "restored")
	restore(t, pc, snap.ID, dst)
	sameFolder(t, src, dst)

	// The server knows the restore point and this PC's head.
	games, err := pc.Games(ctx)
	if err != nil || len(games) != 1 || len(games[0].Heads) != 1 || games[0].Heads[0].Tree != snap.Tree {
		t.Fatalf("games %+v, %v", games, err)
	}
	page, err := pc.Snapshots(ctx, game, "", 0)
	if err != nil || len(page.Snapshots) != 1 || page.Snapshots[0].ID != snap.ID {
		t.Fatalf("snapshots %+v, %v", page, err)
	}

	// Nothing changed: the next checkin has nothing to do, and a commit of
	// the same tree stores nothing.
	stale, err := pc.Checkin(ctx, []protocol.GameTree{{ID: game, Tree: snap.Tree}})
	if err != nil || len(stale) != 0 {
		t.Fatalf("checkin of an unchanged game: %v, %v", stale, err)
	}
	again, err := pc.Commit(ctx, manifestOf(game, scan(t, src)), newRef(t))
	if err != nil || !again.Unchanged || again.ID != snap.ID {
		t.Fatalf("commit of an unchanged tree: %+v, %v", again, err)
	}
}

// A second PC that backs up the same files sends no file content at all.
func TestSecondPCSendsNoBlobBytes(t *testing.T) {
	t.Parallel()
	srv := newServer(t)
	first := srv.pair("PC one", http.DefaultTransport, client.Options{})
	srcA := filepath.Join(t.TempDir(), "saves")
	writeSaves(t, srcA, fullFolder)
	snapA, _ := backup(t, first, game, srcA)

	var sent tally
	second := srv.pair("PC two", counting{base: http.DefaultTransport, tally: &sent}, client.Options{})
	srcB := filepath.Join(t.TempDir(), "saves")
	writeSaves(t, srcB, fullFolder) // the same files, written again on another PC
	snapB, uploaded := backup(t, second, game, srcB)

	if uploaded != 0 || sent.blobRequests.Load() != 0 || sent.blobBytes.Load() != 0 {
		t.Errorf("the second PC sent %d files, %d content requests, %d bytes; want none",
			uploaded, sent.blobRequests.Load(), sent.blobBytes.Load())
	}
	if sent.requests.Load() == 0 {
		t.Error("the counting transport saw no request")
	}
	if snapB.ID == snapA.ID || snapB.Tree != snapA.Tree || snapB.PC == snapA.PC {
		t.Errorf("want another snapshot of the same tree from another PC:\n%+v\n%+v", snapA, snapB)
	}

	dst := filepath.Join(t.TempDir(), "restored")
	restore(t, second, snapB.ID, dst)
	sameFolder(t, srcA, dst)
	lib, err := second.Library(ctx)
	if err != nil || len(lib.PCs) != 2 {
		t.Fatalf("library %+v, %v", lib, err)
	}
}

// A network that drops every third request still gets the whole backup
// through and back, each way a request can be lost.
func TestDroppedRequestsStillComplete(t *testing.T) {
	for _, mode := range []failure{lostRequest, lostAnswer, cutAnswer} {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			srv := newServer(t)
			net := &flaky{base: http.DefaultTransport, mode: mode}
			pc := srv.pair("PC one", net, client.Options{MaxAttempts: 4})
			src := filepath.Join(t.TempDir(), "saves")
			writeSaves(t, src, 40) // fewer files than the full folder, to keep the three runs short

			snap, _ := backup(t, pc, game, src)
			dst := filepath.Join(t.TempDir(), "restored")
			restore(t, pc, snap.ID, dst)
			sameFolder(t, src, dst)

			if want := int64(10); net.hit.Load() < want && mode != cutAnswer || net.hit.Load() < 2 {
				t.Errorf("only %d of %d requests were dropped", net.hit.Load(), net.seen.Load())
			}
			// A commit whose answer was lost and sent again stored one snapshot.
			page, err := pc.Snapshots(ctx, game, "", 0)
			if err != nil || len(page.Snapshots) != 1 {
				t.Fatalf("snapshots %+v, %v", page, err)
			}
		})
	}
}

// A blob the server's disk damaged is not handed to the caller.
func TestFetchOfCorruptBlobFails(t *testing.T) {
	t.Parallel()
	damage := map[string]func([]byte) []byte{
		"flipped byte": func(b []byte) []byte { b[len(b)/2] ^= 0xff; return b },
		"cut short":    func(b []byte) []byte { return b[:len(b)-5] },
		"grown":        func(b []byte) []byte { return append(b, "extra"...) },
		"empty":        func([]byte) []byte { return nil },
	}
	for name, fix := range damage {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := newServer(t)
			pc := srv.pair("PC one", http.DefaultTransport, client.Options{})
			src := filepath.Join(t.TempDir(), "saves")
			if err := os.MkdirAll(src, 0o755); err != nil {
				t.Fatal(err)
			}
			content := bytes.Repeat([]byte("a save game "), 5000)
			if err := os.WriteFile(filepath.Join(src, "slot1.sav"), content, 0o600); err != nil {
				t.Fatal(err)
			}
			snap, _ := backup(t, pc, game, src)
			m, err := pc.Manifest(ctx, snap.ID)
			if err != nil {
				t.Fatal(err)
			}
			srv.corrupt(m.Files[0].Hash, fix)

			dst := filepath.Join(t.TempDir(), "out", "slot1.sav")
			err = pc.Fetch(ctx, m.Files[0].Hash, m.Files[0].Size, dst)
			if !errors.Is(err, client.ErrHashMismatch) {
				t.Fatalf("Fetch of a damaged blob: %v, want ErrHashMismatch", err)
			}
			for _, p := range []string{dst, dst + ".part"} {
				if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s exists after a failed fetch (%v)", p, err)
				}
			}
		})
	}
}

// A damaged blob does not replace a file that is already at dst either.
func TestFetchOfCorruptBlobKeepsDst(t *testing.T) {
	t.Parallel()
	srv := newServer(t)
	pc := srv.pair("PC one", http.DefaultTransport, client.Options{})
	content := []byte("the saves as they are")
	h := hashOf(content)
	if err := pc.Upload(ctx, h, int64(len(content)), opener(content), false); err != nil {
		t.Fatal(err)
	}
	srv.corrupt(h, func(b []byte) []byte { b[0] ^= 1; return b })
	dst := filepath.Join(t.TempDir(), "slot1.sav")
	if err := os.WriteFile(dst, []byte("local"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := pc.Fetch(ctx, h, int64(len(content)), dst); !errors.Is(err, client.ErrHashMismatch) {
		t.Fatalf("Fetch: %v", err)
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "local" {
		t.Fatalf("dst is %q, %v", got, err)
	}
}

// A file larger than one request goes in parts; a new process finds the
// upload where the server holds it and sends only what is left.
func TestUploadResumesAfterTheProcessDied(t *testing.T) {
	t.Parallel()
	srv := newServer(t)
	content := make([]byte, 5<<20+123)
	for i := range content {
		content[i] = byte(i * 7 >> 3)
	}
	h, size := hashOf(content), int64(len(content))

	// The first process dies after two parts: every call after the second
	// part fails.
	dying := &dyingAfterParts{base: http.DefaultTransport, parts: 2}
	first, paired := srv.pairing("PC one", dying, client.Options{PartBytes: 1 << 20, MaxAttempts: 2})
	if err := first.Upload(ctx, h, size, opener(content), false); err == nil {
		t.Fatal("the upload of a dying process succeeded")
	}

	var sent tally
	second, err := client.New(srv.url, paired.Token, client.Options{
		HTTP: &http.Client{Transport: counting{base: http.DefaultTransport, tally: &sent}}, Backoff: noWait, PartBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Upload(ctx, h, size, opener(content), false); err != nil {
		t.Fatalf("resumed upload: %v", err)
	}
	if got, want := sent.blobBytes.Load(), size-2<<20; got != want {
		t.Errorf("the new process sent %d bytes, want the %d that were left", got, want)
	}
	missing, err := second.Missing(ctx, []string{h})
	if err != nil || len(missing) != 0 {
		t.Fatalf("missing %v, %v", missing, err)
	}
	dst := filepath.Join(t.TempDir(), "f")
	if err := second.Fetch(ctx, h, size, dst); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dst); !bytes.Equal(got, content) {
		t.Error("the fetched file differs from the uploaded one")
	}
}

// Errors come through as *protocol.Error with the server's code.
func TestErrorsCarryTheServersCodes(t *testing.T) {
	t.Parallel()
	srv := newServer(t)
	pc, paired := srv.pairing("PC one", http.DefaultTransport, client.Options{})

	content := []byte("never uploaded")
	m := manifestOf(game, []protocol.File{{Path: "a.sav", Size: int64(len(content)), MTime: 1_700_000_000_000, Hash: hashOf(content)}})
	_, err := pc.Commit(ctx, m, newRef(t))
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Code != protocol.CodeMissingBlobs || !slices.Equal(pe.Missing, []string{hashOf(content)}) {
		t.Fatalf("commit with a missing file: %v", err)
	}

	bad, err := client.New(srv.url, "not-a-token", client.Options{Backoff: noWait})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bad.Games(ctx); !errors.As(err, &pe) || pe.Code != protocol.CodeUnauthorized || pe.Status != http.StatusUnauthorized {
		t.Fatalf("games with a wrong token: %v", err)
	}

	old, err := client.New(srv.url, paired.Token, client.Options{UserAgent: "Syncer/1.0.0 (windows)", Backoff: noWait})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Games(ctx); !errors.As(err, &pe) || pe.Code != protocol.CodeClientTooOld || pe.MinClient != minClient {
		t.Fatalf("an old Syncer: %v", err)
	}

	// A hash that does not match the content: the file changed after the scan.
	other := []byte("some other content")
	err = pc.Upload(ctx, hashOf(content), int64(len(other)), opener(other), false)
	if !errors.As(err, &pe) || pe.Code != protocol.CodeHashMismatch {
		t.Fatalf("upload of changed content: %v", err)
	}
	// And a file that shrank is caught before the server sees it.
	err = pc.Upload(ctx, hashOf(content), int64(len(content))+10, opener(content), false)
	if !errors.Is(err, client.ErrFileChanged) {
		t.Fatalf("upload of a shrunk file: %v", err)
	}
}

func hashOf(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func opener(b []byte) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
}
