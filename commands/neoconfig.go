package commands

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/vxero/neo/internal/state"
	"github.com/vxero/neo/internal/ui"
	"gopkg.in/yaml.v3"
)

// NeoHealth represents Docker health check configuration in .neo.yml.
type NeoHealth struct {
	Cmd         string `yaml:"cmd"`
	Interval    string `yaml:"interval,omitempty"`     // e.g. "30s"
	Timeout     string `yaml:"timeout,omitempty"`      // e.g. "10s"
	Retries     int    `yaml:"retries,omitempty"`      // e.g. 3
	StartPeriod string `yaml:"start_period,omitempty"` // e.g. "40s"
	Path        string `yaml:"path,omitempty"`         // HTTP path for post-deploy check; empty = disabled
}

// NeoWorker represents a background worker container in .neo.yml.
type NeoWorker struct {
	Command     string `yaml:"command"`
	HealthCheck string `yaml:"health_check,omitempty"` // optional health check command
	Restart     string `yaml:"restart,omitempty"`      // Docker restart policy
}

// SidecarBuild supports both string ("../path") and object ({context, dockerfile}) forms.
type SidecarBuild struct {
	Context    string `yaml:"context"`
	Dockerfile string `yaml:"dockerfile"`
}

// UnmarshalYAML allows SidecarBuild to parse from a string or an object.
func (b *SidecarBuild) UnmarshalYAML(unmarshal func(interface{}) error) error {
	// Try string first
	var s string
	if err := unmarshal(&s); err == nil {
		b.Context = s
		return nil
	}
	// Try object
	type raw struct {
		Context    string `yaml:"context"`
		Dockerfile string `yaml:"dockerfile"`
	}
	var r raw
	if err := unmarshal(&r); err != nil {
		return err
	}
	b.Context = r.Context
	b.Dockerfile = r.Dockerfile
	return nil
}

// NeoSidecar represents a sidecar container in .neo.yml.
// Sidecars run alongside the app on the same Docker network but have their own
// image (built from a Dockerfile or pulled from a registry). They are not
// exposed to the public via Caddy.
type NeoSidecar struct {
	Build   SidecarBuild      `yaml:"build,omitempty"`   // path or {context, dockerfile}
	Image   string            `yaml:"image,omitempty"`   // pre-built image (mutually exclusive with build)
	Volumes map[string]string `yaml:"volumes,omitempty"` // name: containerPath
	Env     map[string]string `yaml:"env,omitempty"`     // sidecar-specific env vars
	Command string            `yaml:"command,omitempty"` // override entrypoint/cmd
	Restart string            `yaml:"restart,omitempty"` // Docker restart policy
	Health  *NeoHealth        `yaml:"health,omitempty"`  // Docker health check
}

// NeoSSL represents custom SSL certificate configuration in .neo.yml.
type NeoSSL struct {
	Certificate string `yaml:"certificate"` // path to PEM certificate file (relative to .neo.yml)
	PrivateKey  string `yaml:"private_key"` // path to PEM private key file (relative to .neo.yml)
}

// HookCommands holds one or more shell commands for a deploy hook.
// Accepts both a single string and a list of strings in YAML.
type HookCommands []string

// UnmarshalYAML allows HookCommands to parse from a string or a list.
func (h *HookCommands) UnmarshalYAML(unmarshal func(interface{}) error) error {
	var single string
	if err := unmarshal(&single); err == nil {
		*h = HookCommands{single}
		return nil
	}
	var list []string
	if err := unmarshal(&list); err != nil {
		return err
	}
	*h = HookCommands(list)
	return nil
}

// CommandString is a container command that accepts both YAML forms:
//
//	command: php artisan octane:start        # string
//	command: ["sh", "-lc", "php artisan …"]  # list (docker-compose style)
//
// The list form is what people copy across from docker-compose.yml, so
// rejecting it would be a papercut for exactly the migration Neo is meant to
// smooth. Lists are joined with spaces and run through `sh -c`, matching how
// worker and sidecar commands already behave.
type CommandString string

