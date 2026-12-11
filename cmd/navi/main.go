// Command navi is the reference navi CLI. The command structure:
//
//	navi                  print this help
//	navi run [flags]      host a navi (queue, workers, portals)
//	navi portal           list declared portals
//	navi portal {name}    connect to a portal on a running navi
//	navi thought ...      manage the thought queue
//	navi health [flags]   probe a navi
package main

import (
	"fmt"
	"os"

	"github.com/flintwillow-software/opennavi/navi/cli"
)

const usage = `navi — an agent you run as a program

  navi                  this help
  navi run [flags]      host a navi: queue, workers, and its portals
  navi portal           list available portals
  navi portal <name>    connect to a portal on a running navi
  navi thought          manage the thought queue (list/create/get/update/delete)
  navi health [flags]   probe a navi

  navi run --help       server flags (model, datastore, portal address)
  navi --help           this list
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
		fmt.Fprintf(os.Stderr, "navi: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

// portalDefs returns the compile-time portal declarations for this binary.
func portalDefs() []cli.PortalDef {
	return []cli.PortalDef{
		{Name: "tui", Description: "Terminal UI portal"},
	}
}

// fail reports an error and yields the exit code.
func fail(err error) int {
	if err == nil {
		return 0
	}
	fmt.Fprintln(os.Stderr, "navi:", err)
	return 1
}
