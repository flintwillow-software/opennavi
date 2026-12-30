package navi

import (
	"errors"
	"testing"
)

func TestParsePathValidShapes(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want Path
	}{
		{"tool", "navi/bastilli/tools/thoughts_list", Path{Navi: "bastilli", Kind: PathTools, Tool: "thoughts_list"}},
		{"type", "navi/bastilli/types/thought", Path{Navi: "bastilli", Kind: PathTypes, Type: "thought"}},
		{"field", "navi/bastilli/types/thought/fields/prompt", Path{Navi: "bastilli", Kind: PathTypes, Type: "thought", Form: FormField, Member: "prompt"}},
		{"detail", "navi/bastilli/types/thought/details/transcript", Path{Navi: "bastilli", Kind: PathTypes, Type: "thought", Form: FormDetail, Member: "transcript"}},
		{"action", "navi/bastilli/types/thought/actions/pause", Path{Navi: "bastilli", Kind: PathTypes, Type: "thought", Form: FormAction, Member: "pause"}},
		{"portal", "navi/bastilli/portals/portal", Path{Navi: "bastilli", Kind: PathPortals, Portal: "portal"}},
		{"connector", "navi/bastilli/connectors/huly", Path{Navi: "bastilli", Kind: PathConnectors, Connector: "huly"}},
		{"connector tool", "navi/bastilli/connectors/huly/tools/github_issue_comment", Path{Navi: "bastilli", Kind: PathConnectors, Connector: "huly", Tool: "github_issue_comment"}},
		{"connector wildcard", "navi/bastilli/connectors/huly/*", Path{Navi: "bastilli", Kind: PathConnectors, Connector: "huly", Tool: "*"}},
		{"peer", "navi/bastilli/peers/navi:code", Path{Navi: "bastilli", Kind: PathPeers, Peer: "navi:code"}},
		{"topic scope", "navi/bastilli/topics/team", Path{Navi: "bastilli", Kind: PathTopics, Scope: "team"}},
		{"topic", "navi/bastilli/topics/team/alpha", Path{Navi: "bastilli", Kind: PathTopics, Scope: "team", Topic: "alpha"}},
		{"presence", "navi/bastilli/presence", Path{Navi: "bastilli", Kind: PathPresence}},
		{"queue", "navi/bastilli/queue", Path{Navi: "bastilli", Kind: PathQueue}},
		{"fleet navi +", "navi/+/tools/thoughts_list", Path{Navi: "+", Kind: PathTools, Tool: "thoughts_list"}},
		{"wildcard one segment", "navi/bastilli/types/+/fields/prompt", Path{Navi: "bastilli", Kind: PathTypes, Type: "+", Form: FormField, Member: "prompt"}},
		{"wildcard tool prefix", "navi/bastilli/tools/thoughts_*", Path{Navi: "bastilli", Kind: PathTools, Tool: "thoughts_*"}},
		{"navi whole wildcard", "navi/bastilli/*", Path{Navi: "bastilli", Kind: "*"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParsePath(tc.in)
			if err != nil {
				t.Fatalf("ParsePath(%q): %v", tc.in, err)
			}
			if got != tc.want {
				t.Errorf("ParsePath(%q) = %+v, want %+v", tc.in, got, tc.want)
			}
			if s := got.String(); s != tc.in {
				t.Errorf("String() = %q, want round-trip %q", s, tc.in)
			}
		})
	}
}

