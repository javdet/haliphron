// Command haliphron-entrypoint is the agent image's entrypoint.
//
// As the entrypoint it takes no arguments and reads no configuration file:
// everything it needs arrives as environment variables and as files under the
// two mounts the controller creates. That is the contract, and the reason the
// image can be verified with a single `docker run` against FakeControlPlane
// rather than against a cluster.
//
// The two subcommands are what the antigravity CLI is configured to run: its
// policy hook, and the launcher of its stdio MCP servers.
package main

import (
	"os"

	"github.com/automagicops/haliphron/image/entrypoint"
)

func main() {
	if len(os.Args) > 1 {
		switch args := os.Args[2:]; os.Args[1] {
		case entrypoint.SubcommandAgyHook:
			event := ""
			if len(args) > 0 {
				event = args[0]
			}
			os.Exit(entrypoint.AgyHook(event, os.Stdin, os.Stdout, os.Getenv))
		case entrypoint.SubcommandMCPExec:
			os.Exit(entrypoint.MCPExec(args, os.Stderr))
		}
	}
	os.Exit(entrypoint.Main())
}
