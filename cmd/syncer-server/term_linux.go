package main

import (
	"fmt"
	"io"
	"os"
	"syscall"
	"unsafe"
)

func getTermios(f *os.File) (syscall.Termios, error) {
	var t syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&t)))
	if errno != 0 {
		return t, errno
	}
	return t, nil
}

func setTermios(f *os.File, t *syscall.Termios) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCSETS, uintptr(unsafe.Pointer(t)))
	if errno != 0 {
		return errno
	}
	return nil
}

func isTerminal(f *os.File) bool {
	_, err := getTermios(f)
	return err == nil
}

// promptNoEcho asks on w and reads one line from the terminal f with echo
// turned off, and turns it back on afterwards.
func promptNoEcho(f *os.File, w io.Writer, prompt string) (string, error) {
	old, err := getTermios(f)
	if err != nil {
		return "", err
	}
	quiet := old
	quiet.Lflag &^= syscall.ECHO
	quiet.Lflag |= syscall.ICANON | syscall.ECHONL
	if err := setTermios(f, &quiet); err != nil {
		return "", err
	}
	defer func() { _ = setTermios(f, &old) }()
	fmt.Fprint(w, prompt)
	return firstLine(f)
}
