package ssh_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vxero/neo/internal/ssh/sshtest"
)

func TestWriteFileElevatedKeepsContentOffCommandLineAndOutOfTmp(t *testing.T) {
	srv := sshtest.New(t)
	exec := srv.Connect("deploy")

	const secret = "s3cret'value"
	if err := exec.WriteFileElevated("/etc/neo/my app/x.env", []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := srv.Read("etc/neo/my app/x.env"); got != secret {
		t.Errorf("content = %q, want %q", got, secret)
	}
	info, err := os.Stat(filepath.Join(srv.Dir, "etc/neo/my app/x.env"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o, want 600", info.Mode().Perm())
	}
	if cmds := srv.Commands(); strings.Contains(cmds, "s3cret") || strings.Contains(cmds, "/tmp") {
		t.Errorf("secret or /tmp path in command: %s", cmds)
	}
	if left, _ := filepath.Glob(filepath.Join(srv.Dir, "etc/neo/my app/.neo.*")); len(left) > 0 {
		t.Errorf("temp files left behind: %v", left)
	}
}

func TestMakeTempDirIsPrivateAndUnique(t *testing.T) {
	exec := sshtest.New(t).Connect("root")
	a, err := exec.MakeTempDir()
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(a)
	b, err := exec.MakeTempDir()
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(b)
	if a == b {
		t.Errorf("same directory twice: %s", a)
	}
	info, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Errorf("mode = %o, want 700", info.Mode().Perm())
	}
}
