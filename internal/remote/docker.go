package remote

import (
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vxero/neo/internal/config"
	"github.com/vxero/neo/internal/ssh"
)

// Docker wraps SSH-based Docker operations on a remote server.
type Docker struct {
	exec *ssh.Executor
}

// NewDocker creates a Docker remote executor.
func NewDocker(exec *ssh.Executor) *Docker {
	return &Docker{exec: exec}
}

// bin returns the docker binary invocation. Non-root SSH users get "sudo docker"
// so that docker socket access works without requiring a new login session.
func (d *Docker) bin() string {
	if d.exec.User() == "root" {
		return "docker"
	}
	return "sudo docker"
}

// IsInstalled checks if Docker is available on the remote server.
func (d *Docker) IsInstalled() bool {
	_, err := d.exec.Run("docker --version")
	return err == nil
}

// Install installs Docker on the remote server via the convenience script.
// For non-root users it also adds them to the docker group so subsequent
// sudo docker commands work without re-login.
func (d *Docker) Install() error {
	if err := d.exec.RunQuiet(fmt.Sprintf("curl -fsSL %s | sh", config.DockerInstallURL())); err != nil {
		return err
	}
	if user := d.exec.User(); user != "root" {
		d.exec.RunQuiet("sudo usermod -aG docker " + ssh.ShellQuote(user))
	}
	return nil
}

// Version returns the Docker version string.
func (d *Docker) Version() (string, error) {
	out, err := d.exec.Run("docker --version")
	if err != nil {
		return "", err
	}
	// "Docker version 27.1.1, build ..." → "27.1.1"
	parts := strings.Fields(out)
	if len(parts) >= 3 {
		return strings.TrimRight(parts[2], ","), nil
	}
	return out, nil
}

// CreateNetwork creates a Docker network if it doesn't exist.
func (d *Docker) CreateNetwork(name string) error {
	q := ssh.ShellQuote(name)
	bin := d.bin()
	return d.exec.RunQuiet(fmt.Sprintf(
		"%s network inspect %s >/dev/null 2>&1 || %s network create %s",
		bin, q, bin, q,
	))
}

// Pull pulls a Docker image on the remote server.
func (d *Docker) Pull(image string) error {
	return d.exec.RunQuiet(fmt.Sprintf("%s pull %s", d.bin(), ssh.ShellQuote(image)))
}

// PullStream pulls a Docker image and streams output.
func (d *Docker) PullStream(image string, w io.Writer) error {
	return d.exec.Stream(fmt.Sprintf("%s pull %s", d.bin(), ssh.ShellQuote(image)), w)
}

// RunOpts holds options for running a container.
type RunOpts struct {
	Name       string
	Image      string
	Network    string
	Restart    string
	Ports      []string          // "host:container"
	Volumes    []string          // "name:/path" or "/host:/container"
	EnvFiles   []string          // paths to Docker --env-file files on the remote host
	Env        map[string]string // KEY=VALUE
	Entrypoint string            // override entrypoint
	Cmd        string            // override cmd
	Hostname   string            // fixed container hostname; empty = Docker's random one
	// Docker health check
	HealthCmd         string
	HealthInterval    string // e.g. "30s"
	HealthTimeout     string // e.g. "10s"
	HealthRetries     int    // e.g. 3
	HealthStartPeriod string // e.g. "40s"

	// Set by runScript only.
	envFileVar string   // shell variable holding the path of the env file
	passEnv    []string // exported variables passed by name
}

// Run creates and starts a container.
//
// With env vars set, the command is sent as a script on stdin so that no value
// appears in the server's process list, which every local user can read.
func (d *Docker) Run(opts RunOpts) (string, error) {
	if len(opts.Env) == 0 {
		return d.exec.Run(runCommand(d.bin(), opts))
	}
	shell := "sh -s"
	if d.exec.User() != "root" {
		shell = "sudo sh -s" // sudo drops exported variables, so elevate the whole script
	}
	script, err := runScript(opts)
	if err != nil {
		return "", err
	}
	return d.exec.StreamInput(shell, strings.NewReader(script))
}