func (c *CommandString) UnmarshalYAML(unmarshal func(interface{}) error) error {
	var single string
	if err := unmarshal(&single); err == nil {
		*c = CommandString(single)
		return nil
	}
	var list []string
	if err := unmarshal(&list); err != nil {
		return err
	}
	*c = CommandString(strings.Join(list, " "))
	return nil
}

// NeoHooks represents deploy lifecycle hooks in .neo.yml.
type NeoHooks struct {
	PreBuild   HookCommands `yaml:"pre_build,omitempty"`
	PostDeploy HookCommands `yaml:"post_deploy,omitempty"`
}

// NeoVolume represents a persistent volume declaration in .neo.yml.
// Supports flat string and structured object forms:
//
//	volumes:
//	  database: /var/www/html/database              # container path only (named volume)
//	  logs: /var/log/myapp:/var/log/app              # host:container (bind mount on server)
//	  storage:
//	    path: /var/www/html/storage                   # structured object
//	    mount: /mnt/data/storage                      # optional host mount path
type NeoVolume struct {
	Path  string `yaml:"path"`            // container path to mount
	Mount string `yaml:"mount,omitempty"` // optional host path on server (bind mount instead of named volume)
}

// UnmarshalYAML allows NeoVolume to parse from a string or an object.
// Flat strings with ":" are parsed as host:container bind mounts.
func (v *NeoVolume) UnmarshalYAML(unmarshal func(interface{}) error) error {
	var s string
	if err := unmarshal(&s); err == nil {
		if strings.Contains(s, ":") {
			parts := strings.SplitN(s, ":", 2)
			v.Mount = parts[0]
			v.Path = parts[1]
		} else {
			v.Path = s
		}
		return nil
	}
	type raw struct {
		Path  string `yaml:"path"`
		Mount string `yaml:"mount,omitempty"`
	}
	var r raw
	if err := unmarshal(&r); err != nil {
		return err
	}
	v.Path = r.Path
	v.Mount = r.Mount
	return nil
}

// NeoBasicAuth configures HTTP basic authentication for a deployment.
// Caddy handles auth at the proxy layer — the app container is unaffected.
type NeoBasicAuth struct {
	User     string   `yaml:"user"`
	Password string   `yaml:"password"`
	Bypass   []string `yaml:"bypass,omitempty"` // paths excluded from auth (e.g. /api/*)
}

// NeoDevConfig represents dev-only settings in .neo.yml.
// Used exclusively by `neo dev` and ignored during deploy.
type NeoDevConfig struct {
	EnvFile string            `yaml:"env_file,omitempty"` // dev-only env file (e.g. .env)
	Port    int               `yaml:"port,omitempty"`     // local port override
	Env     map[string]string `yaml:"env,omitempty"`      // dev-only env vars
	Volumes map[string]string `yaml:"volumes,omitempty"`  // volume-name → local-path or local:container
}

