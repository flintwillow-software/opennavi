package navi

import (
	"testing"

	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/service"
)

// NAVI-947: the navi exposes its SERVED service declaration as a read-only
// object on the ordinary object surface, so a portal shows "what this navi
// exposes" with the generic toolkit — no bespoke screen, no reach into the
// service provider (ADR 0064 open question 3, settled by ADR 0069; ADR 0017
// decisions 2-3; ADR 0038 decision 2). Each test falsifies one claim rather
// than restating it, and drives a REAL navi so the COMPOSED declaration is
// under test rather than a literal.

// servingNavi builds a navi that SERVES `demo` with one request/response
// operation and one stream operation, composes its declaration (the same step
// Validate/Run take), and returns it ready to read. The tools are added after
// New because the declaration is composed from already-declared tools.
func servingNavi(t *testing.T, version string) *Navi {
	t.Helper()
	clearProviderEnv(t)
	n := New("provider", WithPlanCloseCheck(false),
		WithProvider(llm.NewMockProvider(streamEvents("ok"))),
		WithObjectAuthorizer(portal.AllowAll(), principal.MustParse("service:test")),
		WithVersion(version),
		WithService("demo", Op(opPing), Stream(opWatch)))
	for _, name := range []string{opPing, opWatch} {
		if err := n.Tools.Add(serviceTool(t, name, svcStringArg)); err != nil {
			t.Fatalf("add tool %s: %v", name, err)
		}
	}
	if err := n.compilePolicy(); err != nil {
		t.Fatalf("compilePolicy: %v", err)
	}
	return n
}

// TestServiceDeclarationTypeIsAbsentWithoutAService pins the fail-closed
// default: a navi that serves no service has no declaration to show, so
// NEITHER the declaration type NOR its operations detail type appears on the
// surface (the peer/peer_state opt-in precedent).
func TestServiceDeclarationTypeIsAbsentWithoutAService(t *testing.T) {
	clearProviderEnv(t)
	n := New("noservice", WithPlanCloseCheck(false),
		WithObjectAuthorizer(portal.AllowAll(), principal.MustParse("service:test")))

	types, err := n.objects.Types()
	if err != nil {
		t.Fatal(err)
	}
	for _, ty := range types {
		if ty.Name == TypeServiceDeclaration || ty.Name == TypeServiceOperation {
			t.Fatalf("a navi that serves no service must expose no %q type", ty.Name)
		}
	}
}

// TestServiceDeclarationTypeIsExposedReadOnly pins the shape: on a navi that
// DOES serve, the declaration type and its operations detail type are present,
// every field is ReadOnly, and neither declares an action — reading a type
// creates no capability and needs no new one.
func TestServiceDeclarationTypeIsExposedReadOnly(t *testing.T) {
	n := servingNavi(t, "9.9.9")

	types, err := n.objects.Types()
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]object.Type{}
	for _, ty := range types {
		byName[ty.Name] = ty
	}
	decl, ok := byName[TypeServiceDeclaration]
	if !ok {
		t.Fatal("a navi that serves a service must expose the service_declaration type")
	}
	if _, ok := byName[TypeServiceOperation]; !ok {
		t.Fatal("the declaration's operations detail type must be exposed")
	}
	for _, ty := range []object.Type{byName[TypeServiceDeclaration], byName[TypeServiceOperation]} {
		if len(ty.Actions) != 0 {
			t.Errorf("%s must declare no actions — it is a read-only report", ty.Name)
		}
		for _, f := range ty.Fields {
			if !f.ReadOnly {
				t.Errorf("%s: field %q is not ReadOnly", ty.Name, f.Name)
			}
		}
	}
	// The declaration reaches its operations through a declared detail, not an
	// opaque blob, so the generic toolkit renders them.
	if d, ok := decl.Detail(DetailOperations); !ok || d.Type != TypeServiceOperation {
		t.Errorf("declaration must declare an %q detail of type %q, got %+v", DetailOperations, TypeServiceOperation, d)
	}
}