// maxEnvFileLine stays below the 64 KiB line limit of Docker's --env-file parser.
const maxEnvFileLine = 60 * 1024

var (
	envFileKey    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)
	shellVariable = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// runScript builds a shell script that starts a container without putting any
// env value on a command line. Values go through a private temp file read with
// --env-file. That format holds one line per variable, so multi-line and very
// long values are exported instead and passed by name with `-e KEY`.
func runScript(opts RunOpts) (string, error) {
	var file, exports strings.Builder
	for _, k := range sortedEnvKeys(opts.Env) {
		v := opts.Env[k]
		oneLine := !strings.ContainsAny(v, "\r\n") && utf8.ValidString(v) && len(k)+len(v) < maxEnvFileLine
		switch {
		case oneLine && envFileKey.MatchString(k):
			fmt.Fprintf(&file, "%s=%s\n", k, v)
		case shellVariable.MatchString(k):
			fmt.Fprintf(&exports, "export %s=%s\n", k, ssh.ShellQuote(v))
			opts.passEnv = append(opts.passEnv, k)
		default:
			return "", fmt.Errorf("invalid environment variable name %q", k)
		}
	}
	opts.Env = nil

	var b strings.Builder
	b.WriteString("umask 077\nenv_file=$(mktemp) || exit 1\ntrap 'rm -f \"$env_file\"' EXIT\n")
	fmt.Fprintf(&b, "printf %%s %s > \"$env_file\" || exit 1\n", ssh.ShellQuote(file.String()))
	b.WriteString(exports.String())
	opts.envFileVar = "env_file"
	b.WriteString(runCommand("docker", opts) + " </dev/null\n")
	return b.String(), nil
}

