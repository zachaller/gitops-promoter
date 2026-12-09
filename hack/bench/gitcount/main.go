// Command gitcount stands in for git in front of scmserver: it runs the real git, and for
// git http-backend (one smart HTTP request) appends one line to bytes.log next to its own binary:
//
//	PATH_INFO <tab> fixture (1 when the request carries scmserver's no-fault header) <tab> bytes in <tab> bytes out
//
// Bytes out is the CGI response (headers and body) git sends to the client; bytes in is the request
// body. Every other git command is replaced by the real git. Build with
// -ldflags "-X main.realGit=/usr/bin/git".
package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

var realGit = "/usr/bin/git"

type counter struct {
	w io.Writer
	n int64
}

func (c *counter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

func main() {
	if len(os.Args) < 2 || os.Args[1] != "http-backend" {
		_ = syscall.Exec(realGit, append([]string{realGit}, os.Args[1:]...), os.Environ())
		fmt.Fprintln(os.Stderr, "gitcount: exec failed")
		os.Exit(127)
	}
	in := &counter{w: io.Discard}
	out := &counter{w: os.Stdout}
	cmd := exec.Command(realGit, os.Args[1:]...)
	cmd.Stdin = io.TeeReader(os.Stdin, in)
	cmd.Stdout = out
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	fixture := 0
	if os.Getenv("HTTP_X_SCMSERVER_NO_FAULT") != "" {
		fixture = 1
	}
	if exe, e := os.Executable(); e == nil {
		if f, e := os.OpenFile(filepath.Join(filepath.Dir(exe), "bytes.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); e == nil {
			// One write per line; O_APPEND keeps concurrent lines whole.
			_, _ = fmt.Fprintf(f, "%s\t%d\t%d\t%d\n", os.Getenv("PATH_INFO"), fixture, in.n, out.n)
			_ = f.Close()
		}
	}
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			os.Exit(ee.ExitCode())
		}
		os.Exit(1)
	}
}
