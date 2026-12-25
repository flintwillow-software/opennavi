package service_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/service"
	"github.com/flintwillow-software/opennavi/tool"
)

func schema(t *testing.T, raw string) tool.Schema {
	t.Helper()
	s, err := tool.ParseSchema([]byte(raw))
	if err != nil {
		t.Fatalf("parse schema: %v", err)
	}
	return s
}

func TestDeclarationValidate(t *testing.T) {
	ok := service.Declaration{
		Name: "demo",
		Operations: []service.Operation{{
			Name: "search",
			Def:  tool.Def{Name: "demo_search", InputSchema: schema(t, `{"type":"object"}`)},
		}},
	}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid declaration refused: %v", err)
	}
	cases := map[string]service.Declaration{
		"no name":       {Operations: ok.Operations},
		"no operations": {Name: "demo"},
		"unnamed operation": {Name: "demo", Operations: []service.Operation{{
			Def: tool.Def{Name: "demo_search", InputSchema: schema(t, `{"type":"object"}`)},
		}}},
		"duplicate operation": {Name: "demo", Operations: []service.Operation{
			{Name: "search", Def: tool.Def{Name: "demo_search", InputSchema: schema(t, `{"type":"object"}`)}},
			{Name: "search", Def: tool.Def{Name: "demo_search", InputSchema: schema(t, `{"type":"object"}`)}},
		}},
		"no schema": {Name: "demo", Operations: []service.Operation{{Name: "search", Def: tool.Def{Name: "demo_search"}}}},
	}
	for name, decl := range cases {
		if err := decl.Validate(); err == nil {
			t.Errorf("%s: Validate accepted a malformed declaration", name)
		}
	}
}

func TestDeclarationOperationLookup(t *testing.T) {
	decl := service.Declaration{Name: "demo", Operations: []service.Operation{{
		Name: "search",
		Def:  tool.Def{Name: "demo_search", InputSchema: schema(t, `{"type":"object"}`)},
	}}}
	if _, ok := decl.Operation("search"); !ok {
		t.Fatal("declared operation not found")
	}
	if _, ok := decl.Operation("nope"); ok {
		t.Fatal("undeclared operation found")
	}
}

func TestOperationSchemaSurvivesJSON(t *testing.T) {
	decl := service.Declaration{Name: "demo", Operations: []service.Operation{{
		Name: "search",
		Def:  tool.Def{Name: "demo_search", Description: "d", InputSchema: schema(t, `{"type":"object","properties":{"q":{"type":"string"}}}`)},
	}}}
	body, err := jsonMarshal(decl)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back service.Declaration
	if err := jsonUnmarshal(body, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !bytes.Equal(back.Operations[0].Def.InputSchema.Raw(), decl.Operations[0].Def.InputSchema.Raw()) {
		t.Fatalf("schema changed over JSON: %s -> %s", decl.Operations[0].Def.InputSchema.Raw(), back.Operations[0].Def.InputSchema.Raw())
	}
}

func TestFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	want := &service.Frame{Version: service.WireVersion, Type: service.FrameResult, Re: "abc", Result: "hello"}
	if err := service.WriteFrame(&buf, want, 0); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := service.ReadFrame(&buf, 0)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got.Type != want.Type || got.Re != want.Re || got.Result != want.Result || got.Version != want.Version {
		t.Fatalf("round trip = %+v, want %+v", got, want)
	}
}

func TestFrameTooLargeIsRefused(t *testing.T) {
	var buf bytes.Buffer
	if err := service.WriteFrame(&buf, &service.Frame{Version: 1, Type: service.FrameResult, Result: strings.Repeat("x", 64)}, 16); !errors.Is(err, service.ErrFrameTooLarge) {
		t.Fatalf("write oversize frame err = %v, want ErrFrameTooLarge", err)
	}
	// A header announcing an oversize body is refused before allocation.
	body := []byte{0, 0, 0, 200}
	if _, err := service.ReadFrame(bytes.NewReader(body), 16); !errors.Is(err, service.ErrFrameTooLarge) {
		t.Fatalf("read oversize frame err = %v, want ErrFrameTooLarge", err)
	}
}