func sortedEnvKeys(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// runCommand builds the `docker run` command line for opts.
func runCommand(bin string, opts RunOpts) string {
	var args []string
	args = append(args, bin, "run", "-d")

	if opts.Name != "" {
		args = append(args, "--name", ssh.ShellQuote(opts.Name))
	}
	if opts.Network != "" {
		args = append(args, "--network", ssh.ShellQuote(opts.Network))
	}
	if opts.Restart != "" {
		args = append(args, "--restart", ssh.ShellQuote(opts.Restart))
	}
	if opts.Hostname != "" {
		args = append(args, "--hostname", ssh.ShellQuote(opts.Hostname))
	}
	for _, p := range opts.Ports {
		args = append(args, "-p", ssh.ShellQuote(p))
	}
	for _, v := range opts.Volumes {
		args = append(args, "-v", ssh.ShellQuote(v))
	}
	for _, f := range opts.EnvFiles {
		args = append(args, "--env-file", ssh.ShellQuote(f))
	}
	if opts.envFileVar != "" {
		args = append(args, "--env-file", `"$`+opts.envFileVar+`"`)
	}
	for _, k := range opts.passEnv {
		args = append(args, "-e", ssh.ShellQuote(k))
	}
	if opts.Entrypoint != "" {
		args = append(args, "--entrypoint", ssh.ShellQuote(opts.Entrypoint))
	}
	if opts.HealthCmd != "" {
		args = append(args, "--health-cmd", ssh.ShellQuote(opts.HealthCmd))
		if opts.HealthInterval != "" {
			args = append(args, "--health-interval", ssh.ShellQuote(opts.HealthInterval))
		}
		if opts.HealthTimeout != "" {
			args = append(args, "--health-timeout", ssh.ShellQuote(opts.HealthTimeout))
		}
		if opts.HealthRetries > 0 {
			args = append(args, "--health-retries", fmt.Sprintf("%d", opts.HealthRetries))
		}
		if opts.HealthStartPeriod != "" {
			args = append(args, "--health-start-period", ssh.ShellQuote(opts.HealthStartPeriod))
		}
	}
	args = append(args, ssh.ShellQuote(opts.Image))
	if opts.Cmd != "" {
		args = append(args, opts.Cmd)
	}

	return strings.Join(args, " ")
}

// Stop stops a container.
func (d *Docker) Stop(name string) error {
	return d.exec.RunQuiet(fmt.Sprintf("%s stop %s", d.bin(), ssh.ShellQuote(name)))
}

// StopWait stops a container, giving it up to timeoutSec seconds to exit
// cleanly before Docker kills it. Brokers and databases need longer than
// Docker's 10s default to flush to disk.
func (d *Docker) StopWait(name string, timeoutSec int) error {
	return d.exec.RunQuiet(fmt.Sprintf("%s stop -t %d %s", d.bin(), timeoutSec, ssh.ShellQuote(name)))
}

// Start starts a stopped container.
func (d *Docker) Start(name string) error {
	return d.exec.RunQuiet(fmt.Sprintf("%s start %s", d.bin(), ssh.ShellQuote(name)))
}

// Restart restarts a container.
func (d *Docker) Restart(name string) error {
	return d.exec.RunQuiet(fmt.Sprintf("%s restart %s", d.bin(), ssh.ShellQuote(name)))
}

// Remove removes a container (force).
func (d *Docker) Remove(name string) error {
	return d.exec.RunQuiet(fmt.Sprintf("%s rm -f %s", d.bin(), ssh.ShellQuote(name)))
}

// Rename renames a container.
func (d *Docker) Rename(oldName, newName string) error {
	return d.exec.RunQuiet(fmt.Sprintf("%s rename %s %s", d.bin(), ssh.ShellQuote(oldName), ssh.ShellQuote(newName)))
}

// Logs streams container logs.
func (d *Docker) Logs(name string, tail int, follow bool, w io.Writer) error {
	cmd := fmt.Sprintf("%s logs --tail %d", d.bin(), tail)
	if follow {
		cmd += " -f"
	}
	cmd += " " + ssh.ShellQuote(name)
	return d.exec.Stream(cmd, w)
}

// IsRunning checks if a container is running.
func (d *Docker) IsRunning(name string) bool {
	out, err := d.exec.Run(fmt.Sprintf(
		"%s inspect -f '{{.State.Running}}' %s 2>/dev/null", d.bin(), ssh.ShellQuote(name),
	))
	return err == nil && strings.TrimSpace(out) == "true"
}

// IsPortOpen checks if the container is accepting TCP connections on the given port.
// It resolves the container's Docker network IP and tests connectivity from the server,
// which mirrors exactly what Caddy does when proxying to the container.
func (d *Docker) IsPortOpen(name string, port int) bool {
	ip, err := d.exec.Run(fmt.Sprintf(
		"%s inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' %s 2>/dev/null",
		d.bin(), ssh.ShellQuote(name),
	))
	if err != nil || strings.TrimSpace(ip) == "" {
		return false
	}
	return d.exec.RunQuiet(fmt.Sprintf(
		"timeout 2 bash -c '</dev/tcp/%s/%d' 2>/dev/null",
		strings.TrimSpace(ip), port,
	)) == nil
}

// HTTPHealthOpts configures the HTTP health check with Docker-compatible semantics.
type HTTPHealthOpts struct {
	Path        string        // HTTP path — must be non-empty to run the check
	Interval    time.Duration // poll interval (default 10s)
	Timeout     time.Duration // per-request curl timeout (default 5s)
	Retries     int           // consecutive failures before unhealthy (default 3)
	StartPeriod time.Duration // grace period where failures are ignored (default 0)
}

// HTTPHealthCheck polls containerName:port/path until it returns 2xx or becomes unhealthy.
// Mirrors Docker healthcheck semantics: failures during start_period are ignored;
// after start_period, Retries consecutive non-2xx responses trigger failure.
// Returns nil on first 2xx. Returns error after Retries consecutive failures post-start_period.
// Bounded execution: worst case = start_period + (retries × interval).
func (d *Docker) HTTPHealthCheck(containerName string, port int, opts HTTPHealthOpts) error {
	if opts.Interval <= 0 {
		opts.Interval = 10 * time.Second
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 5 * time.Second
	}
	if opts.Retries <= 0 {
		opts.Retries = 3
	}

	ip, err := d.exec.Run(fmt.Sprintf(
		"%s inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' %s 2>/dev/null",
		d.bin(), ssh.ShellQuote(containerName),
	))
	if err != nil || strings.TrimSpace(ip) == "" {
		return fmt.Errorf("cannot resolve container IP for %s", containerName)
	}

	url := fmt.Sprintf("http://%s:%d%s", strings.TrimSpace(ip), port, opts.Path)
	curlCmd := fmt.Sprintf(
		"curl -s --max-time %d -o /dev/null -w '%%{http_code}' %s 2>/dev/null",
		int(opts.Timeout.Seconds()), ssh.ShellQuote(url),
	)

	startDeadline := time.Now().Add(opts.StartPeriod)
	consecutive := 0
	var lastCode string

	for {
		out, _ := d.exec.Run(curlCmd)
		code := strings.TrimSpace(out)

		if len(code) == 3 && code[0] == '2' {
			return nil // healthy
		}
		lastCode = code

		if !time.Now().Before(startDeadline) { // past start_period
			consecutive++
			if consecutive >= opts.Retries {
				if lastCode == "" || lastCode == "000" {
					return fmt.Errorf("no HTTP response after %d checks", opts.Retries)
				}
				return fmt.Errorf("HTTP %s for %d consecutive checks", lastCode, opts.Retries)
			}
		}
		time.Sleep(opts.Interval)
	}
}

// ContainerStatus returns the container status string.
func (d *Docker) ContainerStatus(name string) string {
	out, err := d.exec.Run(fmt.Sprintf(
		"%s inspect -f '{{.State.Status}}' %s 2>/dev/null", d.bin(), ssh.ShellQuote(name),
	))
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(out)
}

// ContainerInfo describes one container as reported by `docker ps`.
type ContainerInfo struct {
	Name   string
	State  string // running, exited, created, paused, ...
	Status string // human-readable ("Up 3 hours", "Exited (0) 2 days ago")
	Image  string
}

// ListContainers returns every container (running or not) whose name starts
// with prefix. Used to compare what is actually on the server against what
// /etc/neo/state.json claims.
func (d *Docker) ListContainers(prefix string) ([]ContainerInfo, error) {
	out, err := d.exec.Run(fmt.Sprintf(
		`%s ps -a --filter %s --format '{{.Names}}\t{{.State}}\t{{.Status}}\t{{.Image}}'`,
		d.bin(), ssh.ShellQuote("name=^"+prefix),
	))
	if err != nil {
		return nil, err
	}

	var containers []ContainerInfo
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 2 {
			continue
		}
		info := ContainerInfo{Name: parts[0], State: parts[1]}
		if len(parts) > 2 {
			info.Status = parts[2]
		}
		if len(parts) > 3 {
			info.Image = parts[3]
		}
		containers = append(containers, info)
	}
	return containers, nil
}

