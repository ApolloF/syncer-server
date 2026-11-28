package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"sort"

	"github.com/ApolloF/syncer-server/internal/db"
	"github.com/ApolloF/syncer-server/internal/library"
	"github.com/ApolloF/syncer-server/internal/scrub"
)

// The offline commands work on the data folder of SYNCER_DATA while the
// server is stopped.

func dataDir(lookup func(string) (string, bool)) string {
	if v, ok := lookup("SYNCER_DATA"); ok && v != "" {
		return v
	}
	return "/data"
}

// verify re-hashes every blob and reads every manifest (marking what does
// not match corrupt, as the scrub does), then lists every restore point that
// cannot be restored. With repair it first drops the rows of snapshots whose
// manifest file is gone. It returns 1 when a problem is left.
func verify(ctx context.Context, dir string, repair bool, stdout, stderr io.Writer) int {
	idx, store, err := openStorage(ctx, dir)
	if err != nil {
		fmt.Fprintln(stderr, "syncer-server:", err)
		return 1
	}
	defer func() { _ = idx.Close() }()
	res, err := scrub.Run(ctx, idx, store, scrub.Options{})
	if err != nil {
		fmt.Fprintln(stderr, "syncer-server: verify:", err)
		return 1
	}
	fmt.Fprintf(stdout, "checked %d blobs and %d manifests (%d bytes)\n", res.Blobs, res.Manifests, res.Bytes)
	for _, b := range res.Corrupt {
		fmt.Fprintf(stdout, "marked corrupt: blob %s of user %s (a PC that still has the file sends it again)\n", b.Hash, b.User)
	}
	for _, b := range res.Cleared {
		fmt.Fprintf(stdout, "good again: blob %s of user %s\n", b.Hash, b.User)
	}
	if repair {
		rep, err := scrub.Repair(ctx, idx, store)
		if err != nil {
			fmt.Fprintln(stderr, "syncer-server: repair:", err)
			return 1
		}
		for _, id := range rep.Dropped {
			fmt.Fprintf(stdout, "dropped snapshot %s: its manifest file is gone\n", id)
		}
		if rep.Unused > 0 {
			fmt.Fprintf(stdout, "%d blobs are no longer used by a restore point; they were left in place\n", rep.Unused)
		}
	}
	probs, err := idx.Verify(ctx, store)
	if err != nil {
		fmt.Fprintln(stderr, "syncer-server: verify:", err)
		return 1
	}
	if len(probs) == 0 {
		fmt.Fprintln(stdout, "every restore point can be restored")
		return 0
	}
	for _, p := range probs {
		fmt.Fprintln(stdout, p.String())
	}
	broken, err := describe(ctx, idx, probs)
	if err != nil {
		fmt.Fprintln(stderr, "syncer-server: verify:", err)
		return 1
	}
	if len(broken) > 0 {
		fmt.Fprintf(stdout, "%d restore points can't be restored:\n", len(broken))
		for _, line := range broken {
			fmt.Fprintln(stdout, "  "+line)
		}
	}
	return 1
}

// describe names each snapshot of probs once, with its game and PC.
func describe(ctx context.Context, idx *db.DB, probs []db.Problem) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, p := range probs {
		if p.Snapshot == "" || seen[p.Snapshot] {
			continue
		}
		seen[p.Snapshot] = true
		var game, label, pc string
		err := idx.QueryRowContext(ctx, `SELECT s.game, coalesce(g.label, ''), coalesce(p.name, s.pc)
			FROM snapshots s LEFT JOIN games g ON g.user = s.user AND g.id = s.game LEFT JOIN pcs p ON p.id = s.pc
			WHERE s.id = ?`, p.Snapshot).Scan(&game, &label, &pc)
		if errors.Is(err, sql.ErrNoRows) {
			out = append(out, p.Snapshot)
			continue
		}
		if err != nil {
			return nil, err
		}
		if label == "" {
			label = game
		}
		out = append(out, fmt.Sprintf("%s  %s from %s", p.Snapshot, label, pc))
	}
	sort.Strings(out)
	return out, nil
}

// rebuildIndex adds the restore points whose manifests are newer than the
// database (see library.Rebuild) and reports what it added and skipped.
func rebuildIndex(ctx context.Context, dir string, stdout, stderr io.Writer) int {
	idx, store, err := openStorage(ctx, dir)
	if err != nil {
		fmt.Fprintln(stderr, "syncer-server:", err)
		return 1
	}
	defer func() { _ = idx.Close() }()
	rep, err := library.New(idx, store, library.Options{}).Rebuild(ctx)
	if err != nil {
		fmt.Fprintln(stderr, "syncer-server: rebuild-index:", err)
		return 1
	}
	for _, id := range rep.Added {
		fmt.Fprintf(stdout, "added snapshot %s\n", id)
	}
	for _, pc := range rep.PCs {
		fmt.Fprintf(stdout, "added PC %s as removed: it was paired after the database copy and must pair again\n", pc)
	}
	for _, s := range rep.Skipped {
		fmt.Fprintf(stdout, "skipped %s\n", s)
	}
	fmt.Fprintf(stdout, "added %d restore points; run verify --repair next\n", len(rep.Added))
	return 0
}
