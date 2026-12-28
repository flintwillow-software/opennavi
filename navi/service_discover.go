package navi

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/flintwillow-software/opennavi/tool"
)

// service_discover is the navi's discovery surface for services published at
// the relays it declares (NAVI-563 U4; ADR 0032 decision 8; ADR 0061).
//
// It is the read side of the rendezvous surface: it asks navi/servicereg.go's
// querier — the ONE place in the navi a service record is believed — for what
// the navi's DECLARED relays hold, and reports what survived pinned-key
// verification. It adds NOTHING: no verification of its own, no new trust, and
// no capability. A record that is unverifiable, expired, malformed, or whose
// provider is not pinned is dropped by the querier and never listed. The grant
// a human makes — pinning a key, declaring the connector, rebuilding — is not a
// tool call, and this tool says so.
//
// Precedent: navi/model_list.go (ADR 0009). It is built here rather than
// declared in a navi's catalog because it has no declaration to bind: it
// consumes the navi's own declarations (the declared relays, the pinned trust
// store, the running peer host) and nothing else.
const (
	// DefaultServiceDiscoverTimeout bounds one discovery call. The querier
	// asks the declared relays SEQUENTIALLY, each with
	// DefaultServiceQueryTimeout, so the tool's own deadline must cover the
	// whole fan-out.
	DefaultServiceDiscoverTimeout = 60 * time.Second

	// DefaultServiceDiscoverLimit bounds how many services one answer lists. A
	// relay holds up to internal/relay.MaxServiceRecords records, and an empty
	// scope+name query returns all of them; a tool that could return an
	// unbounded result into a thought with a fixed context budget would fail
	// the thought rather than inform it (ADR 0037 decision 3). When more
	// verified records exist than the limit, the listing is capped and
	// `truncated` is true.
	DefaultServiceDiscoverLimit = 50
)

// serviceDiscoverGuidance is returned with EVERY answer, an empty listing
// included: ADR 0032 decision 8 makes the tool list services AND explain how a
// human adds one. It states what the tool cannot do as plainly as what it can.
const serviceDiscoverGuidance = "Services listed here are INFORMATION, not capability. This navi can reach a service only if its own source declares the connector and a human grants it. Adding one is three steps, and none of them is a tool call:\n\n" +
	"1. Pin the provider's key. A service record is believed only when its provider is already pinned in this navi's trust store. Pinning a key is an OPERATOR act — TOFU on first use, or out-of-band provisioning (ADR 0042 decision 3, ADR 0061 decision 6). This tool never pins a key and never onboards a provider; an unpinned provider's record is simply not listed.\n\n" +
	"2. Declare the connector in the navi's source, then rebuild and redeploy. A p2p service is consumed like any other connector (ADR 0032 decision 2): add a `connector/service` with `Config.Declaration` naming the operations you want bound as tools (take them from the `operations` above) and `Config.Peer` naming the provider's address (take it from `addrs`/`peer_id` above). The tools keep the provider's own names and schemas — only the wire differs. This is a source edit, a build, and a deploy (ADR 0006, ADR 0013, ADR 0032 decision 8).\n\n" +
	"3. Or grant it through a portal. Where an operator grants capabilities through a portal, the grant is a PORTAL capability — authenticated as a portal principal and authorized by the compiled policy — never a tool (the ADR 0042 decision 11 precedent for trust mutation). A portal-side view for service grants is a separate, not-yet-built follow-up; today the path is step 2.\n\n" +
	"This tool cannot add a connector, grant a capability, edit the trust store, or change this navi's surface. Nothing on the network adds capability (docs/architecture/security.md; ADR 0006; ADR 0013; ADR 0032 decision 8). If you want this service, ask your operator for step 2."

// serviceDiscoverOperation is one declared operation as a discovery answer
// reports it: the operation's name and its descriptor's schema/behavior
// version. The argument schema is NOT restated — a listing is not a binding,
// and a human who adds the connector reads the schema from the declaration the
// connector will carry (one schema, not two; ADR 0032 decision 1).
type serviceDiscoverOperation struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// serviceDiscoverEntry is one VERIFIED record as the tool reports it. Every
// field comes from the querier's verified ServiceProvider: the record, and the
// declared relay that answered with it.
type serviceDiscoverEntry struct {
	Service    string                     `json:"service"`
	Provider   string                     `json:"provider"`
	PeerID     string                     `json:"peer_id"`
	Version    string                     `json:"version,omitempty"`
	Operations []serviceDiscoverOperation `json:"operations"`
	Addrs      []string                   `json:"addrs,omitempty"`
	Scopes     []string                   `json:"scopes,omitempty"`
	ExpiresAt  time.Time                  `json:"expires_at"`
	// Relay is PROVENANCE: the declared relay that answered with this record.
	// It is never an authority — the record's own signature, verified against
	// the navi's pinned key, is what makes it believed.
	Relay string `json:"relay"`
}

