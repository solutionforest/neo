// Package sshtest runs an in-process SSH server that executes commands in a
// real shell, so tests can check what neo's remote commands do rather than what
// their text looks like.
//
// The shell is contained: PATH holds only a few harmless utilities plus the
// fakes a test installs, HOME is a temp directory, and /etc/ in a command is
// redirected into the temp directory.
package sshtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	neossh "github.com/vxero/neo/internal/ssh"
	"golang.org/x/crypto/ssh"
)

var utilities = []string{
	"sh", "awk", "cat", "chmod", "cut", "env", "grep", "head", "ls", "mkdir",
	"mktemp", "mv", "printenv", "rm", "sed", "sort", "test", "tr",
}

// Server is a fake remote server.
type Server struct {
	t        *testing.T
	Dir      string // root of the fake server's files
	mu       sync.Mutex
	commands []string
}

// New prepares a fake server. `sudo` is installed and, like the real one, drops
// the caller's environment.
func New(t *testing.T) *Server {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("needs a POSIX shell")
	}
	s := &Server{t: t, Dir: t.TempDir()}
	for _, d := range []string{"bin", "home", "etc"} {
		if err := os.MkdirAll(filepath.Join(s.Dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range utilities {
		if path, err := exec.LookPath(name); err == nil {
			if err := os.Symlink(path, filepath.Join(s.Dir, "bin", name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	s.Install("sudo", `exec env -i PATH="$PATH" HOME="$HOME" FAKE="$FAKE" "$@"`)
	return s
}

// Install adds a fake executable. $FAKE is the server's Dir.
func (s *Server) Install(name, script string) {
	s.t.Helper()
	path := filepath.Join(s.Dir, "bin", name)
	os.Remove(path)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		s.t.Fatal(err)
	}
}

// Write creates a file on the server.
func (s *Server) Write(name, content string) {
	s.t.Helper()
	path := filepath.Join(s.Dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		s.t.Fatal(err)
	}
}

// Read returns a file's content, or "" when it does not exist.
func (s *Server) Read(name string) string {
	data, _ := os.ReadFile(filepath.Join(s.Dir, name))
	return string(data)
}

// Commands returns every command line received so far. The remote sshd passes
// these to `sh -c`, so anything in them is visible in the server's process list.
func (s *Server) Commands() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.commands, "\n")
}

// Connect starts the server and returns an executor logged in as user.
func (s *Server) Connect(user string) *neossh.Executor {
	s.t.Helper()
	s.t.Setenv("HOME", filepath.Join(s.Dir, "client-home"))
	s.t.Setenv("SSH_AUTH_SOCK", "")

	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		s.t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		s.t.Fatal(err)
	}
	conf := &ssh.ServerConfig{
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil },
	}
	conf.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(conn, conf)
		}
	}()

	e := neossh.New(user+"@127.0.0.1", ln.Addr().(*net.TCPAddr).Port)
	e.Password = "test"
	e.SetInsecureHostKey()
	if err := e.Connect(); err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { e.Close() })
	return e
}

func (s *Server) serve(conn net.Conn, conf *ssh.ServerConfig) {
	defer conn.Close()
	_, chans, reqs, err := ssh.NewServerConn(conn, conf)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "session" {
			nc.Reject(ssh.UnknownChannelType, "sessions only") //nolint:errcheck
			continue
		}
		ch, reqs, err := nc.Accept()
		if err != nil {
			return
		}
		go s.session(ch, reqs)
	}
}

func (s *Server) session(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	for req := range reqs {
		if req.Type != "exec" {
			req.Reply(false, nil) //nolint:errcheck
			continue
		}
		var payload struct{ Command string }
		if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
			req.Reply(false, nil) //nolint:errcheck
			return
		}
		req.Reply(true, nil) //nolint:errcheck

		s.mu.Lock()
		s.commands = append(s.commands, payload.Command)
		s.mu.Unlock()

		cmd := exec.Command(filepath.Join(s.Dir, "bin", "sh"), "-c",
			strings.ReplaceAll(payload.Command, "/etc/", s.Dir+"/etc/"))
		cmd.Env = []string{
			"PATH=" + filepath.Join(s.Dir, "bin"),
			"HOME=" + filepath.Join(s.Dir, "home"),
			"FAKE=" + s.Dir,
		}
		cmd.Dir = filepath.Join(s.Dir, "home")
		cmd.Stdout, cmd.Stderr = ch, ch.Stderr()
		// Not cmd.Stdin: Run would wait for the client to close its side.
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return
		}
		go func() {
			defer stdin.Close()
			buf := make([]byte, 32*1024)
			for {
				n, err := ch.Read(buf)
				if n > 0 {
					if _, werr := stdin.Write(buf[:n]); werr != nil {
						return
					}
				}
				if err != nil {
					return
				}
			}
		}()

		var status struct{ Code uint32 }
		if err := cmd.Run(); err != nil {
			status.Code = 1
			if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() > 0 {
				status.Code = uint32(exit.ExitCode())
			}
		}
		ch.SendRequest("exit-status", false, ssh.Marshal(&status)) //nolint:errcheck
		return
	}
}
