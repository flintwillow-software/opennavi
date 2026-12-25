// Command opennavi is the operator's CLI: the portals *and* the client roles,
// with no composition root — no queue, datastore, provider, or model
// (ADR 0058 decision 1). It is the CLI an operator installs once; a navi's
// binary is a headless composition and links none of the client stack.
//
// The command structure:
//
//	opennavi                       list the portals and the client roles
//	opennavi portal                list the portals this binary carries
//	opennavi portal <name> [...]   run a portal (tui, gui, …)
//	opennavi thought ...           manage the thought queue on a navi
//	opennavi health [...]          probe a navi
//	opennavi enqueue "prompt" ...  enqueue a thought on a navi
//
// The portal command table lives here (portalDefs): adding a portal is adding
// a cli.PortalDef — the listing, endpoint resolution, credential flags, and
// dispatch come from navi/cli for free.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/flintwillow-software/opennavi/navi/cli"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/tui"
)

const usage = `opennavi — the portal hub and client roles

  opennavi                       this help
  opennavi portal                list the portals this binary carries
  opennavi portal <name> [...]   run a portal (tui, gui, …)
  opennavi thought ...           manage the thought queue on a navi
  opennavi health [...]          probe a navi
  opennavi enqueue "prompt" ...  enqueue a thought on a navi

  opennavi portal tui --url http://host:8090 [--token T | --principal P --key K --key-id ID]
  opennavi portal tui --peer bastilli      (a named peer from ~/.config/navi/peers.yaml)
`

func main() {
	os.Exit(dispatch(os.Args[1:]))
}

// dispatch runs the command a command line names. With no arguments it lists
// the portals and the client roles.
func dispatch(args []string) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Print(usage)
		return 0
	}

	switch args[0] {
	case "portal":
		return fail(cli.Portal(args[1:], portalDefs()))
	case "thought":
		return fail(cli.Thought(args[1:]))
	case "health":
		return fail(cli.Health(args[1:]))
	case "enqueue":
		return fail(cli.Enqueue(args[1:]))
	default:
		fmt.Fprintf(os.Stderr, "opennavi: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

// portalDefs is the portal command table this binary carries (ADR 0058
// decisions 1-2). The tui is the real terminal portal; gui is the worked
// example of a second portal slot — a graphical portal is a command under
// `portal` when one ships, and until then it reports that this binary carries
// no graphical portal.
func portalDefs() []cli.PortalDef {
	return []cli.PortalDef{
		{
			Name:        "tui",
			Description: "Terminal UI portal",
			Run:         tui.RunAttached,
		},
		{
			Name:        "gui",
			Description: "Graphical portal (not shipped in this binary)",
			Run: func(_ context.Context, _ string, _ portal.CredentialSource) error {
				return fmt.Errorf("portal \"gui\": no graphical portal ships in this build")
			},
		},
	}
}

// fail reports an error and yields the exit code.
func fail(err error) int {
	if err == nil {
		return 0
	}
	fmt.Fprintln(os.Stderr, "opennavi:", err)
	return 1
}
