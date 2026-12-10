// Copyright (c) 2017, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

//go:build !js

package interp

import (
	"io"
	"os"

	"golang.org/x/term"
)

// stdinFile is the runner's standard input. Outside of js/wasm it is
// always an [*os.File]: the only type that subprocesses can inherit,
// and one supporting cancellable reads via [os.File.SetReadDeadline].
type stdinFile = *os.File

// newPipe returns an OS pipe; both ends are [*os.File] so they can
// be inherited by subprocesses.
func newPipe() (stdinFile, *os.File, error) {
	return os.Pipe()
}

// newStdinFile converts a reader into the runner's stdin. Readers
// other than [*os.File] (or wrappers implementing OSFile() *os.File) require
// an [os.Pipe] and a copying goroutine, as an [*os.File] is the only way to
// share a reader with subprocesses.
func newStdinFile(r io.Reader) (stdinFile, error) {
	sf, _, err := newStdinFileOwned(r)
	return sf, err
}

// newStdinFileOwned is like newStdinFile and additionally reports whether an
// internal OS pipe was allocated (owned=true) so the caller closes it cleanly.
func newStdinFileOwned(r io.Reader) (stdinFile, bool, error) {
	switch r := r.(type) {
	case *os.File:
		return r, false, nil
	case interface{ OSFile() *os.File }:
		if f := r.OSFile(); f != nil {
			return f, false, nil
		}
		return nil, false, nil
	case nil:
		return nil, false, nil
	default:
		pr, pw, err := os.Pipe()
		if err != nil {
			return nil, false, err
		}
		go func() {
			io.Copy(pw, r)
			pw.Close()
		}()
		return pr, true, nil
	}
}

// stdinTerminal returns the file descriptor of the shell's stdin
// if it is a terminal.
// Note that we only call [os.File.Fd] on character devices,
// as it stops [os.File.SetReadDeadline] from working,
// which [Runner.readLine] needs to cancel blocking reads.
func stdinTerminal(stdin stdinFile) (int, bool) {
	if stdin == nil {
		return -1, false
	}
	fi, err := stdin.Stat()
	if err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return -1, false
	}
	fd := int(stdin.Fd())
	return fd, term.IsTerminal(fd)
}
