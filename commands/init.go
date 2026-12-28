package commands

import (
	"fmt"
	"math/rand"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/spf13/cobra"
	"github.com/vxero/neo/internal/config"
	"github.com/vxero/neo/internal/remote"
	"github.com/vxero/neo/internal/ssh"
	"github.com/vxero/neo/internal/state"
	"github.com/vxero/neo/internal/ui"
)

func newInitCmd() *cobra.Command {
	var name, key string

	cmd := &cobra.Command{
		Use:   "init <user@host>",
		Short: "Set up a server for neo",
		Long: `Sets up a fresh server over SSH so you can deploy to it. In order, neo:

  1. checks the server and its operating system
  2. updates system packages and adds swap on small servers
  3. installs Docker
  4. starts the Caddy web proxy (HTTP, HTTPS and free SSL certificates)
  5. saves the server to your local config

It is safe to run again if a step fails: finished steps are kept, and so are any
apps already on the server.`,
		Example: `  neo init root@203.0.113.10
  neo init root@203.0.113.10 --name production
  neo init ubuntu@203.0.113.10 --key ~/.ssh/my_key`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return fmt.Errorf("tell neo which server to set up, for example:\n\n  neo init root@203.0.113.10")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runInit(args[0], name, key)
		},
	}

	cmd.Flags().StringVar(&name, "name", "", "server name (default: derived from host)")
	cmd.Flags().StringVarP(&key, "key", "i", "", "path to SSH private key file")
	return cmd
}

// runInit sets up a server. With keyPath only that SSH key is offered first and
// no password is asked for; without it neo uses any available key, or prompts.
func runInit(host, name, keyPath string) error {
	ui.PrintBanner(cliVersion)
	fmt.Printf("  Setting up %s\n", ui.Bold.Render(host))

	if name == "" {
		name = deriveServerName(host)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if existing, exists := cfg.Servers[name]; exists {
		title := fmt.Sprintf("Server %q is already configured. Run setup again?", name)
		if existing.Host != host {
			title = fmt.Sprintf("The name %q is already used for %s. Point it at %s instead?", name, existing.Host, host)
		}
		var proceed bool
		if err := huh.NewConfirm().Title(title).Value(&proceed).Run(); err != nil {
			return fmt.Errorf("server %q is already configured — use --name to add this one under another name", name)
		}
		if !proceed {
			return nil
		}
	}

	initStep(1, "Checking the server")
	exec, err := connectForInit(host, keyPath)
	if err != nil {
		return err
	}
	defer exec.Close()

	if keyPath == "" {
		// Deploy neo's managed key before the slower steps, so re-running init
		// after a failure doesn't ask for the password again.
		deployNeoKey(exec)
	}
	return setupServer(exec, cfg, name, host, keyPath)
}

const initSteps = 5

func initStep(n int, title string) {
	fmt.Printf("\n  %s %s\n", ui.Faint.Render(fmt.Sprintf("[%d/%d]", n, initSteps)), ui.Bold.Render(title))
}

// connectForInit opens the first SSH connection to a server and turns the ways
// it can fail into instructions the user can act on.
func connectForInit(host, keyPath string) (*ssh.Executor, error) {
	exec := ssh.New(host, 22)
	switch {
	case keyPath != "":
		keyData, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, fmt.Errorf("cannot read SSH key %s: %w", keyPath, err)
		}
		exec.PrivateKey = keyData
	case !ssh.HasKeyAuth():
		password, err := askSSHPassword("SSH password")
		if err != nil {
			return nil, fmt.Errorf("no SSH key found and no password given")
		}
		exec.Password = password
	}

	// No spinner here: verifying a new host key may need an answer from the user.
	err := connectWithBootRetry(exec)
	if err == nil {
		return exec, nil
	}

	msg := err.Error()
	switch {
	case isNetworkError(msg):
		return nil, networkUnreachableError(host, 22, err)
	case strings.Contains(msg, "HOST KEY HAS CHANGED"):
		return nil, err // already explains the fix
	case strings.Contains(msg, "connection aborted"), keyPath != "":
		return nil, fmt.Errorf("SSH connection failed: %w", err)
	}

	keyHint := fmt.Errorf("SSH login to %s failed: %w\n\n  If your key is not in ~/.ssh, pass it with:\n    neo init %s --key /path/to/key", host, err, host)
	if exec.Password != "" {
		return nil, keyHint
	}
	password, pErr := askSSHPassword("None of your SSH keys were accepted — enter the password")
	if pErr != nil {
		return nil, keyHint
	}
	exec.Password = password
	if err := exec.Connect(); err != nil {
		return nil, fmt.Errorf("SSH login to %s failed: %w\n\n  If your key is not in ~/.ssh, pass it with:\n    neo init %s --key /path/to/key", host, err, host)
	}
	return exec, nil
}

