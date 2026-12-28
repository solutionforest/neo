package commands

import (
	"github.com/spf13/cobra"
	"github.com/vxero/neo/internal/ui"
)

// neo used to require registering an email for a free license key. It no longer
// does. These hidden commands stay so that scripts and CI jobs that still call
// `neo activate <key>` keep working; they contact nothing and store nothing.

func newActivateCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "activate [key]",
		Short:  "No longer needed — neo works without registration",
		Hidden: true,
		Args:   cobra.ArbitraryArgs,
		Run:    func(cmd *cobra.Command, args []string) { printNoActivationNeeded() },
	}
}

// newLicenseCmd also accepts the old subcommands (status, activate, deactivate)
// as plain arguments.
func newLicenseCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "license",
		Aliases: []string{"plus"},
		Short:   "No longer needed — neo works without registration",
		Hidden:  true,
		Args:    cobra.ArbitraryArgs,
		Run:     func(cmd *cobra.Command, args []string) { printNoActivationNeeded() },
	}
}

func printNoActivationNeeded() {
	ui.Success("Nothing to activate — neo is free and needs no email, account or license key.")
}