// NeoEnvironment represents a named deployment target in .neo.yml.
type NeoEnvironment struct {
	Name         string                `yaml:"name,omitempty"`    // override app/container name for this env
	Server       string                `yaml:"server,omitempty"`  // single server (use servers: for a group)
	Servers      []string              `yaml:"servers,omitempty"` // server group — deploy to all in parallel
	Domain       string                `yaml:"domain,omitempty"`  // single domain (backward compat)
	Domains      []string              `yaml:"domains,omitempty"` // multiple domains (takes precedence)
	Port         int                   `yaml:"port,omitempty"`
	HTTPS        *bool                 `yaml:"https,omitempty"`      // nil=default, true=HTTPS, false=HTTP-only
	EdgeHTTPS    bool                  `yaml:"edge_https,omitempty"` // HTTP origin behind HTTPS edge proxy (e.g. Cloudflare Flexible)
	Env          map[string]string     `yaml:"env,omitempty"`
	EnvFile      string                `yaml:"env_file,omitempty"`
	EnvEncrypted string                `yaml:"env_encrypted,omitempty"` // Laravel-encrypted env file (php artisan env:encrypt)
	Dockerfile   string                `yaml:"dockerfile,omitempty"`    // Dockerfile path for this environment (overrides top-level)
	Command      CommandString         `yaml:"command,omitempty"`       // override the app image CMD for this environment
	SSL          *NeoSSL               `yaml:"ssl,omitempty"`
	BasicAuth    *NeoBasicAuth         `yaml:"basic_auth,omitempty"` // HTTP basic auth at proxy layer
	Volumes      map[string]NeoVolume  `yaml:"volumes,omitempty"`    // environment-specific persistent volumes
	Workers      map[string]NeoWorker  `yaml:"workers,omitempty"`    // environment-specific workers (override top-level)
	Sidecars     map[string]NeoSidecar `yaml:"sidecars,omitempty"`   // environment-specific sidecars (override top-level)
	Restart      string                `yaml:"restart,omitempty"`    // Docker restart policy override
	Health       *NeoHealth            `yaml:"health,omitempty"`     // Docker health check override
	Hooks        *NeoHooks             `yaml:"hooks,omitempty"`      // deploy lifecycle hooks (override top-level)
	Release      HookCommands          `yaml:"release,omitempty"`    // commands run inside the new container before traffic switches
	Scale        int                   `yaml:"scale,omitempty"`      // number of app replicas (overrides top-level)
	Strategy     string                `yaml:"strategy,omitempty"`   // "blue-green" (default) or "recreate" (overrides top-level)
	Hostname     string                `yaml:"hostname,omitempty"`   // fixed container hostname (overrides top-level)
}

// NeoConfig represents a .neo.yml project configuration file.
type NeoConfig struct {
	Name           string            `yaml:"name,omitempty"`
	Server         string            `yaml:"server,omitempty"`
	Domain         string            `yaml:"domain,omitempty"`  // single domain (backward compat)
	Domains        []string          `yaml:"domains,omitempty"` // multiple domains (takes precedence)
	Port           int               `yaml:"port,omitempty"`
	HTTPS          *bool             `yaml:"https,omitempty"`      // nil=default, true=HTTPS, false=HTTP-only
	EdgeHTTPS      bool              `yaml:"edge_https,omitempty"` // HTTP origin behind HTTPS edge proxy (e.g. Cloudflare Flexible)
	SSL            *NeoSSL           `yaml:"ssl,omitempty"`
	BasicAuth      *NeoBasicAuth     `yaml:"basic_auth,omitempty"` // HTTP basic auth at proxy layer
	Env            map[string]string `yaml:"env,omitempty"`
	EnvFile        string            `yaml:"env_file,omitempty"`
	EnvEncrypted   string            `yaml:"env_encrypted,omitempty"` // Laravel-encrypted env file (php artisan env:encrypt); auto-detects .env.encrypted
	Command        CommandString     `yaml:"command,omitempty"`       // override the app image CMD (must be a long-running process)
	Dockerfile     string            `yaml:"dockerfile,omitempty"`    // Dockerfile path relative to project root (default: Dockerfile); --dockerfile overrides
	ComposeService string            `yaml:"compose_service,omitempty"`
	// BundledServices names compose services (databases) that belong to this app.
	// Deploy creates each once and keeps it running across redeploys.
	BundledServices []string                  `yaml:"bundled_services,omitempty"`
	Restart         string                    `yaml:"restart,omitempty"` // Docker restart policy (default: unless-stopped)
	Health          *NeoHealth                `yaml:"health,omitempty"`  // Docker health check
	Hooks           *NeoHooks                 `yaml:"hooks,omitempty"`
	Release         HookCommands              `yaml:"release,omitempty"` // commands run inside the new container before traffic switches
	Environments    map[string]NeoEnvironment `yaml:"environments,omitempty"`
	Workers         map[string]NeoWorker      `yaml:"workers,omitempty"`
	Sidecars        map[string]NeoSidecar     `yaml:"sidecars,omitempty"`
	Volumes         map[string]NeoVolume      `yaml:"volumes,omitempty"`
	Dev             *NeoDevConfig             `yaml:"dev,omitempty"`      // dev-only settings for `neo dev`
	Scale           int                       `yaml:"scale,omitempty"`    // number of app replicas (default: 1)
	Strategy        string                    `yaml:"strategy,omitempty"` // "blue-green" (default) or "recreate" for stateful apps
	Hostname        string                    `yaml:"hostname,omitempty"` // fixed container hostname (default: app name under recreate)
}