func askSSHPassword(title string) (string, error) {
	var password string
	err := huh.NewInput().Title(title).EchoMode(huh.EchoModePassword).Value(&password).Run()
	if err == nil && password == "" {
		err = fmt.Errorf("no password given")
	}
	return password, err
}

// isNetworkError reports whether errStr is a network-level SSH failure (the TCP
// connection could not be established) rather than an auth or host-key problem.
// These fail before authentication, so a password prompt or --key hint is useless.
func isNetworkError(errStr string) bool {
	for _, p := range []string{
		"connection refused",
		"i/o timeout",
		"connection timed out",
		"no route to host",
		"network is unreachable",
		"no such host",
	} {
		if strings.Contains(errStr, p) {
			return true
		}
	}
	return false
}

// isBootingError is the subset of network errors that retrying may resolve —
// typically a freshly provisioned cloud server whose sshd is not up yet. DNS
// failures ("no such host") are excluded because retrying rarely helps.
func isBootingError(errStr string) bool {
	for _, p := range []string{
		"connection refused",
		"i/o timeout",
		"connection timed out",
		"no route to host",
		"network is unreachable",
	} {
		if strings.Contains(errStr, p) {
			return true
		}
	}
	return false
}

// connectWithBootRetry attempts the SSH connection, retrying for up to ~75s when
// the failure looks like a still-booting server (connection refused, etc.). The
// first attempt and every retry run without a spinner active so host-key prompts
// can read stdin cleanly. Non-network errors (auth, host-key mismatch) return
// immediately for the caller's specialized handling.
func connectWithBootRetry(exec *ssh.Executor) error {
	err := exec.Connect()
	if err == nil || !isBootingError(err.Error()) {
		return err
	}

	fmt.Println("  Server refused the connection — it may still be booting. Retrying for up to 75s...")
	deadline := time.Now().Add(75 * time.Second)
	for time.Now().Before(deadline) {
		spin := ui.NewSpinner("Waiting for server SSH...")
		spin.Start()
		time.Sleep(5 * time.Second)
		spin.Stop()

		err = exec.Connect()
		if err == nil || !isBootingError(err.Error()) {
			return err
		}
	}
	return err
}

// networkUnreachableError builds an actionable message for a network-level SSH
// failure — pointing at the real causes (boot, firewall, wrong host) instead of
// misleading the user toward SSH keys or passwords.
func networkUnreachableError(host string, port int, err error) error {
	target := extractIP(host)
	if target == "" {
		target = host
	}
	return fmt.Errorf("cannot reach %s:%d over SSH: %w\n\n"+
		"  This is a network error, not an auth problem. Check:\n"+
		"    - the server is running and finished booting\n"+
		"    - port %d is open (no firewall / cloud security-group block)\n"+
		"    - the host/IP is correct\n\n"+
		"  Verify from your machine:  nc -vz %s %d",
		target, port, err, port, target, port)
}

