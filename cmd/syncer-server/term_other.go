//go:build !linux

package main

import (
	"errors"
	"io"
	"os"
)

// The server runs on Linux; elsewhere the password comes through a pipe.

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func promptNoEcho(*os.File, io.Writer, string) (string, error) {
	return "", errors.New("can't hide what you type here: pipe the password in on stdin")
}
