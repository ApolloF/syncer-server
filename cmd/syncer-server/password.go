package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/internal/db"
)

// resetPassword is "user reset-password <name>": it sets a new password,
// read from stdin, never from the arguments (they show up in ps and shell
// history). On a terminal it asks twice without echo; otherwise it takes
// the first line. It works while the server runs.
func resetPassword(ctx context.Context, dir, name string, stdin io.Reader, stdout, stderr io.Writer) int {
	password, err := readPassword(stdin, stderr, name)
	if err != nil {
		fmt.Fprintln(stderr, "syncer-server:", err)
		return 1
	}
	idx, _, err := openStorage(ctx, dir)
	if err != nil {
		fmt.Fprintln(stderr, "syncer-server:", err)
		return 1
	}
	defer func() { _ = idx.Close() }()
	// The public URL names the session cookie and the Origin forms come
	// from; this command makes neither.
	svc, err := auth.New(idx, auth.Options{
		PublicURL:   "http://localhost",
		SecurityLog: db.NewSecurityLog(filepath.Join(dir, blobstore.SecurityLogFile)),
	})
	if err != nil {
		fmt.Fprintln(stderr, "syncer-server:", err)
		return 1
	}
	switch err := svc.ResetPassword(ctx, "command line", name, password); {
	case errors.Is(err, auth.ErrNotFound):
		fmt.Fprintf(stderr, "syncer-server: there is no user called %q\n", name)
		return 1
	case errors.Is(err, auth.ErrInvalid):
		fmt.Fprintln(stderr, "syncer-server:", strings.TrimPrefix(err.Error(), auth.ErrInvalid.Error()+": "))
		return 1
	case err != nil:
		fmt.Fprintln(stderr, "syncer-server: reset-password:", err)
		return 1
	}
	fmt.Fprintf(stdout, "new password set for %s; they were signed out everywhere\n", name)
	return 0
}

// maxPasswordLine bounds what is read from stdin; auth refuses anything
// that long anyway.
const maxPasswordLine = 4096

func readPassword(stdin io.Reader, stderr io.Writer, name string) (string, error) {
	if f, ok := stdin.(*os.File); ok && isTerminal(f) {
		first, err := promptNoEcho(f, stderr, fmt.Sprintf("New password for %s: ", name))
		if err != nil {
			return "", err
		}
		again, err := promptNoEcho(f, stderr, "Again: ")
		if err != nil {
			return "", err
		}
		if first != again {
			return "", errors.New("the passwords are not the same")
		}
		return first, nil
	}
	return firstLine(stdin)
}

// firstLine reads up to the first newline (or the end), without it.
func firstLine(r io.Reader) (string, error) {
	line, err := bufio.NewReader(io.LimitReader(r, maxPasswordLine)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if !strings.HasSuffix(line, "\n") && len(line) >= maxPasswordLine {
		return "", errors.New("the password is too long")
	}
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	if line == "" {
		return "", errors.New("no password on stdin: pipe it in, or run this in a terminal to be asked")
	}
	return line, nil
}