// ReleaseCommands returns the release commands to run inside the new container,
// nil-safe so callers don't need to guard on the config existing.
func (c *NeoConfig) ReleaseCommands() HookCommands {
	if c == nil {
		return nil
	}
	return c.Release
}

// EffectiveServers returns the full list of servers for this environment.
// If servers: (plural) is set it takes precedence; otherwise server: (singular) is wrapped in a slice.
// Returns nil when neither is set (caller falls back to global current server).
func (e *NeoEnvironment) EffectiveServers() []string {
	if len(e.Servers) > 0 {
		return e.Servers
	}
	if e.Server != "" {
		return []string{e.Server}
	}
	return nil
}

// PrimaryDomain returns the first configured domain: domains[0] > domain > "".
func (c *NeoConfig) PrimaryDomain() string {
	if len(c.Domains) > 0 {
		return c.Domains[0]
	}
	return c.Domain
}

// ExtraConfigDomains returns additional domains from the domains: list (all except the first).
func (c *NeoConfig) ExtraConfigDomains() []string {
	if len(c.Domains) > 1 {
		return c.Domains[1:]
	}
	return nil
}

// loadNeoConfig reads .neo.yml from the given project directory.
// Returns nil if the file doesn't exist (not an error).
func loadNeoConfig(projectDir string) (*NeoConfig, error) {
	data, err := os.ReadFile(filepath.Join(projectDir, ".neo.yml"))
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
		// Fall back to the .neo.yaml spelling. Reading only .neo.yml silently
		// ignored a .neo.yaml, so its server:/domain:/env: were dropped and the
		// deploy went to the default server with no route — a confusing failure.
		altData, altErr := os.ReadFile(filepath.Join(projectDir, ".neo.yaml"))
		if altErr != nil {
			return nil, nil // neither spelling present: config is optional
		}
		data = altData
	}

	var cfg NeoConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}

	return &cfg, nil
}

// loadDeployEnvFiles loads the file-based env sources declared in .neo.yml for
// a deploy: the encrypted env file (env_encrypted: or an auto-detected
// .env.encrypted) first, then env_file: on top. Callers apply the result over
// docker-compose values and under .neo.yml env:.
//
// A missing or unreadable env_file is skipped silently (long-standing
// behaviour), but a failure to decrypt is fatal — deploying an app without the
// secrets it expects is worse than stopping.
func loadDeployEnvFiles(projectDir, appID string, neoConfig *NeoConfig, envKeyFlag string, allowPrompt bool) (map[string]string, error) {
	env := make(map[string]string)

	encEnv, err := loadDeployEncryptedEnv(projectDir, appID, neoConfig, envKeyFlag, allowPrompt)
	if err != nil {
		return nil, err
	}
	if len(encEnv) > 0 {
		for k, v := range encEnv {
			env[k] = v
		}
		ui.Info(fmt.Sprintf("Loaded %d env vars from the encrypted env file", len(encEnv)))
	}

	if neoConfig != nil && neoConfig.EnvFile != "" {
		envFilePath := neoConfig.EnvFile
		if !filepath.IsAbs(envFilePath) {
			envFilePath = filepath.Join(projectDir, envFilePath)
		}
		fileEnv, err := parseEnvFile(envFilePath)
		for k, v := range fileEnv {
			env[k] = v
		}
		// A missing env_file stays non-fatal (long-standing behaviour), but a
		// file that exists and failed to parse must not be dropped in silence —
		// that used to lose every variable in it.
		if err != nil && !os.IsNotExist(errors.Unwrap(err)) {
			ui.Error(fmt.Sprintf("env_file %s: %s", neoConfig.EnvFile, err))
		}
	}

	return env, nil
}

