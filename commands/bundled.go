package commands

import (
	"fmt"
	"time"

	"github.com/vxero/neo/internal/config"
	"github.com/vxero/neo/internal/remote"
	"github.com/vxero/neo/internal/state"
	"github.com/vxero/neo/internal/ui"
)

// bundledServiceTimeout covers a database creating its files on first start.
const bundledServiceTimeout = 180 * time.Second

// bundledServices resolves the names in `bundled_services:` against the
// project's compose file.
func bundledServices(projectDir string, cfg *NeoConfig) (map[string]composeService, error) {
	if cfg == nil || len(cfg.BundledServices) == 0 {
		return nil, nil
	}
	path := findComposeFile(projectDir)
	if path == "" {
		return nil, fmt.Errorf("bundled_services: is set, but there is no docker-compose.yml in %s", projectDir)
	}
	cf, err := parseFullComposeFile(path)
	if err != nil {
		return nil, err
	}
	out := make(map[string]composeService, len(cfg.BundledServices))
	for _, name := range cfg.BundledServices {
		svc, ok := cf.Services[name]
		if !ok {
			return nil, fmt.Errorf("bundled service %q is not in %s", name, path)
		}
		if svc.Image == "" {
			return nil, fmt.Errorf("bundled service %q needs an image: in %s", name, path)
		}
		if sanitizeName(name) != name {
			return nil, fmt.Errorf("bundled service name %q may only use lowercase letters, digits and dashes", name)
		}
		out[name] = svc
	}
	return out, nil
}

// ensureBundledServices starts the databases an app was scaffolded with. Each
// one is created once and then left alone: unlike a sidecar it is not replaced
// on every deploy, which would run two copies on one data volume.
func ensureBundledServices(docker *remote.Docker, appName string, services map[string]composeService) (map[string]state.AppService, error) {
	out := make(map[string]state.AppService, len(services))
	for name, svc := range services {
		container := config.SvcContainer(appName, name)
		out[name] = state.AppService{Image: svc.Image}
		if docker.IsRunning(container) {
			continue
		}

		spin := ui.NewSpinner(fmt.Sprintf("Starting %s...", name))
		spin.Start()
		err := startBundledService(docker, container, svc)
		spin.Stop()
		if err != nil {
			return nil, fmt.Errorf("start %s: %w", name, err)
		}
		if !waitForHealthy(docker, container, parseComposePort(svc.Expose), bundledServiceTimeout) {
			return nil, fmt.Errorf("%s did not become ready — see: neo ssh, then docker logs %s", name, container)
		}
		ui.Success(fmt.Sprintf("%s ready", name))
	}
	return out, nil
}

func startBundledService(docker *remote.Docker, container string, svc composeService) error {
	if docker.ImageOf(container) != "" {
		return docker.Start(container)
	}
	if err := docker.Pull(svc.Image); err != nil {
		return err
	}
	var volumes []string
	for name, path := range parseComposeVolumeMounts(svc.Volumes) {
		volumes = append(volumes, name+":"+path)
	}
	_, err := docker.Run(remote.RunOpts{
		Name:    container,
		Image:   svc.Image,
		Network: config.DockerNetwork,
		Restart: restartPolicy(svc.Restart),
		Volumes: volumes,
		Env:     interpolateEnvValues(composeServiceEnv(svc)),
		Cmd:     parseComposeCommand(svc.Command),
	})
	return err
}