// serviceDiscoverTool builds the built-in service_discover tool (NAVI-563 U4).
// It is read-only and takes no `relay` argument: a caller (or a result) that
// could name a relay would let a listing point the navi at a relay its own
// configuration did not declare, which is what ADR 0061 decision 6 forbids.
func (n *Navi) serviceDiscoverTool() (tool.Tool, error) {
	schema, err := tool.ParseSchema([]byte(`{
		"type": "object",
		"properties": {
			"scope": {
				"type": "string",
				"description": "The scope to list within (ADR 0042 decision 6's discoverability vocabulary, e.g. team/alpha). Empty = every scope the declared relays hold."
			},
			"name": {
				"type": "string",
				"description": "The service name to list (e.g. sruth). Empty = every name in the scope."
			}
		},
		"additionalProperties": false
	}`))
	if err != nil {
		return tool.Tool{}, fmt.Errorf("navi: service_discover schema: %w", err)
	}
	def := tool.Def{
		Name:          "service_discover",
		Description:   "List the services published at the relays this navi declares, verified against the navi's pinned keys, and explain how a human adds one. Discovery only informs: this tool cannot add a connector, grant access, or change what this navi can reach.",
		InputSchema:   schema,
		OutputFormat:  "json",
		Access:        tool.AccessReadOnly,
		Timeout:       DefaultServiceDiscoverTimeout,
		Recovery:      "none",
		Mode:          tool.ToolModeParallel,
		Tags:          []string{"service", "p2p", "discovery", "rendezvous"},
		PromptSnippet: "service_discover — list verified services at this navi's declared relays, and how a human adds one",
		SourceInfo:    tool.SourceInfo{Origin: tool.OriginBuiltin},
	}

	handler := func(ctx context.Context, args map[string]any) (string, error) {
		scope := stringArg(args["scope"])
		name := stringArg(args["name"])
		// The querier is the ONE trust decision point: it asks only the
		// declared relays, verifies each record against the navi's pinned
		// keys, drops what does not verify, and dedupes. This tool adds no
		// verification and no trust of its own.
		providers, err := n.ServiceRecords(ctx, scope, name)
		if err != nil {
			// The querier's own clean refusal (no declared relays, no trust
			// source, no peer host). It is passed through verbatim.
			return "", err
		}
		out := struct {
			Services       []serviceDiscoverEntry `json:"services"`
			DeclaredRelays []string               `json:"declared_relays"`
			Truncated      bool                   `json:"truncated"`
			Guidance       string                 `json:"guidance"`
		}{
			Services:       []serviceDiscoverEntry{},
			DeclaredRelays: append([]string(nil), n.peerRelays...),
			Guidance:       serviceDiscoverGuidance,
		}
		if len(providers) > DefaultServiceDiscoverLimit {
			out.Truncated = true
			providers = providers[:DefaultServiceDiscoverLimit]
		}
		for _, p := range providers {
			rec := p.Record
			entry := serviceDiscoverEntry{
				Service:    rec.Name,
				Provider:   rec.Provider,
				PeerID:     rec.PeerID,
				Version:    rec.Declaration.Version,
				Operations: make([]serviceDiscoverOperation, 0, len(rec.Declaration.Operations)),
				Addrs:      append([]string(nil), rec.Addrs...),
				Scopes:     append([]string(nil), rec.Scopes...),
				ExpiresAt:  rec.ExpiresAt,
				Relay:      p.Relay,
			}
			for _, op := range rec.Declaration.Operations {
				entry.Operations = append(entry.Operations, serviceDiscoverOperation{
					Name:    op.Name,
					Version: op.Def.Version,
				})
			}
			out.Services = append(out.Services, entry)
		}
		blob, err := json.Marshal(out)
		if err != nil {
			return "", fmt.Errorf("service_discover: encode: %w", err)
		}
		return string(blob), nil
	}

	return tool.Tool{Def: def, Handler: handler}, nil
}