// setupServer performs the shared server initialization after SSH is connected.
func setupServer(exec *ssh.Executor, cfg *config.Config, name, host, keyPath string) error {
	// Detect OS
	osInfo, _ := exec.Run("cat /etc/os-release | grep PRETTY_NAME | cut -d'\"' -f2")
	osID, _ := exec.Run("cat /etc/os-release | grep '^ID=' | cut -d'=' -f2")
	osVersionID, _ := exec.Run("cat /etc/os-release | grep '^VERSION_ID=' | cut -d'=' -f2 | tr -d '\"'")
	memInfo, _ := exec.Run("free -h | awk '/Mem:/{print $2}'")
	totalRAMMBStr, _ := exec.Run("free -m | awk '/Mem:/{print $2}'")
	totalRAMMB, _ := strconv.Atoi(strings.TrimSpace(totalRAMMBStr))
	cpuInfo, _ := exec.Run("nproc")

	// Validate OS — Ubuntu 24.04+, Debian, Fedora 39+, CentOS/RHEL/Alma/Rocky 9+ are supported
	if err := validateOS(osID, osVersionID, osInfo); err != nil {
		return err
	}

	ui.Success(fmt.Sprintf("Connected (%s, %s RAM, %s CPU)", osInfo, memInfo, cpuInfo))

	serverIP := extractIP(host)
	if serverIP == "" {
		serverIP, _ = exec.Run("curl -sf https://ifconfig.me")
	}

	initStep(2, "Preparing the system")
	prepareSystem(exec, osID, totalRAMMB)

	initStep(3, "Installing Docker")
	docker := remote.NewDocker(exec)
	if ok, err := ensureDocker(docker); err != nil || !ok {
		return err
	}
	dockerVer, _ := docker.Version()
	if err := docker.CreateNetwork(config.DockerNetwork); err != nil {
		return fmt.Errorf("create network: %w", err)
	}
	ui.Success(fmt.Sprintf("Docker %s ready", dockerVer))

	initStep(4, "Starting the web proxy (Caddy)")
	caddy := remote.NewCaddy(exec)
	if err := ensureCaddy(caddy); err != nil {
		return err
	}
	caddyVer, _ := caddy.Version()
	ui.Success(fmt.Sprintf("Caddy %s running", caddyVer))
	portsOpen := checkPortAccess(serverIP)

	initStep(5, "Saving")
	// Keeps existing state: running init again must not forget deployed apps.
	st, err := state.LoadOrInit(exec, serverIP)
	if err != nil {
		return fmt.Errorf("server state: %w", err)
	}
	if n := len(st.Apps); n > 0 {
		ui.Success(fmt.Sprintf("Kept %d app(s) already on this server", n))
	}

	// Page shown when someone opens the server's IP. Not fatal, and not wanted
	// on a server that was put in stealth mode.
	if serverIP != "" && !st.StealthMode {
		if err := caddy.AddWelcomePage(serverIP); err != nil {
			ui.Error(fmt.Sprintf("Welcome page not added: %s", err))
			ui.Info("Deploys still work. To try again, run neo stealth twice.")
		}
	}

	srv := config.Server{
		Name:          name,
		Host:          host,
		Port:          22,
		Key:           keyPath,
		InitializedAt: time.Now().UTC().Format(time.RFC3339),
	}
	cfg.AddServer(srv)
	if err := config.Save(cfg); err != nil {
		return fmt.Errorf("save config: %w", err)
	}
	ui.Success(fmt.Sprintf("Saved as %q in %s", name, config.Path()))

	card := ui.NewCard()
	card.Add(ui.Green.Render("✓") + " Server ready!")
	card.Blank()
	card.AddKV("Name", name)
	card.AddKV("Host", host)
	card.Blank()
	if !portsOpen {
		card.Add(ui.Yellow.Render("!") + " Open ports 80 and 443 in your firewall first.")
		card.Blank()
	}
	card.Add("Next, deploy a project that has a Dockerfile:")
	card.Add("  cd your-project")
	if cfg.Current == name {
		card.Add("  neo deploy")
	} else {
		card.Add("  neo deploy --server " + name)
	}
	card.Render()

	printStarRequest()
	return nil
}