// ListImages returns the full repo:tag of every image whose repository starts
// with prefix. Used to tell which deployments can still be restored from an
// image that is actually present.
func (d *Docker) ListImages(prefix string) ([]string, error) {
	out, err := d.exec.Run(fmt.Sprintf(
		"%s images --format '{{.Repository}}:{{.Tag}}' | grep -E %s || true",
		d.bin(), ssh.ShellQuote("^"+prefix+":"),
	))
	if err != nil {
		return nil, err
	}
	var images []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			images = append(images, line)
		}
	}
	return images, nil
}

// VolumeList lists Docker volumes.
func (d *Docker) VolumeList() (string, error) {
	return d.exec.Run(d.bin() + " volume ls --format '{{.Name}}\t{{.Driver}}'")
}

// VolumeSize returns the disk usage of a volume.
func (d *Docker) VolumeSize(name string) (string, error) {
	return d.exec.Run(fmt.Sprintf(
		"%s system df -v 2>/dev/null | grep -F %s | awk '{print $NF}' || echo 'N/A'",
		d.bin(), ssh.ShellQuote(name),
	))
}

// PruneImages removes dangling images and old versioned images for the given
// app prefix (e.g. "neo-myapp"), keeping the two most recent image tags per
// repository (current + previous) so an instant rollback is always available.
// This covers the app image AND its sidecar images (neo-myapp-sidecar-*), each
// of which is its own repository and is kept to two tags independently.
// Errors are silently ignored — pruning is best-effort and must not block deploys.
func (d *Docker) PruneImages(appPrefix, keepTag string) {
	// 1. Remove dangling images (untagged layers left over from builds/loads)
	d.exec.RunQuiet(d.bin() + " image prune -f")

	// 2. List this app's images — the app repo (neo-myapp:) and any sidecar repos
	//    (neo-myapp-sidecar-*) — ordered newest-first (docker images returns them
	//    in creation-time descending order by default). The (:|-sidecar-) anchor
	//    avoids matching a different app whose name shares this prefix.
	out, err := d.exec.Run(fmt.Sprintf(
		"%s images --format '{{.Repository}}:{{.Tag}} {{.ID}}' | grep -E %s",
		d.bin(),
		ssh.ShellQuote("^"+appPrefix+"(:|-sidecar-)"),
	))
	if err != nil || out == "" {
		return
	}

	// Group tags by repository (image name without :tag), preserving the
	// newest-first order within each repository.
	type imgEntry struct{ tag, id string }
	groups := make(map[string][]imgEntry)
	var repoOrder []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		parts := strings.Fields(line)
		if len(parts) != 2 {
			continue
		}
		tag := parts[0]
		colon := strings.LastIndex(tag, ":")
		if colon < 0 {
			continue
		}
		repo := tag[:colon]
		if _, ok := groups[repo]; !ok {
			repoOrder = append(repoOrder, repo)
		}
		groups[repo] = append(groups[repo], imgEntry{tag, parts[1]})
	}

	// Keep the two most recent tags per repository; remove everything older (by
	// tag, not ID — removing by ID fails when multiple tags share the same layer
	// digest). keepTag (the image just deployed) is never removed as a safety net.
	for _, repo := range repoOrder {
		for i, e := range groups[repo] {
			if i < 2 || e.tag == keepTag {
				continue // keep current + previous
			}
			d.exec.RunQuiet(fmt.Sprintf("%s rmi %s 2>/dev/null || true", d.bin(), ssh.ShellQuote(e.tag)))
		}
	}
}

