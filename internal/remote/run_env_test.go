package remote

import (
	"strings"
	"testing"

	"github.com/vxero/neo/internal/ssh/sshtest"
)

// fakeDockerRun records its arguments, and the environment the container would
// get, in the format real docker reads it.
const fakeDockerRun = `
printf '%s\n' "$*" >> "$FAKE/argv"
while [ $# -gt 0 ]; do
	case "$1" in
	--env-file) cat "$2" >> "$FAKE/env"; ls -l "$2" | cut -c1-10 > "$FAKE/mode"; printf '%s' "$2" > "$FAKE/envpath"; shift ;;
	-e) printf '%s=' "$2" >> "$FAKE/env"; printenv "$2" >> "$FAKE/env"; shift ;;
	esac
	shift
done
[ -e "$FAKE/fail" ] && { echo "no such image" >&2; exit 125; }
echo container-id`

func TestRunPassesEnvWithoutExposingIt(t *testing.T) {
	long := "LONGSECRET" + strings.Repeat("x", 70*1024)
	env := map[string]string{
		"PLAIN":     "SECRETplain",
		"QUOTES":    `SECRET 'single' "double" $(touch pwned) ` + "`id`" + ` \n $HOME`,
		"EMPTY":     "",
		"MULTILINE": "-----BEGIN SECRET-----\nabc\n-----END SECRET-----",
		"LONG":      long,
		"dotted.k":  "SECRETdot",
	}
	for _, user := range []string{"root", "deploy"} {
		t.Run(user, func(t *testing.T) {
			srv := sshtest.New(t)
			srv.Install("docker", fakeDockerRun)
			out, err := NewDocker(srv.Connect(user)).Run(RunOpts{Name: "app-x", Image: "img:1", Env: env})
			if err != nil {
				t.Fatal(err)
			}
			if out != "container-id" {
				t.Errorf("output = %q", out)
			}
			got := srv.Read("env")
			for k, v := range env {
				if !strings.Contains(got, k+"="+v+"\n") {
					t.Errorf("%s did not reach the container intact", k)
				}
			}
			for name, visible := range map[string]string{"ssh command": srv.Commands(), "docker arguments": srv.Read("argv")} {
				if strings.Contains(visible, "SECRET") {
					t.Errorf("secret visible in %s: %.300s", name, visible)
				}
			}
			if mode := strings.TrimSpace(srv.Read("mode")); mode != "-rw-------" {
				t.Errorf("env file mode = %q", mode)
			}
			if out, _ := srv.Connect(user).Run("test -e '" + srv.Read("envpath") + "' && echo still-there"); out != "" {
				t.Error("env file was not removed")
			}
			if srv.Read("home/pwned") != "" {
				t.Error("env value was executed")
			}
		})
	}
}

func TestRunReportsDockerFailure(t *testing.T) {
	srv := sshtest.New(t)
	srv.Install("docker", fakeDockerRun)
	srv.Write("fail", "1")
	_, err := NewDocker(srv.Connect("root")).Run(RunOpts{Name: "app-x", Image: "img:1", Env: map[string]string{"A": "b"}})
	if err == nil || !strings.Contains(err.Error(), "no such image") {
		t.Errorf("err = %v, want docker's own message", err)
	}
}

func TestRunScriptRejectsUnusableVariableName(t *testing.T) {
	for _, name := range []string{"A B", "X;touch pwned", "1A", "", "A=B"} {
		if _, err := runScript(RunOpts{Image: "i", Env: map[string]string{name: "v"}}); err == nil {
			t.Errorf("name %q accepted", name)
		}
	}
}

func TestCaddyWritesPayloadOnStdin(t *testing.T) {
	srv := sshtest.New(t)
	srv.Install("curl", `printf '%s\n' "$*" >> "$FAKE/argv"; cat > "$FAKE/body"; printf '\n200'`)
	srv.Install("docker", `echo 42`)
	srv.Install("nsenter", `[ "$*" = "${*#-t 42 -n }" ] && exit 1; shift 3; exec "$@"`)
	srv.Install("id", `echo 0`)
	const payload = `{"password":"$2a$10$SECRETHASH'x"}`
	if err := NewCaddy(srv.Connect("root")).adminWrite("POST", CaddyAdminURL+"/config/x", payload); err != nil {
		t.Fatal(err)
	}
	if got := srv.Read("body"); got != payload {
		t.Errorf("body = %q, want %q", got, payload)
	}
	if strings.Contains(srv.Commands()+srv.Read("argv"), "SECRETHASH") {
		t.Error("payload visible on the command line")
	}
}

func TestCaddyAdminReportsStoppedContainer(t *testing.T) {
	srv := sshtest.New(t)
	srv.Install("docker", `echo 0`)
	srv.Install("id", `echo 0`)
	err := NewCaddy(srv.Connect("root")).adminWrite("POST", CaddyAdminURL+"/config/x", "{}")
	if err == nil || !strings.Contains(err.Error(), "neo-caddy is not running") {
		t.Errorf("err = %v", err)
	}
}
