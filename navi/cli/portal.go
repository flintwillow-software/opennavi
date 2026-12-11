package cli

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/tui"
)

// PortalDef describes a declared portal for CLI listing. It mirrors
// portal.Def but lives here so the CLI package doesn't import navi directly.
type PortalDef struct {
	Name        string
	Description string
	DefaultPort int
}

// Portal is the `portal` client role: lists declared portals or connects to a
// named portal on a running navi. All portals are remote clients — whether it's
// localhost or a remote host is a matter of configuration.
//
// Usage:
//
//	{navi} portal           → list available portals
//	{navi} portal {name}    → connect to a named portal
func Portal(args []string, defs []PortalDef) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		printPortalList(defs)
		return nil
	}

	name := args[0]
	def, found := findPortalDef(defs, name)
	if !found {
		return fmt.Errorf("unknown portal %q — available: %s", name, portalNames(defs))
	}

	fs := flag.NewFlagSet("portal "+name, flag.ExitOnError)
	url := fs.String("url", "", "portal endpoint URL (overrides env)")
	token := fs.String("token", "", "bearer token")
	principalRef := fs.String("principal", "", "principal reference for signed requests")
	keyPath := fs.String("key", "", "path to Ed25519 private key PEM")
	keyID := fs.String("key-id", "", "key ID within the principal")

	flags, positional := PartitionArgs(args[1:], fs)
	if err := fs.Parse(flags); err != nil {
		return err
	}

	// Resolve endpoint: flag > env.
	endpoint := *url
	if endpoint == "" {
		var err error
		endpoint, err = resolvePortalEndpoint(def)
		if err != nil {
			return err
		}
	} else {
		var err error
		endpoint, err = NormalizeURL(endpoint)
		if err != nil {
			return err
		}
	}
	_ = positional // no positionals expected after portal name + flags

	// Resolve credentials.
	creds, kind, err := Credential(*token, *principalRef, *keyPath, *keyID)
	if err != nil {
		return fmt.Errorf("portal %s: %w", name, err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	fmt.Printf("connecting to %s (%s — portal: %s)\n", endpoint, kind, def.Name)
	return runPortalClient(ctx, name, endpoint, creds)
}

// runPortalClient dispatches to the appropriate transport by portal name.
func runPortalClient(ctx context.Context, name, endpoint string, creds portal.CredentialSource) error {
	switch name {
	case "tui":
		return tui.RunAttached(ctx, endpoint, creds)
	default:
		return fmt.Errorf("portal %q: no client transport registered — this portal may not support remote access", name)
	}
}

func printPortalList(defs []PortalDef) {
	if len(defs) == 0 {
		fmt.Println("no portals declared")
		return
	}
	fmt.Println("available portals:")
	fmt.Println()
	for _, d := range defs {
		port := ""
		if d.DefaultPort > 0 {
			port = fmt.Sprintf("  port %d", d.DefaultPort)
		}
		fmt.Printf("  %-16s %s%s\n", d.Name, d.Description, port)
	}
	fmt.Println()
	fmt.Println("Usage: {navi} portal <name>")
}

func findPortalDef(defs []PortalDef, name string) (PortalDef, bool) {
	for _, d := range defs {
		if d.Name == name {
			return d, true
		}
	}
	return PortalDef{}, false
}

func portalNames(defs []PortalDef) string {
	names := ""
	for i, d := range defs {
		if i > 0 {
			names += ", "
		}
		names += d.Name
	}
	if names == "" {
		names = "(none)"
	}
	return names
}

func resolvePortalEndpoint(def PortalDef) (string, error) {
	// Connection hierarchy: flags (handled by caller) > per-navi env > generic env.
	host := envFirst(os.Getenv("NAVI_HOST"), os.Getenv(PortalEnv))
	if host == "" {
		return "", fmt.Errorf("no portal address configured — set $NAVI_HOST or pass --url")
	}

	// Per-portal port override takes precedence over shared port.
	port := envPortalPort(def.Name)
	if port == "" && def.DefaultPort > 0 {
		port = fmt.Sprintf("%d", def.DefaultPort)
	}

	url := host
	if port != "" {
		url = host + ":" + port
	}
	return NormalizeURL(url)
}

// envFirst returns the first non-empty value.
func envFirst(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// envPortalPort reads per-portal port overrides and falls back to the shared
// port. Naming: NAVI_{PORTAL_UPPER}_PORT first, then NAVI_PORT.
func envPortalPort(portalName string) string {
	upper := ""
	for _, c := range portalName {
		if c >= 'a' && c <= 'z' {
			upper += string(c - 32)
		} else {
			upper += string(c)
		}
	}
	if v := os.Getenv("NAVI_" + upper + "_PORT"); v != "" {
		return v
	}
	return os.Getenv("NAVI_PORT")
}