// ImageInfo holds metadata about a single Docker image tag.
type ImageInfo struct {
	Tag  string
	ID   string
	Size string
}

// ListNeoImages returns all neo-managed images grouped by repository (image
// name without tag), ordered newest-first within each group.
func (d *Docker) ListNeoImages() (map[string][]ImageInfo, error) {
	out, err := d.exec.Run(
		d.bin() + ` images --format '{{.Repository}}:{{.Tag}} {{.ID}} {{.Size}}' 2>/dev/null | grep '^neo-'`,
	)
	if err != nil || strings.TrimSpace(out) == "" {
		return nil, nil
	}

	groups := make(map[string][]ImageInfo)
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		parts := strings.Fields(line)
		if len(parts) < 3 {
			continue
		}
		tag := parts[0]
		colon := strings.LastIndex(tag, ":")
		if colon < 0 {
			continue
		}
		repo := tag[:colon]
		groups[repo] = append(groups[repo], ImageInfo{Tag: tag, ID: parts[1], Size: parts[2]})
	}
	return groups, nil
}

// PruneAllImages removes old neo-managed images across all apps, keeping the
// keepCount most recent tags per repository. Returns the list of removed tags.
// Running container images are never removed (docker rmi silently skips them).
func (d *Docker) PruneAllImages(keepCount int) ([]string, error) {
	// Remove dangling images first.
	d.exec.RunQuiet(d.bin() + " image prune -f")

	groups, err := d.ListNeoImages()
	if err != nil || len(groups) == 0 {
		return nil, err
	}

	var removed []string
	for _, entries := range groups {
		// entries are newest-first (docker images default ordering).
		for i, e := range entries {
			if i < keepCount {
				continue
			}
			if runErr := d.exec.RunQuiet(fmt.Sprintf(
				"%s rmi %s 2>/dev/null", d.bin(), ssh.ShellQuote(e.Tag),
			)); runErr == nil {
				removed = append(removed, e.Tag)
			}
		}
	}
	return removed, nil
}

