package commands

import (
	"fmt"
	"os"

	"github.com/charmbracelet/x/term"
	"github.com/vxero/neo/internal/ui"
)

const repoURL = "https://github.com/solutionforest/neo"

// printStarRequest asks for a GitHub star when the user leaves neo. It is a
// single line that never waits for an answer.
func printStarRequest() {
	if !wantsStarRequest(term.IsTerminal(os.Stdout.Fd()), os.Getenv("CI")) {
		return
	}
	fmt.Printf("\n  %s Enjoying neo? Star us on GitHub: %s\n\n", ui.Yellow.Render("★"), ui.Cyan.Render(repoURL))
}

// wantsStarRequest keeps the line out of scripts, pipes and CI logs.
func wantsStarRequest(isTerminal bool, ci string) bool {
	return isTerminal && (ci == "" || ci == "false")
}
