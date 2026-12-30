// Command navi-relay is the fleet's relay service (ADR 0024): a dedicated,
// principal-less libp2p host that serves the peer presence and mailbox
// protocols (internal/relay) plus the circuit relay v2 service, so peers
// behind NAT can reserve a hop (ADR 0031 decision 4: direct by default, the
// relay as the fallback).
//
// It also carries the WEBHOOK ingress half (ADR 0024 decisions 3, 4, 6, 7): one
// HTTP listener that routes provider deliveries by provider + destination to
// the owning navi, forwarding the raw body and headers verbatim. The relay is
// a dumb pipe for content — it does not verify, decrypt, or authorize — so
// webhook secrets never live in the relay; the receiving navi verifies. The
// routing table is declared at deploy time and loaded at startup (decision 6),
// and the webhook address space (provider + navi) is kept separate from the
// peer address space (decision 7).
//
// The relay is infrastructure, not an authority (ADR 0024 decision 5): it
// authenticates connections at the libp2p transport and routes; it holds no
// policy and sees no plaintext. Its state is ephemeral — a restart loses
// registrations and undelivered mail, which is correctness-preserving (ADR
// 0042, "The relay is disposable").
package main

import (
	"encoding/base64"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"

	relayv2 "github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"

	"github.com/flintwillow-software/opennavi/internal/relay"
)

// defaultReservations caps the circuit relay v2 service's concurrent
// reservations (one per NAT'd peer), and defaultLimit caps bytes per
// reservation: a hop is a fallback, not a data plan.
const (
	defaultReservations = 128
	defaultLimit        = 8 << 20 // 8 MiB per reservation
)

func main() {
	listen := flag.String("listen", "/ip4/0.0.0.0/udp/7300/quic-v1", "libp2p multiaddress to listen on (QUIC); add /ip4/0.0.0.0/tcp/7300 for the TCP floor via -listen-tcp")
	listenTCP := flag.String("listen-tcp", "", "optional TCP multiaddress (e.g. /ip4/0.0.0.0/tcp/7300)")
	keyPath := flag.String("key", "", "path to the relay's Ed25519 private key (base64); a stable PeerID needs a stable key. Empty generates an ephemeral identity — a disposable relay may keep none")
	limit := flag.Int64("limit", defaultLimit, "bytes per circuit-relay reservation")
	webhookRoutes := flag.String("webhooks-routes", "", "path to the webhook routing table (YAML, ADR 0024 decision 6); empty disables the webhook ingress")
	webhookListen := flag.String("webhooks-listen", "", "override the webhook ingress bind address declared in the routing table (e.g. \":8080\")")
	presenceTable := flag.String("presence-table", "", "path to the relay table (YAML) whose `presence:` section declares who may query and which publishers are withheld (NAVI-752, ADR 0042 decisions 5, 6, 9); empty lists to everyone")
	flag.Parse()

	// The declared table (ADR 0024 decision 6) carries the optional webhook half
	// and the optional presence half (NAVI-752). Both are read before the peer host
	// so a bad table fails fast.
	var presence relay.PresenceConfig
	if *presenceTable != "" {
		_, cfg, err := relay.LoadRelayTable(*presenceTable)
		if err != nil {
			fatal("presence table", err)
		}
		presence = cfg
		fmt.Printf("navi-relay: presence table %s (%d caller(s), %d withheld)\n", *presenceTable, len(cfg.Allow), len(cfg.Withhold))
	}

	// The webhook ingress (ADR 0024 decisions 3, 4, 6, 7) is optional: a relay
	// may serve only the peer protocols.
	var ingress *relay.WebhookIngress
	if *webhookRoutes != "" {
		cfg, err := relay.LoadWebhookConfig(*webhookRoutes)
		if err != nil {
			fatal("webhook routing table", err)
		}
		if *webhookListen != "" {
			cfg.Listen = *webhookListen
		}
		if strings.TrimSpace(cfg.Listen) == "" {
			fatal("webhook routing table", fmt.Errorf("%s declares no listen address and -webhooks-listen was not given", *webhookRoutes))
		}
		ingress = relay.NewWebhookIngress(cfg)
		if err := ingress.Start(); err != nil {
			fatal("webhook ingress", err)
		}
		fmt.Printf("navi-relay: webhook ingress on %s (%d route(s))\n", ingress.BoundAddr(), len(cfg.Routes))
	}

	addrs := []string{*listen}
	if *listenTCP != "" {
		addrs = append(addrs, *listenTCP)
	}

	// The relay has no principal (ADR 0024 decision 5) — the key here exists
	// only to give the host a stable PeerID across restarts, so peers' trust
	// stores can pin the RELAY's transport identity when they want to.
	var opts []libp2p.Option
	if *keyPath != "" {
		key, err := loadKey(*keyPath)
		if err != nil {
			fatal("relay key", err)
		}
		opts = append(opts, libp2p.Identity(key))
	}
	opts = append(opts,
		libp2p.NoTransports,
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.ListenAddrStrings(addrs...),
	)

	r, err := relay.New(opts, relay.WithPresence(presence))
	if err != nil {
		fatal("build relay", err)
	}

	// The circuit relay v2 service: reservations for NAT'd peers. The limit
	// is the operator's knob (ADR 0042 decision 9: the relay can refuse).
	if _, err := relayv2.New(r.Host(),
		relayv2.WithResources(relayv2.Resources{
			MaxReservations: defaultReservations,
		}),
		relayv2.WithLimit(&relayv2.RelayLimit{Duration: time.Minute, Data: *limit}),
	); err != nil {
		fatal("circuit relay service", err)
	}

	r.Start()

	h := r.Host()
	fmt.Printf("navi-relay: PeerID %s\n", h.ID().String())
	for _, a := range h.Addrs() {
		fmt.Printf("navi-relay: listening on %s\n", a)
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	if ingress != nil {
		if err := ingress.Stop(); err != nil {
			fmt.Fprintf(os.Stderr, "navi-relay: webhook ingress stop: %v\n", err)
		}
	}
	r.Stop()
}

// loadKey reads a base64-encoded raw Ed25519 private key. The file is the
// operator's; a missing key is a startup failure, not an auto-generate (a
// relay whose PeerID changes every restart is a different relay each time).
func loadKey(path string) (crypto.PrivKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	trimmed := trimBase64Whitespace(string(raw))
	decoded, err := base64Decode(trimmed)
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	return crypto.UnmarshalEd25519PrivateKey(decoded)
}

func trimBase64Whitespace(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\n', '\r', '\t':
			return -1
		}
		return r
	}, s)
}

func base64Decode(s string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(s)
}

func fatal(what string, err error) {
	fmt.Fprintf(os.Stderr, "navi-relay: %s: %v\n", what, err)
	os.Exit(1)
}
