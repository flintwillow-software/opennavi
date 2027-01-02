package cli

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/flintwillow-software/opennavi/hub"
	"github.com/flintwillow-software/opennavi/portal"
)

// PortalDef describes a portal a binary carries (ADR 0058 decisions 1-2).
// The name/description table is the CLI's listing; Run is the new part — the
// client dispatch the binary registers for that portal, replacing the
// hard-coded `switch name { case "tui": … }`.
//
// Adding a portal is adding a PortalDef in cmd/opennavi/main.go and its
// package; the CLI's listing, endpoint resolution, credential flags, and
// dispatch come for free.
type PortalDef struct {
	Name        string
	Description string
	DefaultPort int
	// Run runs the portal client against the resolved endpoint with the
	// credential source the flags produced. A nil Run means the portal is
	// listed but has no client transport in this binary.
	Run func(ctx context.Context, endpoint string, creds portal.CredentialSource) error
	// RunHub runs the portal as the HUB over the operator's peer list
	// (ADR 0077 decision 4): no endpoint resolution, no --url — the peer list
	// is the address. A portal with RunHub set is dispatched to it instead of
	// to Run; `--peer <name>` still parses (it means "start with this peer
	// attached"), and --url is refused.
	RunHub func(ctx context.Context, attachPeer string) error
}

// Portal is the `portal` client role: lists the portals this binary carries or
// connects to a named portal on a running navi (ADR 0058 decision 1). All
// portals are remote clients — whether it's localhost or a remote host is a
// matter of configuration.
//
// Usage:
//
//	{opennavi} portal                         → list the portals this binary carries
//	{opennavi} portal {name} [--url …] [--peer …] [--token|--principal+--key+--key-id] → connect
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
	peer := fs.String("peer", "", "named peer from the hub's peers.yaml (overrides --url and env)")
	token := fs.String("token", "", "bearer token")
	principalRef := fs.String("principal", "", "principal reference for signed requests")
	keyPath := fs.String("key", "", "path to Ed25519 private key PEM")
	keyID := fs.String("key-id", "", "key ID within the principal")

	flags, positional := PartitionArgs(args[1:], fs)
	if err := fs.Parse(flags); err != nil {
		return err
	}

	if def.RunHub != nil {
		// The hub portal addresses the operator's PEER LIST, not one endpoint
		// (ADR 0077 decision 4). --url was the single-nav attach and is
		// retired: an operator script that still passes it is told so.
		if strings.TrimSpace(*url) != "" {
			return fmt.Errorf("portal %s is the hub: it reads the peer list (%s), not --url — use --peer <name> to start attached to one peer", name, hub.PeersPath())
		}
		if strings.TrimSpace(*token) != "" || strings.TrimSpace(*principalRef) != "" || strings.TrimSpace(*keyPath) != "" || strings.TrimSpace(*keyID) != "" {
			return fmt.Errorf("portal %s is the hub: credentials come from peers.yaml (credential references) and settings.yaml default_credential, not from flags", name)
		}
		if pos := strings.TrimSpace(firstArg(positional)); pos != "" {
			return fmt.Errorf("portal %s is the hub: it reads the peer list (%s), not a positional endpoint — use --peer <name>", name, hub.PeersPath())
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return def.RunHub(ctx, strings.TrimSpace(*peer))
	}

	endpoint, err := resolvePortalTarget(def, *url, *peer, firstArg(positional))
	if err != nil {
		return err
	}

	// Resolve credentials.
	creds, kind, err := Credential(*token, *principalRef, *keyPath, *keyID)
	if err != nil {
		return fmt.Errorf("portal %s: %w", name, err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	fmt.Printf("connecting to %s (%s — portal: %s)\n", endpoint, kind, def.Name)
	return runPortalClient(ctx, def, endpoint, creds)
}

// runPortalClient dispatches to the portal's registered Run.
func runPortalClient(ctx context.Context, def PortalDef, endpoint string, creds portal.CredentialSource) error {
	if def.Run == nil {
		return fmt.Errorf("portal %q: no client transport registered — this portal may not support remote access", def.Name)
	}
	return def.Run(ctx, endpoint, creds)
}

// resolvePortalTarget resolves the endpoint a portal client should dial, in
// precedence order: an explicit --url, a named --peer from the hub's peer list,
// a positional address, then $NAVI_PORTAL / $NAVI_HOST (+ per-portal port).
func resolvePortalTarget(def PortalDef, url, peer, positional string) (string, error) {
	if u := strings.TrimSpace(url); u != "" {
		return NormalizeURL(u)
	}
	if p := strings.TrimSpace(peer); p != "" {
		return endpointForPeer(p)
	}
	if pos := strings.TrimSpace(positional); pos != "" {
		return NormalizeURL(pos)
	}
	return resolvePortalEndpoint(def)
}

// endpointForPeer resolves a named peer from the hub's peer list
// (hub.PeersPath(): $NAVI_PEERS else <config>/peers.yaml, ADR 0058 decision 5).
func endpointForPeer(name string) (string, error) {
	peers, err := hub.LoadPeers(hub.PeersPath())
	if err != nil {
		return "", err
	}
	for _, p := range peers.Peers {
		if p.Name == name {
			if p.IsRelay() {
				return "", fmt.Errorf("peer %q is a relay, not a navi endpoint; dial a navi peer or --url", name)
			}
			return NormalizeURL(p.URL)
		}
	}
	return "", fmt.Errorf("unknown peer %q — not in %s", name, hub.PeersPath())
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
	fmt.Println("Usage: opennavi portal <name> [--url …] [--peer …]")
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
		return "", fmt.Errorf("no portal address configured — set $NAVI_HOST or pass --url / --peer")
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
