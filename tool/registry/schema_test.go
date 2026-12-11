package registry

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

func mustParse(t *testing.T, raw string) Schema {
	t.Helper()
	s, err := ParseSchema(json.RawMessage(raw))
	if err != nil {
		t.Fatalf("ParseSchema(%s): %v", raw, err)
	}
	return s
}

func mustValidate(t *testing.T, s Schema, args string) error {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(json.RawMessage(args), &m); err != nil {
		t.Fatalf("test args not an object: %v", err)
	}
	c := newSchemaChecker()
	return c.Validate(s, m)
}

func TestSchemaAcceptsValidObject(t *testing.T) {
	s := mustParse(t, `{
		"type": "object",
		"required": ["path", "depth"],
		"properties": {
			"path":  {"type": "string", "minLength": 1},
			"depth": {"type": "integer", "minimum": 1, "maximum": 10},
			"tags":  {"type": "array", "items": {"type": "string"}, "minItems": 1}
		}
	}`)
	if err := mustValidate(t, s, `{"path":"a.go","depth":3,"tags":["x"]}`); err != nil {
		t.Errorf("valid arguments rejected: %v", err)
	}
}

func TestSchemaRequiredMissing(t *testing.T) {
	s := mustParse(t, `{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}`)
	err := mustValidate(t, s, `{}`)
	if err == nil || !strings.Contains(err.Error(), `missing required property "path"`) {
		t.Errorf("err = %v, want missing required property", err)
	}
}

func TestSchemaTypeMismatch(t *testing.T) {
	s := mustParse(t, `{"type":"object","properties":{"depth":{"type":"integer"}}}`)
	err := mustValidate(t, s, `{"depth":"deep"}`)
	if err == nil || !strings.Contains(err.Error(), "expected type integer") {
		t.Errorf("err = %v, want type mismatch", err)
	}
}

func TestSchemaIntegerIsSubsetOfNumber(t *testing.T) {
	s := mustParse(t, `{"type":"object","properties":{"n":{"type":"number"}}}`)
	if err := mustValidate(t, s, `{"n":3}`); err != nil {
		t.Errorf("integer value rejected for number type: %v", err)
	}
}

func TestSchemaAdditionalPropertiesFalse(t *testing.T) {
	s := mustParse(t, `{
		"type": "object",
		"properties": {"path": {"type": "string"}},
		"additionalProperties": false
	}`)
	err := mustValidate(t, s, `{"path":"a.go","surprise":1}`)
	if err == nil || !strings.Contains(err.Error(), `unexpected property "surprise"`) {
		t.Errorf("err = %v, want unexpected property", err)
	}
}

func TestSchemaAdditionalPropertiesSchema(t *testing.T) {
	s := mustParse(t, `{
		"type": "object",
		"properties": {"path": {"type": "string"}},
		"additionalProperties": {"type": "boolean"}
	}`)
	if err := mustValidate(t, s, `{"path":"a.go","flag":true}`); err != nil {
		t.Errorf("valid additional property rejected: %v", err)
	}
	if err := mustValidate(t, s, `{"path":"a.go","flag":"yes"}`); err == nil {
		t.Error("wrong-typed additional property accepted")
	}
}

func TestSchemaEnum(t *testing.T) {
	s := mustParse(t, `{"type":"object","properties":{"format":{"enum":["text","json"]}}}`)
	if err := mustValidate(t, s, `{"format":"json"}`); err != nil {
		t.Errorf("allowed enum value rejected: %v", err)
	}
	if err := mustValidate(t, s, `{"format":"yaml"}`); err == nil {
		t.Error("disallowed enum value accepted")
	}
}

func TestSchemaBounds(t *testing.T) {
	s := mustParse(t, `{"type":"object","properties":{
		"n": {"type":"integer","minimum":1,"maximum":5},
		"s": {"type":"string","minLength":2,"maxLength":4},
		"a": {"type":"array","minItems":1,"maxItems":2}
	}}`)
	if err := mustValidate(t, s, `{"n":0}`); err == nil {
		t.Error("below-minimum accepted")
	}
	if err := mustValidate(t, s, `{"n":6}`); err == nil {
		t.Error("above-maximum accepted")
	}
	if err := mustValidate(t, s, `{"s":"a"}`); err == nil {
		t.Error("below-minLength accepted")
	}
	if err := mustValidate(t, s, `{"s":"abcde"}`); err == nil {
		t.Error("above-maxLength accepted")
	}
	if err := mustValidate(t, s, `{"a":[]}`); err == nil {
		t.Error("below-minItems accepted")
	}
	if err := mustValidate(t, s, `{"a":[1,2,3]}`); err == nil {
		t.Error("above-maxItems accepted")
	}
	if err := mustValidate(t, s, `{"n":3,"s":"ab","a":[1]}`); err != nil {
		t.Errorf("in-bounds values rejected: %v", err)
	}
}

