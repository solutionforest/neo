package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/spf13/cobra"
	"github.com/vxero/neo/internal/config"
	"github.com/vxero/neo/internal/remote"
	neossh "github.com/vxero/neo/internal/ssh"
	"github.com/vxero/neo/internal/state"
	"github.com/vxero/neo/internal/ui"
)

func newBackupCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "backup <app>",
		Short: "Backup an app's data volumes",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runBackup(args[0])
		},
	}
}

func newRestoreCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "restore <app> <backup-file>",
		Short: "Restore an app from a backup file",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRestore(args[0], args[1])
		},
	}
}

func runBackup(appName string) error {
	exec, st, err := mustResolveAndLoadState()
	if err != nil {
		return err
	}
	defer exec.Close()

	app, ok := st.Apps[appName]
	if !ok {
		return fmt.Errorf("app %q not found", appName)
	}

	docker := remote.NewDocker(exec)
	timestamp := time.Now().UTC().Format("20060102-150405")
	backupFile := fmt.Sprintf("%s/%s-%s.tar.gz", config.BackupDir, sanitizeName(appName), timestamp)

	// Backups hold database contents, so only root may read them.
	sudo := exec.SudoPrefix()
	if err := exec.RunQuiet(fmt.Sprintf("%[1]smkdir -p %[2]s && %[1]schmod 700 %[2]s", sudo, config.BackupDir)); err != nil {
		return fmt.Errorf("prepare backup directory: %w", err)
	}

	volumes, err := backupVolumes(docker, app)
	if err != nil {
		return err
	}
	if len(volumes) == 0 {
		return fmt.Errorf("%s has no volumes, so there is nothing to back up", appName)
	}

	// The databases stop too: a copy of a running one can be unusable.
	spin := ui.NewSpinner(fmt.Sprintf("Pausing %s...", appName))
	spin.Start()
	stopped := stopContainers(docker, appContainers(app))
	spin.Stop()

	spin = ui.NewSpinner("Creating backup...")
	spin.Start()
	err = exec.RunQuiet(fmt.Sprintf(
		"%sdocker run --rm%s -v %s:/out alpine tar czf /out/%s-%s.tar.gz -C /backup .",
		sudo, volumeFlags(volumes, "/backup/", ":ro"), neossh.ShellQuote(config.BackupDir), sanitizeName(appName), timestamp,
	))
	spin.Stop()

	// Resume whether or not the backup worked.
	spin = ui.NewSpinner(fmt.Sprintf("Resuming %s...", appName))
	spin.Start()
	startErr := startContainers(docker, stopped)
	spin.Stop()
	if err != nil {
		return fmt.Errorf("create backup: %w", err)
	}
	if startErr != nil {
		return fmt.Errorf("the backup is in %s, but %w", backupFile, startErr)
	}

	// Get backup size
	size, _ := exec.Run(fmt.Sprintf("%sdu -h %s | cut -f1", sudo, neossh.ShellQuote(backupFile)))

	ui.Success(fmt.Sprintf("Backup created: %s (%s)", backupFile, size))

	// Offer to download
	var download bool
	huh.NewConfirm().
		Title("Download backup to local machine?").
		Value(&download).
		Run() //nolint:errcheck

	if !download {
		return nil
	}

	localFile := filepath.Base(backupFile)
	f, err := os.OpenFile(localFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create local file: %w", err)
	}
	defer f.Close()

	spin = ui.NewSpinner(fmt.Sprintf("Downloading %s...", localFile))
	spin.Start()
	err = exec.Stream(fmt.Sprintf("%scat %s", sudo, neossh.ShellQuote(backupFile)), f)
	spin.Stop()

	if err != nil {
		os.Remove(localFile)
		return fmt.Errorf("download backup: %w", err)
	}

	ui.Success(fmt.Sprintf("Downloaded %s", localFile))
	return nil
}

func runRestore(appName, backupFile string) error {
	cleaned := filepath.Clean(backupFile)
	if strings.Contains(cleaned, "..") {
		return fmt.Errorf("backup file path must not contain '..'")
	}
	// Reject paths with shell metacharacters
	for _, c := range backupFile {
		if c == ';' || c == '|' || c == '&' || c == '$' || c == '`' || c == '(' || c == ')' || c == '\'' || c == '"' || c == '\n' {
			return fmt.Errorf("backup file path contains invalid characters")
		}
	}

	exec, st, err := mustResolveAndLoadState()
	if err != nil {
		return err
	}
	defer exec.Close()

	app, ok := st.Apps[appName]
	if !ok {
		return fmt.Errorf("app %q not found", appName)
	}

	var confirm bool
	huh.NewConfirm().
		Title(fmt.Sprintf("Restore %s from %s? This will overwrite current data.", appName, backupFile)).
		Affirmative("Yes, restore").
		Negative("Cancel").
		Value(&confirm).
		Run()
	if !confirm {
		return nil
	}

	return restoreApp(exec, app, backupFile)
}

