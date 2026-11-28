package protocol_test

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

const modulePath = "github.com/ApolloF/syncer-server"

// TestStandardLibraryOnly: Syncer imports protocol and client, so their
// dependency graph may hold the standard library and this module only.
func TestStandardLibraryOnly(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command on PATH")
	}
	pkgs := []string{"./protocol"}
	if _, err := os.Stat("../client"); err == nil {
		pkgs = append(pkgs, "./client")
	}
	args := append([]string{"list", "-deps", "-f", "{{.ImportPath}} {{.Standard}}"}, pkgs...)
	cmd := exec.Command(goBin, args...)
	cmd.Dir = ".."
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	for line := range strings.Lines(string(out)) {
		importPath, std, _ := strings.Cut(strings.TrimSpace(line), " ")
		if std != "true" && importPath != modulePath && !strings.HasPrefix(importPath, modulePath+"/") {
			t.Errorf("%s is outside the standard library and this module", importPath)
		}
	}
}