func TestParsePathRejects(t *testing.T) {
	for _, in := range []string{
		"",
		"   ",
		"bastilli/tools/x",                       // no navi root
		"navi",                                   // no navi name
		"navi/bastilli",                          // no kind
		"navi/bastilli/unknown/x",                // unknown kind
		"navi/bastilli/tools",                    // tool missing
		"navi/bastilli/tools/a/b",                // too deep
		"navi/bastilli/types",                    // type missing
		"navi/bastilli/types/thought/fields",     // member missing
		"navi/bastilli/types/thought/things/x",   // unknown type form
		"navi/bastilli/types/thought/fields/a/b", // too deep
		"navi/bastilli/portals",                  // portal missing
		"navi/bastilli/presence/x",               // presence takes none
		"navi/bastilli/queue/x",                  // queue takes none
		"navi/bastilli/peers",                    // peer missing
		"navi/bastilli/peers/notaref",            // malformed ref
		"navi/bastilli/topics",                   // scope missing
		"navi/bastilli/topics/a/b/c",             // too deep
		"navi//tools/x",                          // empty segment
		"navi/bastilli/tools/",                   // empty segment
		"navi/bastilli/tools/*/x",                // * not final
		"navi/bastilli/*/queue",                  // * not final
		"navi/bastilli/tools/a**",                // double *
		"navi/bastilli/tools/a+b",                // + inside a segment
		"navi/bastilli/connectors/huly/foo",      // connector sub-segment must be wildcard or tools/
		"navi/bastilli/connectors/huly/x/y",      // not tools/
	} {
		t.Run(in, func(t *testing.T) {
			if _, err := ParsePath(in); err == nil {
				t.Fatalf("ParsePath(%q) succeeded, want an error", in)
			} else if !errors.Is(err, ErrInvalid) {
				t.Errorf("ParsePath(%q) = %v, want ErrInvalid", in, err)
			}
		})
	}
}

func TestPathHasWildcard(t *testing.T) {
	for _, in := range []string{"navi/+/tools/x", "navi/bastilli/tools/*", "navi/bastilli/tools/thoughts_*", "navi/bastilli/*", "navi/bastilli/types/+/fields/p"} {
		p := MustParsePath(t, in)
		if !p.HasWildcard() {
			t.Errorf("%q must report a wildcard", in)
		}
	}
	for _, in := range []string{"navi/bastilli/tools/x", "navi/bastilli/peers/navi:code", "navi/bastilli/presence"} {
		p := MustParsePath(t, in)
		if p.HasWildcard() {
			t.Errorf("%q must not report a wildcard", in)
		}
	}
}

func TestPathCovers(t *testing.T) {
	cases := []struct {
		name      string
		rule      string
		target    string
		sensitive bool // the target is a compiled sensitive-field path
		covers    bool
	}{
		{"exact tool", "navi/bastilli/tools/shell_exec", "navi/bastilli/tools/shell_exec", false, true},
		{"other tool", "navi/bastilli/tools/shell_exec", "navi/bastilli/tools/thoughts_list", false, false},
		{"tool prefix wildcard", "navi/bastilli/tools/*", "navi/bastilli/tools/shell_exec", false, true},
		{"tool name prefix", "navi/bastilli/tools/thoughts_*", "navi/bastilli/tools/thoughts_list", false, true},
		{"tool name prefix miss", "navi/bastilli/tools/thoughts_*", "navi/bastilli/tools/thoughts", false, false},
		{"navi whole", "navi/bastilli/*", "navi/bastilli/types/thought", false, true},
		{"navi whole covers tool", "navi/bastilli/*", "navi/bastilli/tools/x", false, true},
		{"fleet navi plus", "navi/+/tools/*", "navi/other/tools/x", false, true},
		{"fleet navi plus one segment", "navi/bastilli/types/+/fields/prompt", "navi/bastilli/types/thought/fields/prompt", false, true},
		{"plus matches one segment", "navi/bastilli/topics/+/alpha", "navi/bastilli/topics/team/alpha", false, true},
		{"a longer rule does not cover a shorter target", "navi/bastilli/topics/team/alpha", "navi/bastilli/topics/team", false, false},
		{"prefix inheritance to field", "navi/bastilli/types/thought", "navi/bastilli/types/thought/fields/title", false, true},
		{"prefix inheritance to action", "navi/bastilli/types/thought", "navi/bastilli/types/thought/actions/pause", false, true},
		{"prefix inheritance to detail", "navi/bastilli/types/thought", "navi/bastilli/types/thought/details/transcript", false, true},
		{"type does not cover other type", "navi/bastilli/types/thought", "navi/bastilli/types/todo", false, false},
		{"different navi", "navi/bastilli/tools/x", "navi/other/tools/x", false, false},
		{"exact sensitive field", "navi/bastilli/types/thought/fields/secret", "navi/bastilli/types/thought/fields/secret", true, true},
		{"field wildcard covers sensitive", "navi/bastilli/types/thought/fields/*", "navi/bastilli/types/thought/fields/secret", true, true},
		{"field plus covers sensitive", "navi/bastilli/types/thought/fields/+", "navi/bastilli/types/thought/fields/secret", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rule := MustParsePath(t, tc.rule)
			target := MustParsePath(t, tc.target)
			target.Sensitive = tc.sensitive
			if got := rule.Covers(target); got != tc.covers {
				t.Errorf("%q.Covers(%q) = %v, want %v", tc.rule, tc.target, got, tc.covers)
			}
		})
	}
}