// ResolvedVolume represents a volume from .neo.yml after config resolution,
// before mode-specific formatting (dev bind-mount vs deploy named volume).
type ResolvedVolume struct {
	Name          string // short name from .neo.yml key (e.g. "database")
	ContainerPath string // container mount point (e.g. "/var/www/html/database")
	Mount         string // optional host mount path (bind mount instead of named volume)
}

// resolveConfigVolumes extracts the canonical volume list from neoConfig.Volumes.
// Returns nil if neoConfig is nil or has no volumes.
func resolveConfigVolumes(neoConfig *NeoConfig) []ResolvedVolume {
	if neoConfig == nil || len(neoConfig.Volumes) == 0 {
		return nil
	}
	vols := make([]ResolvedVolume, 0, len(neoConfig.Volumes))
	for name, vol := range neoConfig.Volumes {
		vols = append(vols, ResolvedVolume{
			Name:          name,
			ContainerPath: vol.Path,
			Mount:         vol.Mount,
		})
	}
	return vols
}

// volumesFromState reconstructs Docker volume mount strings from stored state.
// Used by deploy (redeploy/env-only), manage, and other commands that restart containers.
func volumesFromState(stateVolumes map[string]state.VolumeInfo) []string {
	var vols []string
	for name, vol := range stateVolumes {
		if vol.Mount != nil {
			vols = append(vols, fmt.Sprintf("%s:%s", *vol.Mount, vol.ContainerPath))
		} else {
			vols = append(vols, fmt.Sprintf("%s:%s", name, vol.ContainerPath))
		}
	}
	return vols
}

// buildDeployVolumes resolves volumes for deploy mode.
// On redeploy (existing != nil), starts from existing state volumes and adds new ones from config.
// On first deploy (existing == nil), creates named Docker volumes from config.
// Returns volume mount strings and a VolumeInfo map for state persistence.
func buildDeployVolumes(appName string, neoConfig *NeoConfig, existing *state.App) ([]string, map[string]state.VolumeInfo) {
	declaredVolumes := make(map[string]state.VolumeInfo)
	var volumes []string

	if existing != nil {
		// Redeploy: start from state
		volumes = volumesFromState(existing.Volumes)
		for name, vol := range existing.Volumes {
			declaredVolumes[name] = vol
		}
		// Add any new volumes from config that weren't in previous state
		for _, rv := range resolveConfigVolumes(neoConfig) {
			volName := appName + "-" + rv.Name
			if _, exists := existing.Volumes[volName]; !exists {
				if rv.Mount != "" {
					// Bind mount on server
					volumes = append(volumes, fmt.Sprintf("%s:%s", rv.Mount, rv.ContainerPath))
					mountStr := rv.Mount
					declaredVolumes[volName] = state.VolumeInfo{ContainerPath: rv.ContainerPath, Mount: &mountStr}
				} else {
					volumes = append(volumes, fmt.Sprintf("%s:%s", volName, rv.ContainerPath))
					declaredVolumes[volName] = state.VolumeInfo{ContainerPath: rv.ContainerPath}
				}
			}
		}
	} else {
		// First deploy
		for _, rv := range resolveConfigVolumes(neoConfig) {
			volName := appName + "-" + rv.Name
			if rv.Mount != "" {
				// Bind mount on server
				volumes = append(volumes, fmt.Sprintf("%s:%s", rv.Mount, rv.ContainerPath))
				mountStr := rv.Mount
				declaredVolumes[volName] = state.VolumeInfo{ContainerPath: rv.ContainerPath, Mount: &mountStr}
			} else {
				// Named Docker volume
				volumes = append(volumes, fmt.Sprintf("%s:%s", volName, rv.ContainerPath))
				declaredVolumes[volName] = state.VolumeInfo{ContainerPath: rv.ContainerPath}
			}
		}
	}

	return volumes, declaredVolumes
}

// saveNeoConfig writes the config back to .neo.yml in the given directory.
func saveNeoConfig(projectDir string, cfg *NeoConfig) error {
	path := filepath.Join(projectDir, ".neo.yml")
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}
