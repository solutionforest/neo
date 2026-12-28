package state

import (
	"encoding/json"
	"fmt"

	"github.com/vxero/neo/internal/ssh"
)

const RemotePath = "/etc/neo/state.json"

// AppService represents a bundled service for an app (legacy, kept for backwards compat).
type AppService struct {
	Image       string `json:"image"`
	ContainerID string `json:"container_id,omitempty"`
}

// SharedService represents a server-level shared service (e.g., one MySQL for many apps).
type SharedService struct {
	Name        string            `json:"name"`
	Image       string            `json:"image"`
	Status      string            `json:"status"` // "running", "stopped"
	ContainerID string            `json:"container_id,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Volumes     map[string]string `json:"volumes,omitempty"` // volumeName: containerPath
	Port        int               `json:"port,omitempty"`
	DefaultDB   string            `json:"default_db,omitempty"`  // auto-created database name
	LinkedApps  map[string]Link   `json:"linked_apps,omitempty"` // appName → link details
	CreatedAt   string            `json:"created_at"`
}

// Link describes how a shared service is connected to an app.
type Link struct {
	Database string            `json:"database,omitempty"` // database created for this app
	User     string            `json:"user,omitempty"`     // user created for this app
	EnvVars  map[string]string `json:"env_vars,omitempty"` // injected into the app
}

// Deployment records which build of an app is running. Without it the only
// evidence of what was deployed is an image timestamp, which answers "when"
// and never "what" — two deploys of different commits look identical.
type Deployment struct {
	ID          string `json:"id"`                     // 20260818-045536-a1b2c3d
	Commit      string `json:"commit,omitempty"`       // full git sha
	ShortCommit string `json:"short_commit,omitempty"` // 7-char sha, for display
	Branch      string `json:"branch,omitempty"`
	Tag         string `json:"tag,omitempty"`   // git describe --tags, when the commit is tagged
	Dirty       bool   `json:"dirty,omitempty"` // built from a tree with uncommitted changes
	Image       string `json:"image,omitempty"`
	DeployedAt  string `json:"deployed_at"`
	DeployedBy  string `json:"deployed_by,omitempty"` // user@host of the machine that deployed
	// EnvDigest fingerprints the environment this build ran with, so the same
	// commit deployed twice with different config is distinguishable. NEO_*
	// variables are excluded: they change every deploy and would make every
	// digest unique, defeating the point.
	EnvDigest string `json:"env_digest,omitempty"`
}

// Describe renders a deployment for a table or summary line: the tag when the
// commit is tagged, otherwise the short sha, marked when the tree was dirty.
func (d *Deployment) Describe() string {
	if d == nil {
		return ""
	}
	var out string
	switch {
	case d.Tag != "" && d.ShortCommit != "":
		out = d.Tag + " (" + d.ShortCommit + ")"
	case d.Tag != "":
		out = d.Tag
	case d.ShortCommit != "":
		out = d.ShortCommit
	default:
		return d.ID
	}
	if d.Dirty {
		out += " *"
	}
	return out
}

// VolumeInfo describes a volume and its optional host mount.
type VolumeInfo struct {
	ContainerPath string  `json:"container_path"`
	Mount         *string `json:"mount"`
}

// HealthCheck represents Docker health check configuration stored in state.
type HealthCheck struct {
	Cmd         string `json:"cmd"`
	Interval    string `json:"interval,omitempty"`
	Timeout     string `json:"timeout,omitempty"`
	Retries     int    `json:"retries,omitempty"`
	StartPeriod string `json:"start_period,omitempty"`
	Path        string `json:"path,omitempty"` // HTTP path for post-deploy check; persisted across redeploys
}

// AppWorker represents a background worker container for an app.
type AppWorker struct {
	Command     string `json:"command"`
	ContainerID string `json:"container_id,omitempty"`
	Status      string `json:"status"`
	Restart     string `json:"restart,omitempty"`
}

// AppSidecar represents a sidecar container for an app.
type AppSidecar struct {
	Image   string            `json:"image"`
	Volumes map[string]string `json:"volumes,omitempty"` // volumeName: containerPath
	Env     map[string]string `json:"env,omitempty"`
	Command string            `json:"command,omitempty"`
	Status  string            `json:"status"`
	Restart string            `json:"restart,omitempty"`
	Health  *HealthCheck      `json:"health,omitempty"`
}

// App represents an installed application on the server.
type App struct {
	Name         string                `json:"name"`
	Image        string                `json:"image"`
	Domain       string                `json:"domain"`                  // primary domain (backward compat)
	ExtraDomains []string              `json:"extra_domains,omitempty"` // additional domains
	HTTPOnly     bool                  `json:"http_only,omitempty"`     // true = HTTP, false = HTTPS (default)
	EdgeHTTPS    bool                  `json:"edge_https,omitempty"`    // true = HTTP origin behind HTTPS edge proxy
	Status       string                `json:"status"`
	ContainerID  string                `json:"container_id,omitempty"`
	InternalPort int                   `json:"internal_port"`
	Volumes      map[string]VolumeInfo `json:"volumes,omitempty"`
	Env          map[string]string     `json:"env,omitempty"`
	Services     map[string]AppService `json:"services,omitempty"`
	Workers      map[string]AppWorker  `json:"workers,omitempty"`
	Sidecars     map[string]AppSidecar `json:"sidecars,omitempty"`
	Restart      string                `json:"restart,omitempty"`
	Command      string                `json:"command,omitempty"` // overrides the image CMD; persisted so env-only restarts keep it
	Health       *HealthCheck          `json:"health,omitempty"`
	BasicAuth    *AppBasicAuth         `json:"basic_auth,omitempty"` // HTTP basic auth at the Caddy proxy layer; persisted so route rebuilds preserve it
	Scale        int                   `json:"scale,omitempty"`      // number of replicas; 0 or 1 means single-container mode
	Strategy     string                `json:"strategy,omitempty"`   // "" = blue-green, "recreate" = stop old before starting new
	Hostname     string                `json:"hostname,omitempty"`   // fixed container hostname; persisted so every recreate path keeps it
	Deployment   *Deployment           `json:"deployment,omitempty"` // which build is running
	InstalledAt  string                `json:"installed_at"`
}

// AppBasicAuth is the persisted HTTP basic auth config for an app. It lives in
// state (not just .neo.yml) so state-driven route rebuilds — neo domain,
// neo caddy update — can reapply auth instead of silently dropping it.
type AppBasicAuth struct {
	User     string   `json:"user"`
	Password string   `json:"password"` // plaintext, like the service passwords already stored in state
	Bypass   []string `json:"bypass,omitempty"`
}

// AllDomains returns all domains for this app: primary first, then extras.
// Returns nil if no domain is configured.
func (a App) AllDomains() []string {
	if a.Domain == "" {
		return nil
	}
	return append([]string{a.Domain}, a.ExtraDomains...)
}

// AddDomain adds a domain to the app without removing existing ones.
// If no primary domain is set, the new domain becomes primary.
func (a *App) AddDomain(domain string) {
	if a.Domain == "" {
		a.Domain = domain
		return
	}
	// Avoid duplicates
	for _, d := range a.AllDomains() {
		if d == domain {
			return
		}
	}
	a.ExtraDomains = append(a.ExtraDomains, domain)
}

// RemoveDomain removes a domain from the app.
// If the primary domain is removed, the first extra domain is promoted.
func (a *App) RemoveDomain(domain string) {
	if a.Domain == domain {
		if len(a.ExtraDomains) > 0 {
			a.Domain = a.ExtraDomains[0]
			a.ExtraDomains = a.ExtraDomains[1:]
		} else {
			a.Domain = ""
		}
		return
	}
	filtered := a.ExtraDomains[:0]
	for _, d := range a.ExtraDomains {
		if d != domain {
			filtered = append(filtered, d)
		}
	}
	a.ExtraDomains = filtered
}

// DomainRedirect represents a server-level HTTP redirect managed by Caddy.
// No app or container is required — Caddy handles the redirect natively.
type DomainRedirect struct {
	From string `json:"from"` // source domain (e.g. "vxero.dev")
	To   string `json:"to"`   // destination URL (e.g. "https://vxero.com")
	Code int    `json:"code"` // 301 permanent or 302 temporary
}

// State is the remote server state stored at /etc/neo/state.json.
type State struct {
	Initialized       bool                      `json:"initialized"`
	ServerIP          string                    `json:"server_ip"`
	ServerArch        string                    `json:"server_arch,omitempty"`
	StealthMode       bool                      `json:"stealth_mode,omitempty"`
	FirewallInstalled bool                      `json:"firewall_installed,omitempty"`
	Apps              map[string]App            `json:"apps"`
	Services          map[string]SharedService  `json:"services,omitempty"`
	Redirects         map[string]DomainRedirect `json:"redirects,omitempty"`
	Connected         bool                      `json:"connected"`
	VxeroURL          string                    `json:"vxero_url,omitempty"`
	VxeroToken        string                    `json:"vxero_token,omitempty"`
}

// NewState returns an empty state.
func NewState() *State {
	return &State{
		Apps:      make(map[string]App),
		Services:  make(map[string]SharedService),
		Redirects: make(map[string]DomainRedirect),
	}
}

// Load reads the state from the remote server over SSH. It reads with elevation
// so it works whether we connect as root or a sudo-capable non-root user, since
// /etc/neo/state.json is root-owned.
func Load(exec *ssh.Executor) (*State, error) {
	data, err := exec.ReadFileElevated(RemotePath)
	if err != nil {
		return nil, fmt.Errorf("read remote state: %w", err)
	}

	st := NewState()
	if err := json.Unmarshal(data, st); err != nil {
		return nil, fmt.Errorf("parse remote state: %w", err)
	}
	if st.Apps == nil {
		st.Apps = make(map[string]App)
	}
	if st.Services == nil {
		st.Services = make(map[string]SharedService)
	}
	return st, nil
}

// Save writes the state to the remote server over SSH.
func Save(exec *ssh.Executor, st *State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}

	// Ensure /etc/neo exists with restrictive permissions. Elevate with sudo
	// when connected as a non-root (but sudo-capable) user, since /etc/neo is
	// root-owned.
	sudo := exec.SudoPrefix()
	exec.RunQuiet(sudo + "mkdir -p /etc/neo && " + sudo + "chmod 700 /etc/neo") //nolint:errcheck

	// WriteFileElevated stages the file in /tmp and sudo-moves it into place
	// for non-root users; for root it writes directly. Plain WriteFile would
	// fail with "permission denied" on the root-owned /etc/neo.
	return exec.WriteFileElevated(RemotePath, data, 0600)
}

// LoadOrInit returns the server's existing state, or creates an empty one when
// the server has none. A state file that exists but can't be read is an error:
// replacing it would lose the record of every app on the server.
func LoadOrInit(exec *ssh.Executor, serverIP string) (*State, error) {
	out, err := exec.Run(exec.SudoPrefix() + "test -e " + RemotePath + " && echo yes || echo no")
	if err != nil {
		return nil, fmt.Errorf("check for existing state: %w", err)
	}
	if out == "yes" {
		return Load(exec)
	}
	if err := Init(exec, serverIP); err != nil {
		return nil, err
	}
	return Load(exec)
}

// Init writes a new empty state to the remote server, replacing any existing one.
func Init(exec *ssh.Executor, serverIP string) error {
	st := NewState()
	st.Initialized = true
	st.ServerIP = serverIP
	return Save(exec, st)
}