// TestServiceDeclarationSingletonReportsTheComposedDeclaration pins the
// contents: the singleton row (id "declaration") reports the service name, the
// navi's version, and the registration facts, all read off the COMPOSED
// declaration rather than a literal.
func TestServiceDeclarationSingletonReportsTheComposedDeclaration(t *testing.T) {
	n := servingNavi(t, "9.9.9")

	objs, _, err := n.objects.List(TypeServiceDeclaration, object.Query{})
	if err != nil {
		t.Fatalf("List(service_declaration): %v", err)
	}
	if len(objs) != 1 {
		t.Fatalf("List returned %d rows, want the one singleton", len(objs))
	}
	got := objs[0].Fields
	if got["name"] != "demo" {
		t.Errorf("name = %v, want demo", got["name"])
	}
	if got["version"] != n.Version() {
		t.Errorf("version = %v, want the navi's version %q", got["version"], n.Version())
	}
	// No registration was declared, so the declaration reports that honestly.
	if got["registration_declared"] != false {
		t.Errorf("registration_declared = %v, want false (no WithServiceRegistration)", got["registration_declared"])
	}
	if relays, ok := got["relays"].([]string); !ok || len(relays) != 0 {
		t.Errorf("relays = %v, want an empty list", got["relays"])
	}

	// Get by the singleton id, and not-found for anything else.
	one, err := n.objects.Get(TypeServiceDeclaration, "declaration")
	if err != nil {
		t.Fatalf("Get(service_declaration, declaration): %v", err)
	}
	if one.ID != "declaration" {
		t.Errorf("singleton id = %q, want declaration", one.ID)
	}
	if _, err := n.objects.Get(TypeServiceDeclaration, "nope"); err == nil {
		t.Error("Get with an unknown id should be not-found")
	}
}

// TestServiceOperationsDetailYieldsOneRowPerOperation pins the operations
// detail: one row per DECLARED operation, carrying the operation's name, its
// declared kind (response for Op, stream for Stream — the shape is declared,
// never guessed), and the `call:<service>.<op>` capability it is authorized as.
func TestServiceOperationsDetailYieldsOneRowPerOperation(t *testing.T) {
	n := servingNavi(t, "9.9.9")

	rows, _, err := n.objects.Detail(TypeServiceDeclaration, "declaration", DetailOperations, object.Query{})
	if err != nil {
		t.Fatalf("Detail(service_declaration, declaration, operations): %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("operations detail returned %d rows, want one per declared operation", len(rows))
	}
	got := map[string]map[string]any{}
	for _, o := range rows {
		if o.Type != TypeServiceOperation {
			t.Errorf("operation row type = %q, want %q", o.Type, TypeServiceOperation)
		}
		got[o.Fields["name"].(string)] = o.Fields
	}
	if row, ok := got[opPing]; !ok {
		t.Errorf("no row for the request/response operation %q", opPing)
	} else if row["kind"] != string(service.OpKindResponse) {
		t.Errorf("%s kind = %v, want %q", opPing, row["kind"], service.OpKindResponse)
	} else if row["capability"] != "call:demo."+opPing {
		t.Errorf("%s capability = %v, want call:demo.%s", opPing, row["capability"], opPing)
	}
	if row, ok := got[opWatch]; !ok {
		t.Errorf("no row for the stream operation %q", opWatch)
	} else if row["kind"] != string(service.OpKindStream) {
		t.Errorf("%s kind = %v, want %q (a declared stream, never guessed)", opWatch, row["kind"], service.OpKindStream)
	} else if row["capability"] != "call:demo."+opWatch {
		t.Errorf("%s capability = %v, want call:demo.%s", opWatch, row["capability"], opWatch)
	}

	// An unknown detail is refused rather than silently empty.
	if _, _, err := n.objects.Detail(TypeServiceDeclaration, "declaration", "nope", object.Query{}); err == nil {
		t.Error("an unknown detail must be refused")
	}
}

// TestServiceDeclarationReportsTheDeclaredRegistration pins the ADR 0067
// projection: a navi that declares a registration reports it, with the relays
// it publishes to — a fact of the DECLARATION, not of the running door.
func TestServiceDeclarationReportsTheDeclaredRegistration(t *testing.T) {
	n := servingNavi(t, "9.9.9")
	// Declare the registration after the fact (the option is a plain field);
	// no door is built, because none is started — the descriptor reads the
	// declaration, not the lifecycle.
	n.serviceRegistrationOn = true
	n.serviceRegistrationRelays = []string{"/ip4/127.0.0.1/tcp/4001/p2p/abc"}

	one, err := n.objects.Get(TypeServiceDeclaration, "declaration")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if one.Fields["registration_declared"] != true {
		t.Errorf("registration_declared = %v, want true", one.Fields["registration_declared"])
	}
	relays, _ := one.Fields["relays"].([]string)
	if len(relays) != 1 || relays[0] != "/ip4/127.0.0.1/tcp/4001/p2p/abc" {
		t.Errorf("relays = %v, want the declared relay", one.Fields["relays"])
	}
}
