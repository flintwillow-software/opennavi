package portal

// Def is a compile-time declaration of a portal this navi offers. It carries
// the metadata a CLI needs to enumerate available portals without constructing
// or starting any runtime instance — name, description, and optional default
// port.
//
// A navi declares its portals at composition time (alongside tools, connectors,
// etc.), and the CLI layer reads the declarations to present the menu:
//
//	n.Portals.Declare(portal.Def{
//	    Name:        "tui",
//	    Description: "Terminal UI portal",
//	})
//
// Portals that serve on a network address may declare DefaultPort so the CLI
// can suggest a connection without requiring the operator to know the address.
type Def struct {
	// Name is the stable identifier used by the CLI: `{navi} portal {name}`.
	Name string
	// Description is a short human-readable summary shown in the portal list.
	Description string
	// DefaultPort is the conventional port this portal listens on when served
	// remotely. Zero means no convention (the operator must supply an address).
	DefaultPort int
}
