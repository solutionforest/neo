package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vxero/neo/internal/app"
	"github.com/vxero/neo/internal/config"
	"github.com/vxero/neo/internal/remote"
	"github.com/vxero/neo/internal/ssh"
	"github.com/vxero/neo/internal/state"
)

// These tests drive the real init, deploy and proxy code against a throwaway
// server. test/sandbox/e2e.sh starts one in Docker and sets the variables; they
// are skipped otherwise. Never point them at a server you care about.

type e2e struct {
	*testing.T
	exec   *ssh.Executor
	docker *remote.Docker
	caddy  *remote.Caddy
	host   string
	key    string
}

func newE2E(t *testing.T) *e2e {
	port, _ := strconv.Atoi(os.Getenv("NEO_E2E_PORT"))
	key, user := os.Getenv("NEO_E2E_KEY"), os.Getenv("NEO_E2E_USER")
	if port == 0 || key == "" || user == "" {
		t.Skip("needs a sandbox server: test/sandbox/e2e.sh")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SSH_AUTH_SOCK", "")

	keyData, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	knownHosts, err := os.ReadFile(os.Getenv("NEO_E2E_KNOWN_HOSTS"))
	if err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "known_hosts"), knownHosts, 0o600); err != nil {
		t.Fatal(err)
	}

	e := &e2e{T: t, host: user + "@127.0.0.1", key: key}
	e.exec = ssh.New(e.host, port)
	e.exec.PrivateKey = keyData
	if err := e.exec.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.exec.Close() })
	e.docker, e.caddy = remote.NewDocker(e.exec), remote.NewCaddy(e.exec)
	e.init(port)
	return e
}

func (e *e2e) init(port int) {
	e.Helper()
	cfg, err := config.Load()
	if err != nil {
		e.Fatal(err)
	}
	if err := setupServer(e.exec, cfg, "e2e", e.host, e.key); err != nil {
		e.Fatalf("neo init: %v", err)
	}
	srv := cfg.Servers["e2e"]
	srv.Port = port // init always saves port 22
	cfg.Servers["e2e"] = srv
	if err := config.Save(cfg); err != nil {
		e.Fatal(err)
	}
}

func (e *e2e) run(cmd string) string {
	e.Helper()
	if e.exec.User() != "root" {
		cmd = "sudo sh -c " + ssh.ShellQuote(cmd)
	}
	out, err := e.exec.Run(cmd)
	if err != nil {
		e.Fatalf("%s: %v", cmd, err)
	}
	return out
}

// page fetches a domain through the proxy.
func (e *e2e) page(domain string) string {
	return e.run("curl -s -m 10 -H 'Host: " + domain + "' http://localhost/ || true")
}

// adminStatus is what an app container gets from Caddy's admin API.
func (e *e2e) adminStatus() string {
	return e.run("docker run --rm --network neo alpine/curl -s -m 3 -o /dev/null -w '%{http_code}' http://neo-caddy:2019/config/ || true")
}

func (e *e2e) wantLocked(when string) {
	e.Helper()
	if got := e.adminStatus(); got != "000" {
		e.Fatalf("%s: an app container reached the admin API (HTTP %s)", when, got)
	}
}

func (e *e2e) app(name string) state.App {
	e.Helper()
	st, err := state.Load(e.exec)
	if err != nil {
		e.Fatal(err)
	}
	a, ok := st.Apps[name]
	if !ok {
		e.Fatalf("%s is not in the server state", name)
	}
	return a
}

// backup runs neo backup and returns the archive's path on the server.
func (e *e2e) backup(name string) string {
	e.Helper()
	if err := runBackup(name); err != nil {
		e.Fatalf("backup %s: %v", name, err)
	}
	return e.run("ls -t /var/backups/neo/" + name + "-* | head -1")
}

func (e *e2e) restore(name, file string) {
	e.Helper()
	if err := restoreApp(e.exec, e.app(name), file); err != nil {
		e.Fatalf("restore %s: %v", name, err)
	}
}

func (e *e2e) project(files map[string]string) string {
	e.Helper()
	dir := e.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			e.Fatal(err)
		}
	}
	return dir
}

