package cmd

import "strings"

// rerunFailed is the command line that runs verb again over repos with
// --failed, under this run's registry and checkouts. A run that found a
// failure names it, so the reader is one command from what the failure printed.
func rerunFailed(verb string, repos []string) string {
	parts := append([]string{"forge", verb}, repos...)
	if cfgPath != "" {
		parts = append(parts, "-c", cfgPath)
	}
	for _, path := range checkoutPaths {
		parts = append(parts, "--"+checkoutFlag, path)
	}
	return strings.Join(append(parts, "--failed"), " ")
}