// RemoveVolume removes a Docker volume.
func (d *Docker) RemoveVolume(name string) error {
	return d.exec.RunQuiet(fmt.Sprintf("%s volume rm %s", d.bin(), ssh.ShellQuote(name)))
}

// PruneVolumes removes all unused (dangling) Docker volumes. After neo's
// containers are removed, its data volumes are dangling — used by full teardown.
func (d *Docker) PruneVolumes() error {
	return d.exec.RunQuiet(fmt.Sprintf("%s volume prune -f", d.bin()))
}

// RemoveNetwork removes a Docker network (best-effort; ignores "not found").
func (d *Docker) RemoveNetwork(name string) error {
	return d.exec.RunQuiet(fmt.Sprintf("%s network rm %s 2>/dev/null || true", d.bin(), ssh.ShellQuote(name)))
}

// RemoveNeoContainers force-removes every neo-managed container
// (app-*, svc-*, and neo-caddy). Best-effort — a no-op if none exist.
func (d *Docker) RemoveNeoContainers() error {
	bin := d.bin()
	return d.exec.RunQuiet(fmt.Sprintf(
		"ids=$(%s ps -aq --filter name=app- --filter name=svc- --filter name=neo-caddy); [ -n \"$ids\" ] && %s rm -f $ids || true",
		bin, bin,
	))
}

// Uninstall removes the Docker engine via the server's package manager.
// pkgMgr is "apt" or "dnf". Best-effort; used only by a full server teardown.
func (d *Docker) Uninstall(pkgMgr string) error {
	var cmd string
	switch pkgMgr {
	case "apt":
		cmd = "systemctl stop docker docker.socket 2>/dev/null; " +
			"DEBIAN_FRONTEND=noninteractive apt-get remove -y -qq docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin docker.io 2>/dev/null; " +
			"apt-get autoremove -y -qq 2>/dev/null; rm -rf /var/lib/docker /var/lib/containerd"
	case "dnf":
		cmd = "systemctl stop docker docker.socket 2>/dev/null; " +
			"dnf remove -y -q docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin 2>/dev/null; " +
			"rm -rf /var/lib/docker /var/lib/containerd"
	default:
		return fmt.Errorf("unknown package manager %q", pkgMgr)
	}
	if d.exec.User() != "root" {
		cmd = "sudo sh -c " + ssh.ShellQuote(cmd)
	}
	return d.exec.RunQuiet(cmd)
}

// Stats returns a one-shot snapshot of container resource usage.
func (d *Docker) Stats(format string) (string, error) {
	cmd := fmt.Sprintf("%s stats --no-stream --format %s 2>/dev/null", d.bin(), ssh.ShellQuote(format))
	return d.exec.Run(cmd)
}

// Exec runs a command inside a running container.
func (d *Docker) Exec(container, cmd string) (string, error) {
	return d.exec.Run(fmt.Sprintf("%s exec %s sh -c %s", d.bin(), ssh.ShellQuote(container), ssh.ShellQuote(cmd)))
}

// ExecStream runs a command inside a running container, streaming its output.
// Used for release commands, where a migration can run for minutes and the
// operator needs to see progress rather than a frozen spinner.
func (d *Docker) ExecStream(container, cmd string, w io.Writer) error {
	// 2>&1 so failing migrations report why: docker exec sends the command's
	// stderr to our stderr, which Stream would otherwise drop.
	full := fmt.Sprintf("%s exec %s sh -c %s 2>&1",
		d.bin(), ssh.ShellQuote(container), ssh.ShellQuote(cmd))
	return d.exec.Stream(full, w)
}