func TestE2EServer(t *testing.T) {
	e := newE2E(t)
	port, _ := strconv.Atoi(os.Getenv("NEO_E2E_PORT"))
	e.wantLocked("new server")

	const domain = "hello.test"
	const secret = "line one\nit's \"two\" $(id) `id` $HOME"
	project := func(body, extra string) string {
		return e.project(map[string]string{
			"Dockerfile": "FROM busybox\nEXPOSE 3000\nRUN mkdir /www\nCMD printf '%s|%s' '" + body + "' \"$SECRET\" > /www/index.html && exec httpd -f -p 3000 -h /www\n",
			".neo.yml":   "name: hello\ndomain: " + domain + "\nhttps: false\nenv:\n  SECRET: " + strconv.Quote(secret) + "\n" + extra,
		})
	}
	wantPage := func(when, body string) {
		t.Helper()
		if got := e.page(domain); got != body+"|"+secret {
			t.Fatalf("%s: page = %q", when, got)
		}
	}

	if err := runDeploy(project("v1", ""), deployFlags{}); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	wantPage("first deploy", "v1")
	if err := runDeploy(project("v2", ""), deployFlags{}); err != nil {
		t.Fatalf("redeploy: %v", err)
	}
	wantPage("redeploy", "v2")
	if err := runDeploy(project("v3", "release: \"false\"\n"), deployFlags{}); err == nil {
		t.Fatal("a failing release command must fail the deploy")
	}
	wantPage("failed deploy", "v2")
	if err := runDeploy(project("v2", "basic_auth:\n  user: u\n  password: p\n"), deployFlags{}); err != nil {
		t.Fatalf("deploy with basic auth: %v", err)
	}
	if got := e.page(domain); strings.Contains(got, "v2") {
		t.Fatal("basic auth is not enforced")
	}
	if got := e.run("curl -s -m 10 -u u:p -H 'Host: " + domain + "' http://localhost/"); !strings.HasPrefix(got, "v2|") {
		t.Fatalf("basic auth login: %q", got)
	}
	if err := runDeploy(project("v2", ""), deployFlags{}); err != nil {
		t.Fatal(err)
	}

	// Recreate the proxy exactly as neo 0.26 did, then fix it each way.
	makeOld := func() {
		t.Helper()
		e.run(`printf '{\n  admin 0.0.0.0:2019\n}\n' > /etc/neo/caddy/Caddyfile
docker rm -f neo-caddy >/dev/null
docker run -d --name neo-caddy --network neo --restart unless-stopped -p 80:80 -p 443:443 -p 127.0.0.1:2019:2019 -v neo-caddy-data:/data -v neo-caddy-config:/config -v /etc/neo/caddy/Caddyfile:/etc/caddy/Caddyfile caddy:2-alpine caddy run --config /etc/caddy/Caddyfile --resume`)
		if err := e.caddy.WaitReady(20 * time.Second); err != nil {
			t.Fatal(err)
		}
		e.run(`nsenter -t "$(docker inspect -f '{{.State.Pid}}' neo-caddy)" -n curl -sf -X PATCH -H 'Content-Type: application/json' -d '"0.0.0.0:2019"' http://localhost:2019/config/admin/listen`)
		time.Sleep(time.Second)
		if got := e.adminStatus(); got != "200" {
			t.Fatalf("old setup not reproduced: HTTP %s", got)
		}
		if got := e.run("curl -s -o /dev/null -w '%{http_code}' http://localhost:2019/config/"); got != "200" {
			t.Fatalf("old setup not reproduced from the host: HTTP %s", got)
		}
		wantPage("old proxy", "v2")
	}
	makeOld()
	if err := runDeploy(project("v2", ""), deployFlags{}); err != nil {
		t.Fatalf("deploy to a server set up by an older neo: %v", err)
	}
	for name, fix := range map[string]func() error{
		"neo caddy update": runCaddyUpdate,
		"neo caddy reload": func() error { return runCaddyReload("") },
		"neo init":         func() error { e.init(port); return nil },
	} {
		makeOld()
		if err := fix(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		e.wantLocked(name)
		wantPage(name, "v2")
		e.run("docker restart neo-caddy")
		if err := e.caddy.WaitReady(20 * time.Second); err != nil {
			t.Fatal(err)
		}
		e.wantLocked(name + ", after a restart")
		wantPage(name+", after a restart", "v2")
	}

	e.app("hello") // still known after running init again
	if err := runBackup("hello"); err == nil {
		t.Error("backing up an app without volumes must say there is nothing to back up")
	}
	if err := runDeploy(project("v2", "volumes:\n  data: /data\n"), deployFlags{}); err != nil {
		t.Fatalf("deploy with a volume: %v", err)
	}
	e.run("docker exec app-hello sh -c 'echo kept > /data/old && chown 70:70 /data/old && chmod 600 /data/old'")
	backup := e.backup("hello")
	e.run("docker exec app-hello sh -c 'rm /data/old; echo x > /data/new'")
	e.restore("hello", backup)
	if got := e.run("docker exec app-hello sh -c 'stat -c %a:%u /data/old; cat /data/old; ls /data'"); got != "600:70\nkept\nold" {
		t.Errorf("restored volume: %q", got)
	}
	e.run("head -c 100 " + backup + " > /var/backups/neo/broken.tar.gz")
	if err := restoreApp(e.exec, e.app("hello"), "/var/backups/neo/broken.tar.gz"); err == nil {
		t.Error("a damaged backup must be refused")
	}
	if got := e.run("docker exec app-hello cat /data/old"); got != "kept" {
		t.Errorf("a damaged backup changed the volume: %q", got)
	}
	wantPage("after restoring", "v2")
	if got := e.run("stat -c %a /var/backups/neo"); got != "700" {
		t.Errorf("backup directory mode %s", got)
	}
	if out := e.run("ls -A /tmp | grep '^neo\\.' || true"); out != "" {
		t.Errorf("temp files left on the server: %s", out)
	}
}

// TestE2ETemplates scaffolds each app in NEO_E2E_TEMPLATES and deploys it twice.
func TestE2ETemplates(t *testing.T) {
	names := strings.Fields(os.Getenv("NEO_E2E_TEMPLATES"))
	if len(names) == 0 {
		t.Skip("set NEO_E2E_TEMPLATES")
	}
	e := newE2E(t)
	registry, err := app.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		m, ok := registry.Get(name)
		if !ok {
			t.Fatalf("no template %q", name)
		}
		dir := filepath.Join(t.TempDir(), name)
		vars := map[string]string{"ADMIN_USERNAME": "admin", "ADMIN_PASSWORD": "e2e-password"}
		if err := scaffoldApp(m, dir, name+".test", vars); err != nil {
			t.Fatal(err)
		}
		container := config.AppContainer(name)
		logs := func() {
			for _, c := range append([]string{container, container + "-next"}, serviceContainers(m)...) {
				fmt.Printf("--- %s\n%s\n", c, e.run("docker logs --tail 40 "+c+" 2>&1 || true"))
			}
		}
		services := func() string {
			if len(m.Services) == 0 {
				return ""
			}
			return e.run("docker inspect -f '{{.Id}}' " + strings.Join(serviceContainers(m), " "))
		}

		if err := runDeploy(dir, deployFlags{}); err != nil {
			logs()
			t.Errorf("%s: deploy: %v", name, err)
			continue
		}
		first := services()
		if err := runDeploy(dir, deployFlags{}); err != nil {
			logs()
			t.Errorf("%s: redeploy: %v", name, err)
			continue
		}
		if again := services(); again != first {
			t.Errorf("%s: redeploy replaced a database container", name)
		}

		answers := func(when string) bool {
			url := fmt.Sprintf("http://$(docker inspect -f '{{.NetworkSettings.Networks.neo.IPAddress}}' %s):%d%s", container, m.Port, m.Health.Path)
			code := ""
			for range 45 {
				// An app that listens but can't reach its database answers 5xx.
				code = e.run("curl -s -m 5 -o /dev/null -w '%{http_code}' -H 'Host: " + name + ".test' -H 'X-Forwarded-Proto: https' " + url + " || true")
				if code != "000" && code < "500" {
					return true
				}
				time.Sleep(2 * time.Second)
			}
			logs()
			t.Errorf("%s: %s answers HTTP %s %s", name, m.Health.Path, code, when)
			return false
		}
		if !answers("after deploying") {
			continue
		}
		e.restore(name, e.backup(name))
		answers("after restoring a backup")
	}
}

func serviceContainers(m *app.Manifest) []string {
	var out []string
	for _, s := range m.Services {
		out = append(out, config.SvcContainer(m.Name, s.Name))
	}
	return out
}
