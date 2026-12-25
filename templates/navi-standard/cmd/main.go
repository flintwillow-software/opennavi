// Command navi-standard is the reference navi example (the navi-standard
// template). The command structure:
//
//	navi-standard                  print this help
//	navi-standard run [flags]      host a navi (queue, workers, portals)
//	navi-standard portal           list declared portals
//	navi-standard portal {name}    connect to a portal on a running navi
//	navi-standard thought ...      manage the thought queue
//	navi-standard health [flags]   probe a navi
package main

import (
	"fmt"
	"os"

	"github.com/flintwillow-software/opennavi/navi/cli"
	"github.com/flintwillow-software/opennavi/portal/tui"
)

const usage = `navi-standard — the reference navi example

  navi-standard                  this help
  navi-standard run [flags]      host a navi: queue, workers, and its portals
  navi-standard portal           list available portals
  navi-standard portal <name>    connect to a portal on a running navi
  navi-standard thought          manage the thought queue (list/create/get/update/delete)
  navi-standard health [flags]   probe a navi

  navi-standard run --help       server flags (model, datastore, portal address)
  navi-standard --help           this list
`

func main() {
	os.Exit(dispatch(os.Args[1:]))
}

// dispatch runs the role a command line names.
func dispatch(args []string) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Print(usage)
		return 0
	}

	switch args[0] {
	case "run":
		return fail(runHost(args[1:]))
	case "portal":
		return fail(cli.Portal(args[1:], portalDefs()))
	case "thought":
		return fail(cli.Thought(args[1:]))
	case "health":
		return fail(cli.Health(args[1:]))
	default:
		fmt.Fprintf(os.Stderr, "navi-standard: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

// portalDefs returns the compile-time portal declarations for this binary.
func portalDefs() []cli.PortalDef {
	return []cli.PortalDef{
		{Name: "tui", Description: "Terminal UI portal", Run: tui.RunAttached},
	}
}

// fail reports an error and yields the exit code.
func fail(err error) int {
	if err == nil {
		return 0
	}
	fmt.Fprintln(os.Stderr, "navi-standard:", err)
	return 1
}