// prepareSystem updates packages and adds swap. Neither is required for neo to
// work, so failures are reported and setup continues.
func prepareSystem(exec *ssh.Executor, osID string, totalRAMMB int) {
	run := func(cmd string) error {
		if exec.User() != "root" {
			cmd = "sudo sh -c " + ssh.ShellQuote(cmd)
		}
		return exec.RunQuiet(cmd)
	}

	spin := ui.NewSpinner("Updating system packages (this can take a few minutes)...")
	spin.Start()
	var err error
	if detectPackageManager(osID) == "dnf" {
		err = run("dnf upgrade -y -q")
	} else {
		// Fresh cloud VMs run cloud-init / unattended-upgrades on first boot,
		// which holds the dpkg lock. Make every apt call wait for it (up to 5 min)
		// instead of failing with "Could not get lock /var/lib/dpkg/lock-frontend".
		// Written to apt.conf.d so it also covers the Docker install script's own
		// apt-get calls (curl get.docker.com | sh), which is where init failed.
		run(`echo 'DPkg::Lock::Timeout "300";' > /etc/apt/apt.conf.d/99neo-lock-timeout`) //nolint:errcheck
		err = run("export DEBIAN_FRONTEND=noninteractive; apt-get update -qq && apt-get upgrade -y -qq")
	}
	spin.Stop()
	if err != nil {
		ui.Error(fmt.Sprintf("System packages were not updated: %s", err))
		ui.Info("Continuing — update them yourself later.")
	} else {
		ui.Success("System packages updated")
	}

	// Add swap if none exists — size based on total RAM, see swapSize.
	if swapInfo, _ := exec.Run("swapon --show --noheadings"); swapInfo != "" {
		return
	}
	swapGB := swapSize(totalRAMMB)
	if swapGB == 0 {
		return
	}
	spin = ui.NewSpinner(fmt.Sprintf("Configuring swap (%d GB)...", swapGB))
	spin.Start()
	err = run(fmt.Sprintf("fallocate -l %dG /swapfile && chmod 600 /swapfile && mkswap /swapfile && swapon /swapfile", swapGB))
	if err == nil {
		run("grep -q '^/swapfile ' /etc/fstab || echo '/swapfile none swap sw 0 0' >> /etc/fstab")                        //nolint:errcheck
		run("sysctl -w vm.swappiness=10; grep -q '^vm.swappiness' /etc/sysctl.conf || echo 'vm.swappiness=10' >> /etc/sysctl.conf") //nolint:errcheck
	}
	spin.Stop()
	if err != nil {
		ui.Info(fmt.Sprintf("Swap not added (%s) — continuing without it", err))
	} else {
		ui.Success(fmt.Sprintf("Swap enabled (%d GB)", swapGB))
	}
}

// ensureDocker installs Docker, or checks with the user before stopping
// containers neo did not create. Returns false when the user cancels.
func ensureDocker(docker *remote.Docker) (bool, error) {
	if !docker.IsInstalled() {
		spin := ui.NewSpinner("Installing Docker...")
		spin.Start()
		err := docker.Install()
		spin.Stop()
		if err != nil {
			return false, fmt.Errorf("install docker: %w", err)
		}
		// The install is `curl | sh`, which succeeds even when the download fails.
		if !docker.IsInstalled() {
			return false, fmt.Errorf("Docker did not install — check that the server can reach %s, then run neo init again", config.DockerInstallURL())
		}
		return true, nil
	}

	others := foreignContainers(docker.RunningContainers())
	if len(others) == 0 {
		return true, nil
	}
	fmt.Println("  " + ui.Yellow.Render("⚠  This server is already running containers that neo did not create:"))
	for _, name := range others {
		fmt.Println("     " + ui.Faint.Render("•") + " " + name)
	}
	var confirm bool
	huh.NewConfirm().
		Title("Stop these containers and continue?").
		Value(&confirm).
		Run() //nolint:errcheck
	if !confirm {
		ui.Info("Cancelled. Nothing was stopped. Run neo init again when ready.")
		return false, nil
	}
	spin := ui.NewSpinner("Stopping existing containers...")
	spin.Start()
	err := docker.StopAll(others)
	spin.Stop()
	if err != nil {
		return false, fmt.Errorf("stop existing containers: %w", err)
	}
	ui.Success("Existing containers stopped")
	return true, nil
}

// foreignContainers drops neo's own containers, so running init again doesn't
// offer to stop the proxy, apps and databases it is managing.
func foreignContainers(names []string) []string {
	var out []string
	for _, n := range names {
		if n == remote.CaddyContainer || strings.HasPrefix(n, config.AppContainerPrefix) || strings.HasPrefix(n, config.SvcContainerPrefix) {
			continue
		}
		out = append(out, n)
	}
	return out
}