func TestSchemaEmptyObjectAcceptsAnything(t *testing.T) {
	s := mustParse(t, `{}`)
	if err := mustValidate(t, s, `{"anything":["goes",true,1]}`); err != nil {
		t.Errorf("empty schema rejected valid object: %v", err)
	}
}

func TestSchemaNestedObjects(t *testing.T) {
	s := mustParse(t, `{
		"type": "object",
		"properties": {
			"options": {
				"type": "object",
				"required": ["mode"],
				"properties": {"mode": {"type": "string"}}
			}
		}
	}`)
	if err := mustValidate(t, s, `{"options":{"mode":"fast"}}`); err != nil {
		t.Errorf("valid nested object rejected: %v", err)
	}
	err := mustValidate(t, s, `{"options":{}}`)
	if err == nil || !strings.Contains(err.Error(), "options.mode") {
		t.Errorf("err = %v, want nested-path error", err)
	}
}

func TestParseSchemaRejectsNonObject(t *testing.T) {
	if _, err := ParseSchema(json.RawMessage(`[]`)); err == nil {
		t.Error("array schema accepted")
	}
	if _, err := ParseSchema(json.RawMessage(`not json`)); err == nil {
		t.Error("non-JSON schema accepted")
	}
	if _, err := ParseSchema(nil); err == nil {
		t.Error("empty schema accepted")
	}
}

// TestValidateArgsIsTheExportedEntryPoint pins the surface the typed-object
// surface validates action arguments through (ADR 0017 decision 4): a nil
// argument map is an empty object, so a missing required property reads as
// missing rather than as a type error.
func TestValidateArgsIsTheExportedEntryPoint(t *testing.T) {
	raw := json.RawMessage(`{
		"type": "object",
		"properties": {"priority": {"type": "integer", "minimum": 1}},
		"required": ["priority"]
	}`)
	if err := ValidateArgs(raw, nil); err == nil || !strings.Contains(err.Error(), "missing required") {
		t.Fatalf("ValidateArgs(nil) = %v, want a missing-required error", err)
	}
	if err := ValidateArgs(raw, map[string]any{"priority": 3}); err != nil {
		t.Fatalf("ValidateArgs(valid) = %v, want nil", err)
	}
	if err := ValidateArgs(raw, map[string]any{"priority": 0}); err == nil {
		t.Fatal("ValidateArgs must enforce the minimum")
	}
	if err := ValidateArgs(json.RawMessage(`not json`), map[string]any{}); err == nil {
		t.Fatal("ValidateArgs must report a malformed schema")
	}
}

// ── NAVI-651: the schema cache must be safe under concurrent dispatch ──────

// TestSchemaCheckerConcurrentValidate is the regression test for NAVI-651. One
// schemaChecker is shared by every Dispatch on a Registry, and the bridge
// dispatches each tool call on its own goroutine — so parallel tool calls
// reach Validate simultaneously. Before the cache was guarded, two goroutines
// missing the cache together wrote the map at once, which is a
// `fatal error: concurrent map writes`: the process dies, so this test aborts
// the whole test binary rather than failing a single case.
//
// Run under -race to catch the unsynchronized access directly; without it, the
// crash is probabilistic (the runtime only detects concurrent writes when they
// actually overlap).
func TestSchemaCheckerConcurrentValidate(t *testing.T) {
	c := newSchemaChecker()
	// Distinct schemas guarantee concurrent misses: each goroutine compiles and
	// inserts a key no other goroutine is inserting, while they all share the
	// one map.
	const n = 64
	schemas := make([]Schema, n)
	for i := range schemas {
		schemas[i] = mustParse(t, `{"type":"object","required":["id"],"properties":{"id":{"type":"integer","minimum":0}}}`+strings.Repeat(" ", i))
	}

	var wg sync.WaitGroup
	wg.Add(n)
	for i := range schemas {
		go func(s Schema) {
			defer wg.Done()
			var m map[string]any
			if err := json.Unmarshal([]byte(`{"id":7}`), &m); err != nil {
				t.Errorf("test args not an object: %v", err)
				return
			}
			// Repeat so readers and writers interleave on a shared map.
			for k := 0; k < 4; k++ {
				if err := c.Validate(s, m); err != nil {
					t.Errorf("concurrent validate: %v", err)
					return
				}
			}
		}(schemas[i])
	}
	wg.Wait()
}

// TestSchemaCheckerConcurrentSameSchema exercises the same key from every
// goroutine, so concurrent misses collide on ONE cache entry — the interleaving
// where the write-lock re-check matters.
func TestSchemaCheckerConcurrentSameSchema(t *testing.T) {
	c := newSchemaChecker()
	s := mustParse(t, `{"type":"object","required":["id"],"properties":{"id":{"type":"integer"}}}`)

	var m map[string]any
	if err := json.Unmarshal([]byte(`{"id":1}`), &m); err != nil {
		t.Fatalf("test args not an object: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(32)
	for i := 0; i < 32; i++ {
		go func() {
			defer wg.Done()
			if err := c.Validate(s, m); err != nil {
				t.Errorf("concurrent validate: %v", err)
			}
		}()
	}
	wg.Wait()
}