// TestPathCoversSensitiveCarveOut exercises the sensitive-field exception
// directly: a prefix rule does NOT inherit into a sensitive field.
func TestPathCoversSensitiveCarveOut(t *testing.T) {
	secret := MustParsePath(t, "navi/bastilli/types/thought/fields/secret")
	secret.Sensitive = true
	for _, rule := range []string{
		"navi/bastilli/types/thought",              // the type itself
		"navi/bastilli/types/*",                    // every type
		"navi/bastilli/*",                          // every kind
		"navi/+/types/thought",                     // fleet, one navi
		"navi/bastilli/types/thought/fields/title", // a DIFFERENT field
	} {
		r := MustParsePath(t, rule)
		if r.Covers(secret) {
			t.Errorf("%q must NOT cover the sensitive field %s", rule, secret)
		}
	}
	for _, rule := range []string{
		"navi/bastilli/types/thought/fields/secret",
		"navi/bastilli/types/thought/fields/*",
		"navi/bastilli/types/thought/fields/+",
		"navi/bastilli/types/+/fields/secret",
	} {
		r := MustParsePath(t, rule)
		if !r.Covers(secret) {
			t.Errorf("%q must cover the sensitive field %s", rule, secret)
		}
	}
	// A NON-sensitive field is still inherited by a type prefix rule.
	title := MustParsePath(t, "navi/bastilli/types/thought/fields/title")
	if !MustParsePath(t, "navi/bastilli/types/thought").Covers(title) {
		t.Error("a type rule must cover its non-sensitive fields")
	}
}

func MustParsePath(t *testing.T, s string) Path {
	t.Helper()
	p, err := ParsePath(s)
	if err != nil {
		t.Fatalf("ParsePath(%q): %v", s, err)
	}
	return p
}

func TestPathVerbs(t *testing.T) {
	cases := map[string]Verb{
		"navi/bastilli/tools/x":                          VerbCall,
		"navi/bastilli/connectors/huly":                  VerbCall,
		"navi/bastilli/types/thought":                    VerbRead,
		"navi/bastilli/types/thought/fields/title":       VerbRead,
		"navi/bastilli/types/thought/details/transcript": VerbRead,
		"navi/bastilli/types/thought/actions/pause":      VerbAct,
		"navi/bastilli/portals/portal":                   VerbConnect,
		"navi/bastilli/peers/navi:code":                  VerbSend,
		"navi/bastilli/topics/team":                      VerbPub,
		"navi/bastilli/presence":                         VerbRead,
		"navi/bastilli/queue":                            VerbEnqueue,
	}
	for in, verb := range cases {
		p := MustParsePath(t, in)
		if !p.AdmitsVerb(verb) {
			t.Errorf("%q must admit %s", in, verb)
		}
	}
	// A topic admits BOTH pub and sub; a tool admits neither read nor act.
	topic := MustParsePath(t, "navi/bastilli/topics/team")
	if !topic.AdmitsVerb(VerbSub) {
		t.Error("a topic must admit sub as well as pub")
	}
	tool := MustParsePath(t, "navi/bastilli/tools/x")
	if tool.AdmitsVerb(VerbRead) || tool.AdmitsVerb(VerbAct) {
		t.Error("a tool admits only call")
	}
}