func ensureCaddy(caddy *remote.Caddy) error {
	if caddy.IsRunning() {
		return lockCaddyAdmin(caddy)
	}
	if conflict := caddy.CheckPortConflict(); conflict != "" {
		return fmt.Errorf("port conflict: %s — please free ports 80 and 443, then run neo init again", conflict)
	}
	spin := ui.NewSpinner("Starting Caddy...")
	spin.Start()
	defer spin.Stop()
	var err error
	if caddy.Exists() {
		err = caddy.Start()
	} else {
		err = caddy.StartContainer()
	}
	if err != nil {
		return fmt.Errorf("start caddy: %w", err)
	}
	if err := caddy.WaitReady(20 * time.Second); err != nil {
		return fmt.Errorf("Caddy started but is not answering: %w", err)
	}
	return lockCaddyAdmin(caddy)
}

// deriveServerName extracts a short name from the host string.
func deriveServerName(host string) string {
	parts := strings.SplitN(host, "@", 2)
	h := host
	if len(parts) == 2 {
		h = parts[1]
	}

	if strings.Contains(h, ".") && !isIP(h) {
		return strings.SplitN(h, ".", 2)[0]
	}

	// For bare IP addresses, combine a random word with the last octet
	if isIP(h) {
		parts := strings.Split(h, ".")
		words := []string{
			"amber", "arctic", "atlas", "aurora", "azure",
			"blaze", "bold", "breeze", "bright", "brisk",
			"calm", "cedar", "cinder", "cipher", "cobalt",
			"coral", "cosmic", "crimson", "crystal", "cyber",
			"delta", "dune", "dusk", "dynamic", "eager",
			"echo", "ember", "epic", "falcon", "fiery",
			"flint", "flux", "frosty", "gale", "ghost",
			"glacial", "glitch", "glow", "golden", "granite",
			"haze", "hazy", "hollow", "indigo", "inferno",
			"iris", "iron", "ivory", "jade", "jolly",
			"keen", "kindle", "lunar", "lush", "lyric",
			"maple", "marble", "marine", "mellow", "metro",
			"mint", "misty", "mystic", "nebula", "nimble",
			"noble", "north", "nova", "oak", "obsidian",
			"ocean", "olive", "omega", "onyx", "opal",
			"orbit", "peak", "pine", "pixel", "plasma",
			"polar", "prism", "proud", "pulse", "quartz",
			"quick", "quill", "radiant", "rapid", "raven",
			"rebel", "ridge", "ripple", "rosy", "royal",
			"rustic", "sage", "salty", "sapphire", "serene",
			"shadow", "silver", "slate", "sleek", "solar",
			"sonic", "spark", "stellar", "storm", "summit",
			"swift", "teal", "terra", "titan", "topaz",
			"turbo", "twilight", "ultra", "urban", "vale",
			"velvet", "venture", "verdant", "vivid", "void",
			"volt", "vortex", "warm", "wave", "wild",
			"winter", "wolf", "xenon", "yonder", "zenith",
			"zephyr", "zero", "zesty",
		}
		return words[rand.Intn(len(words))] + "-" + parts[len(parts)-1]
	}

	return "production"
}

// extractIP extracts an IP from "user@ip" format.
func extractIP(host string) string {
	parts := strings.SplitN(host, "@", 2)
	h := host
	if len(parts) == 2 {
		h = parts[1]
	}
	if isIP(h) {
		return h
	}
	return ""
}

// supportedOSMsg is the standard message listing supported operating systems.
const supportedOSMsg = "Neo supports Ubuntu 24.04+, Debian, Fedora 39+, CentOS/RHEL/Alma/Rocky 9+."