// restoreScript replaces the contents of each volume found in the archive. It
// reads the whole archive first, so a damaged one is refused before anything is
// deleted, and it keeps file owners: databases don't start without them.
const restoreScript = `set -e
tar tzf /backup.tar.gz > /tmp/files
cd /restore
for v in *; do
  if grep -qF "./$v/" /tmp/files; then find "./$v" -mindepth 1 -delete; else echo "$v"; fi
done
tar xzpf /backup.tar.gz`

func restoreApp(exec *neossh.Executor, app state.App, backupFile string) error {
	docker := remote.NewDocker(exec)
	volumes, err := backupVolumes(docker, app)
	if err != nil {
		return err
	}
	if len(volumes) == 0 {
		return fmt.Errorf("%s has no volumes to restore into", app.Name)
	}

	sudo := exec.SudoPrefix()
	backupPath := backupFile
	if err := exec.RunQuiet(sudo + "test -f " + neossh.ShellQuote(backupFile)); err != nil {
		tmpDir, err := exec.MakeTempDir()
		if err != nil {
			return err
		}
		defer exec.RunQuiet("rm -rf " + neossh.ShellQuote(tmpDir)) //nolint:errcheck
		backupPath = tmpDir + "/backup.tar.gz"
		if err := exec.Upload(backupFile, backupPath); err != nil {
			return fmt.Errorf("upload backup: %w", err)
		}
	}

	spin := ui.NewSpinner(fmt.Sprintf("Stopping %s...", app.Name))
	spin.Start()
	names := slices.DeleteFunc(appContainers(app), func(n string) bool { return docker.ImageOf(n) == "" })
	stopContainers(docker, names)
	spin.Stop()

	spin = ui.NewSpinner("Restoring from backup...")
	spin.Start()
	missing, err := exec.Run(fmt.Sprintf(
		"%sdocker run --rm -v %s:/backup.tar.gz:ro%s alpine sh -c %s",
		sudo, neossh.ShellQuote(backupPath), volumeFlags(volumes, "/restore/", ""), neossh.ShellQuote(restoreScript),
	))
	spin.Stop()

	spin = ui.NewSpinner(fmt.Sprintf("Starting %s...", app.Name))
	spin.Start()
	startErr := startContainers(docker, names)
	spin.Stop()
	if err != nil {
		return fmt.Errorf("restore backup: %w", err)
	}
	if startErr != nil {
		return startErr
	}
	for _, v := range strings.Fields(missing) {
		ui.Info(fmt.Sprintf("Volume %s is not in this backup and was left as it is", v))
	}

	ui.Success(fmt.Sprintf("%s restored successfully", app.Name))
	return nil
}

// backupVolumes maps the directory names used in a backup archive to the
// volumes of an app and of the databases next to it.
func backupVolumes(docker *remote.Docker, app state.App) (map[string]string, error) {
	volumes := make(map[string]string)
	for name, vol := range app.Volumes {
		volumes[name] = name
		if vol.Mount != nil {
			volumes[name] = *vol.Mount
		}
	}
	for _, container := range databaseContainers(app) {
		names, err := docker.NamedVolumes(container)
		if err != nil {
			return nil, fmt.Errorf("find the volumes of %s: %w", container, err)
		}
		for _, name := range names {
			volumes[name] = name
		}
	}
	return volumes, nil
}

func volumeFlags(volumes map[string]string, dir, mode string) string {
	var flags strings.Builder
	for name, src := range volumes {
		fmt.Fprintf(&flags, " -v %s:%s%s", neossh.ShellQuote(src), neossh.ShellQuote(dir+name), mode)
	}
	return flags.String()
}

// appContainers lists an app's containers in the order they should start.
func appContainers(app state.App) []string {
	names := databaseContainers(app)
	if app.Scale > 1 {
		for i := range app.Scale {
			names = append(names, config.ReplicaContainer(app.Name, i))
		}
	} else {
		names = append(names, config.AppContainer(app.Name))
	}
	for w := range app.Workers {
		names = append(names, config.WorkerContainer(app.Name, w))
	}
	return names
}

// databaseContainers lists the containers next to an app that can hold data.
func databaseContainers(app state.App) []string {
	var names []string
	for svc := range app.Services {
		names = append(names, config.SvcContainer(app.Name, svc))
	}
	for sc := range app.Sidecars {
		names = append(names, config.SvcContainer(app.Name, sc))
	}
	return names
}

// stopContainers stops the ones that are running, last first, and returns them
// in the order they should start again.
func stopContainers(docker *remote.Docker, names []string) []string {
	var stopped []string
	for _, name := range slices.Backward(names) {
		if docker.IsRunning(name) {
			docker.StopWait(name, 60) //nolint:errcheck // a leftover is started again below
			stopped = append(stopped, name)
		}
	}
	slices.Reverse(stopped)
	return stopped
}

func startContainers(docker *remote.Docker, names []string) error {
	var failed error
	for _, name := range names {
		if err := docker.Start(name); err != nil && failed == nil {
			failed = fmt.Errorf("%s did not start again: %w", name, err)
		}
	}
	return failed
}