func TestCodeFor(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{service.ErrVersionUnsupported, service.CodeVersion},
		{service.ErrUnknownOperation, service.CodeUnknownOperation},
		{service.ErrCallerUnverified, service.CodeUnverified},
		{service.ErrCallExpired, service.CodeExpired},
		{service.ErrCallerRefused, service.CodeRefused},
		{service.ErrMalformedFrame, service.CodeMalformed},
		{service.ErrFrameTooLarge, service.CodeTooLarge},
		{errors.New("other"), service.CodeInternal},
	}
	for _, c := range cases {
		if got := service.CodeFor(c.err); got != c.want {
			t.Errorf("CodeFor(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}

func TestCallSignAndVerify(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	ref, _ := principal.New(principal.KindNavi, "caller")
	call, err := service.NewCall(ref, "demo", "search", map[string]any{"q": "x"}, time.Now())
	if err != nil {
		t.Fatalf("new call: %v", err)
	}
	if err := service.SignCall(call, ref, priv); err != nil {
		t.Fatalf("sign: %v", err)
	}
	verify := func(caller principal.Ref, payload, sig []byte) error {
		if caller != ref || !ed25519.Verify(pub, payload, sig) {
			return errors.New("no")
		}
		return nil
	}
	got, err := service.VerifyCall(call, time.Now(), verify, 0)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got != ref {
		t.Fatalf("verified caller = %s, want %s", got, ref)
	}

	// Tampering with the args breaks the signature.
	call.Args["q"] = "tampered"
	if _, err := service.VerifyCall(call, time.Now(), verify, 0); !errors.Is(err, service.ErrCallerUnverified) {
		t.Fatalf("tampered call verify err = %v, want ErrCallerUnverified", err)
	}
}

func TestVerifyCallRejectsAnUnpinnedCaller(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	ref, _ := principal.New(principal.KindNavi, "caller")
	call, _ := service.NewCall(ref, "demo", "search", nil, time.Now())
	if err := service.SignCall(call, ref, priv); err != nil {
		t.Fatalf("sign: %v", err)
	}
	verify := func(principal.Ref, []byte, []byte) error { return errors.New("unknown") }
	if _, err := service.VerifyCall(call, time.Now(), verify, 0); !errors.Is(err, service.ErrCallerUnverified) {
		t.Fatalf("err = %v, want ErrCallerUnverified", err)
	}
	// A nil verifier is refused, never defaulted open.
	if _, err := service.VerifyCall(call, time.Now(), nil, 0); !errors.Is(err, service.ErrCallerUnverified) {
		t.Fatalf("nil verifier err = %v, want ErrCallerUnverified", err)
	}
}

func TestVerifyCallClockSkew(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	ref, _ := principal.New(principal.KindNavi, "caller")
	verify := func(_ principal.Ref, payload, sig []byte) error {
		if !ed25519.Verify(pub, payload, sig) {
			return errors.New("bad")
		}
		return nil
	}
	future, _ := service.NewCall(ref, "demo", "search", nil, time.Now().Add(time.Hour))
	if err := service.SignCall(future, ref, priv); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if _, err := service.VerifyCall(future, time.Now(), verify, 0); !errors.Is(err, service.ErrCallExpired) {
		t.Fatalf("future call err = %v, want ErrCallExpired", err)
	}
}

func TestVerifyCallRejectsAnUnsupportedVersion(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	ref, _ := principal.New(principal.KindNavi, "caller")
	call, _ := service.NewCall(ref, "demo", "search", nil, time.Now())
	call.Version = 999
	if err := service.SignCall(call, ref, priv); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if _, err := service.VerifyCall(call, time.Now(), func(principal.Ref, []byte, []byte) error { return nil }, 0); !errors.Is(err, service.ErrVersionUnsupported) {
		t.Fatalf("err = %v, want ErrVersionUnsupported", err)
	}
}

func TestSignCallRejectsAMismatchedCaller(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	ref, _ := principal.New(principal.KindNavi, "caller")
	other, _ := principal.New(principal.KindNavi, "other")
	call, _ := service.NewCall(ref, "demo", "search", nil, time.Now())
	if err := service.SignCall(call, other, priv); err == nil {
		t.Fatal("SignCall accepted a call whose caller is not the signing identity")
	}
}