// validateOS checks that the server runs a supported OS.
func validateOS(osID, versionID, prettyName string) error {
	osID = strings.TrimSpace(strings.ToLower(osID))
	versionID = strings.TrimSpace(versionID)

	switch osID {
	case "debian":
		return nil
	case "ubuntu":
		ver, err := strconv.ParseFloat(versionID, 64)
		if err != nil {
			return fmt.Errorf("unsupported OS: %s\n\n  %s\n  Detected Ubuntu but could not parse version %q.", prettyName, supportedOSMsg, versionID)
		}
		if ver < 24.04 {
			return fmt.Errorf("unsupported OS: %s\n\n  %s\n  Your Ubuntu version (%s) is too old — please upgrade to 24.04 or later.", prettyName, supportedOSMsg, versionID)
		}
		return nil
	case "fedora":
		ver, err := strconv.ParseFloat(versionID, 64)
		if err != nil {
			return fmt.Errorf("unsupported OS: %s\n\n  %s\n  Detected Fedora but could not parse version %q.", prettyName, supportedOSMsg, versionID)
		}
		if ver < 39 {
			return fmt.Errorf("unsupported OS: %s\n\n  %s\n  Your Fedora version (%s) is too old — please upgrade to 39 or later.", prettyName, supportedOSMsg, versionID)
		}
		return nil
	case "centos", "rhel", "almalinux", "rocky":
		ver, err := strconv.ParseFloat(versionID, 64)
		if err != nil {
			return fmt.Errorf("unsupported OS: %s\n\n  %s\n  Could not parse version %q.", prettyName, supportedOSMsg, versionID)
		}
		if ver < 9 {
			return fmt.Errorf("unsupported OS: %s\n\n  %s\n  Version %s is too old — please upgrade to 9 or later.", prettyName, supportedOSMsg, versionID)
		}
		return nil
	default:
		return fmt.Errorf("unsupported OS: %s\n\n  %s\n  Please reinstall your server with a supported OS.", prettyName, supportedOSMsg)
	}
}

// detectPackageManager returns the package manager for the given OS ID.
func detectPackageManager(osID string) string {
	osID = strings.TrimSpace(strings.ToLower(osID))
	switch osID {
	case "fedora":
		return "dnf"
	case "centos", "rhel", "almalinux", "rocky":
		return "dnf" // CentOS 9+ / RHEL 9+ all use dnf
	default:
		return "apt"
	}
}

// isIP returns true if the string looks like an IP address.
func isIP(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return false
	}
	for _, p := range parts {
		if len(p) == 0 || len(p) > 3 {
			return false
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return false
			}
		}
	}
	return true
}

// swapSize returns the recommended swap size in GB for a server with the given
// total RAM in MB. Returns 0 when swap is not recommended (>8 GB RAM).
//
//   ≤ 2 048 MB  → 2 GB  (OOM protection on tiny VMs)
//   2 049–8 192 MB → 1× RAM rounded to nearest GB
//   > 8 192 MB  → 0 (skip — sufficient RAM)
func swapSize(ramMB int) int {
	if ramMB <= 0 {
		return 2 // safe default if detection fails
	}
	if ramMB <= 2048 {
		return 2
	}
	if ramMB <= 8192 {
		return (ramMB + 512) / 1024 // round to nearest GB
	}
	return 0
}

// checkPortAccess reports whether ports 80 and 443 are reachable from here.
func checkPortAccess(serverIP string) bool {
	if serverIP == "" {
		return true // unknown, so don't warn
	}
	allOpen := true
	for _, port := range []int{80, 443} {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", serverIP, port), 3*time.Second)
		if err != nil {
			allOpen = false
			ui.Error(fmt.Sprintf("Port %d is not reachable — check your firewall or cloud security group", port))
			continue
		}
		conn.Close()
		ui.Success(fmt.Sprintf("Port %d is open", port))
	}
	return allOpen
}

// deployNeoKey ensures neo's managed SSH key exists and is deployed to the server.
// Generates ~/.neo/neo_ed25519 on first run. Deploys the public key to the server's
// authorized_keys so all future connections use key auth automatically.
func deployNeoKey(exec *ssh.Executor) {
	pubKey, err := ssh.GenerateNeoKey()
	if err != nil {
		return
	}

	key := strings.TrimSpace(pubKey)
	cmd := fmt.Sprintf(
		`mkdir -p ~/.ssh && chmod 700 ~/.ssh && grep -qF %s ~/.ssh/authorized_keys 2>/dev/null || echo %s >> ~/.ssh/authorized_keys && chmod 600 ~/.ssh/authorized_keys`,
		ssh.ShellQuote(key), ssh.ShellQuote(key),
	)
	if err := exec.RunQuiet(cmd); err == nil {
		ui.Success("SSH key deployed — future connections won't need a password")
	}
}
