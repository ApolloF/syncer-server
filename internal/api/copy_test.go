package api

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/protocol"
)

// A copy holds one manifest in memory at a time. Holding every manifest of
// the game at once let a PC that made many large restore points run the
// server out of memory with one copy call.
//
// Not parallel: it measures the process's heap.
func TestCopyHoldsOneManifestAtATime(t *testing.T) {
	e := newEnv(t)
	user := e.user("ann", 10<<30)
	tok, _ := e.pc(user, "Desk")
	files := map[string]string{"save": "x"}
	e.putBlob(tok, files["save"])
	// A long root makes the manifest large without the cost of checking
	// thousands of paths.
	m := manifest("g", "protect", "r0", files)
	m.Root = strings.Repeat("r", 512<<10)
	rec := e.do("POST", "/api/v1/games/g/snapshots", tok, body(t, m))
	expect(t, rec, http.StatusCreated, "")
	var first protocol.Snapshot
	decodeBody(t, rec, &first)

	// More points like it, put straight into the index and the data folder
	// (a commit each would fsync for every one).
	const points = 32
	key := blobstore.GameKey("g")
	data, err := e.store.ReadManifest(user, key, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	total := len(data)
	for i := 1; i < points; i++ {
		clone, err := protocol.UnmarshalManifest(data)
		if err != nil {
			t.Fatal(err)
		}
		clone.ClientRef = fmt.Sprintf("r%d", i)
		b, err := protocol.MarshalManifest(clone)
		if err != nil {
			t.Fatal(err)
		}
		total += len(b)
		id := blobstore.NewSnapshotID(first.CommittedAt.Add(time.Duration(i) * time.Second))
		if err := os.WriteFile(filepath.Join(e.store.Dir(), "libraries", user, "manifests", key, id+".json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		e.exec(`INSERT INTO snapshots (id, user, game, pc, kind, note, saved_at, committed_at, tree, files, bytes, client_ref, manifest_bytes)
			SELECT ?, user, game, pc, kind, note, saved_at, committed_at, tree, files, bytes, ?, ? FROM snapshots WHERE id = ?`,
			id, clone.ClientRef, len(b), first.ID)
		e.exec(`INSERT INTO snapshot_blobs (snapshot, sha256) SELECT ?, sha256 FROM snapshot_blobs WHERE snapshot = ?`, id, first.ID)
	}

	// A low GC target keeps the heap close to what is live.
	defer debug.SetGCPercent(debug.SetGCPercent(5))
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	var peak atomic.Uint64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			peak.Store(max(peak.Load(), ms.HeapInuse))
			select {
			case <-stop:
				return
			case <-tick.C:
			}
		}
	})
	rec = e.do("POST", "/api/v1/games/g/copy", tok, `{"to":"h"}`)
	close(stop)
	wg.Wait()
	expect(t, rec, http.StatusOK, "")
	var res protocol.CopyResult
	decodeBody(t, rec, &res)
	if res.Copied != points {
		t.Fatalf("copied %d, want %d", res.Copied, points)
	}
	if grew := int64(peak.Load()) - int64(base.HeapInuse); grew > int64(total)/2 {
		t.Fatalf("the copy grew the heap by %d MiB for %d MiB of manifests: it holds them all at once", grew>>20, total>>20)
	}
	probs, err := e.db.Verify(ctx, e.store)
	if err != nil || len(probs) != 0 {
		t.Fatalf("verify after the copy: %v %v", probs, err)
	}
}