// CopyTo copies a file on the server into a container.
func (d *Docker) CopyTo(container, src, dst string) error {
	return d.exec.RunQuiet(fmt.Sprintf("%s cp %s %s:%s", d.bin(), ssh.ShellQuote(src), ssh.ShellQuote(container), ssh.ShellQuote(dst)))
}

// NamedVolumes lists the named volumes mounted in a container.
func (d *Docker) NamedVolumes(container string) ([]string, error) {
	out, err := d.exec.Run(fmt.Sprintf(
		`%s inspect -f '{{range .Mounts}}{{if eq .Type "volume"}}{{.Name}}{{"\n"}}{{end}}{{end}}' %s`,
		d.bin(), ssh.ShellQuote(container),
	))
	return strings.Fields(out), err
}

// Build builds an image from a build context directory on the remote server.
func (d *Docker) Build(contextDir, dockerfile, tag string, w io.Writer) error {
	cmd := fmt.Sprintf("DOCKER_BUILDKIT=1 %s build -t %s -f %s %s", d.bin(), ssh.ShellQuote(tag), ssh.ShellQuote(dockerfile), ssh.ShellQuote(contextDir))
	return d.exec.Stream(cmd, w)
}

// BuildPull builds an image, always pulling a newer base layer if available.
// Used for security refreshes where the cached base image must not be reused.
func (d *Docker) BuildPull(contextDir, dockerfile, tag string, w io.Writer) error {
	cmd := fmt.Sprintf("DOCKER_BUILDKIT=1 %s build --pull -t %s -f %s %s", d.bin(), ssh.ShellQuote(tag), ssh.ShellQuote(dockerfile), ssh.ShellQuote(contextDir))
	return d.exec.Stream(cmd, w)
}

// ImageOf returns the image a container was created from, or "" if the
// container does not exist.
func (d *Docker) ImageOf(container string) string {
	out, _ := d.exec.Run(fmt.Sprintf("%s inspect -f '{{.Config.Image}}' %s 2>/dev/null || true", d.bin(), ssh.ShellQuote(container)))
	return strings.TrimSpace(out)
}

// LoadImage loads a Docker image by streaming a tar archive into docker load.
func (d *Docker) LoadImage(r io.Reader) (string, error) {
	return d.exec.StreamInput(d.bin()+" load", r)
}

// LoadImageGzipped loads a gzip-compressed Docker image from a reader.
// The stream is decompressed server-side before being piped into docker load.
func (d *Docker) LoadImageGzipped(r io.Reader) (string, error) {
	return d.exec.StreamInput("gunzip | "+d.bin()+" load", r)
}

// Tag tags a Docker image.
func (d *Docker) Tag(src, dst string) error {
	return d.exec.RunQuiet(fmt.Sprintf("%s tag %s %s", d.bin(), ssh.ShellQuote(src), ssh.ShellQuote(dst)))
}

// CopyVolume copies data between a Docker volume and a host path.
func (d *Docker) CopyVolume(volumeName, hostPath string) error {
	return d.exec.RunQuiet(fmt.Sprintf(
		"%s run --rm -v %s:/src -v %s:/dst alpine cp -a /src/. /dst/",
		d.bin(), ssh.ShellQuote(volumeName), ssh.ShellQuote(hostPath),
	))
}

// RunningContainers returns a list of running container names (excluding neo-managed ones).
func (d *Docker) RunningContainers() []string {
	out, err := d.exec.Run(d.bin() + ` ps --format '{{.Names}}' 2>/dev/null`)
	if err != nil || strings.TrimSpace(out) == "" {
		return nil
	}
	var result []string
	for _, name := range strings.Split(strings.TrimSpace(out), "\n") {
		name = strings.TrimSpace(name)
		if name != "" {
			result = append(result, name)
		}
	}
	return result
}

// StopAll stops all currently running containers.
func (d *Docker) StopAll(names []string) error {
	if len(names) == 0 {
		return nil
	}
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = ssh.ShellQuote(n)
	}
	_, err := d.exec.Run(d.bin() + " stop " + strings.Join(quoted, " "))
	return err
}
