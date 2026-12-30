package connector

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/principal"
)

// resolverFunc adapts a function to IdentityResolver, so a test can script the
// navi's answer without building a trust store.
type resolverFunc func(context.Context, ExternalIdentity) (principal.Ref, bool, error)

func (f resolverFunc) ResolveIdentity(ctx context.Context, id ExternalIdentity) (principal.Ref, bool, error) {
	return f(ctx, id)
}

// TestAttributeAuthorWithoutAResolverKeepsTheServicePrincipal pins ADR 0068
// decision 4: absent the declaration (or absent the seam entirely), the event
// keeps the declared service principal and no link is consulted — the behaviour
// every connector had before the seam existed.
func TestAttributeAuthorWithoutAResolverKeepsTheServicePrincipal(t *testing.T) {
	service := principal.MustParse("connector:discord")
	now := time.Now()
	for name, deps := range map[string]Deps{
		"no resolver composed": {Identity: nil},
	} {
		att := AttributeAuthor(context.Background(), deps, AuthorRequest{
			Resolve:   true,
			Service:   service,
			Identity:  ExternalIdentity{Provider: "discord", Subject: "42", Display: "alice"},
			Transport: "discord",
			Channel:   ChannelConnector,
			At:        now,
		})
		if att.Origin != service {
			t.Errorf("%s: origin = %v, want the declared service principal", name, att.Origin)
		}
		if !att.Author.IsZero() {
			t.Errorf("%s: author = %v, want zero (nothing was resolved)", name, att.Author)
		}
		if att.Drop {
			t.Errorf("%s: drop = true, want false", name)
		}
	}

	// ResolveAuthor unset is the same answer even WITH a resolver composed: the
	// declaration is what opens the identity path, not the presence of the seam.
	called := false
	deps := Deps{Identity: resolverFunc(func(context.Context, ExternalIdentity) (principal.Ref, bool, error) {
		called = true
		return principal.MustParse("user:alice"), true, nil
	})}
	att := AttributeAuthor(context.Background(), deps, AuthorRequest{
		Resolve:   false,
		Service:   service,
		Identity:  ExternalIdentity{Provider: "discord", Subject: "42"},
		Transport: "discord",
		Channel:   ChannelConnector,
		At:        now,
	})
	if called {
		t.Error("a subscription that does not resolve authors consulted the resolver")
	}
	if att.Origin != service {
		t.Errorf("origin = %v, want the declared service principal", att.Origin)
	}
}

// TestAttributeAuthorOnAHitAttributesTheResolvedHuman pins ADR 0068 decision 5:
// a link hit makes the thought act as the human, and OriginInfo still carries
// the binding facts — the identity is Origin, the facts are how it arrived.
func TestAttributeAuthorOnAHitAttributesTheResolvedHuman(t *testing.T) {
	human := principal.MustParse("user:alice@example.com")
	now := time.Now()
	deps := Deps{Identity: resolverFunc(func(_ context.Context, id ExternalIdentity) (principal.Ref, bool, error) {
		if id.Provider != "discord" || id.Subject != "42" {
			t.Errorf("resolver got %+v, want the evidence handed up", id)
		}
		return human, true, nil
	})}
	att := AttributeAuthor(context.Background(), deps, AuthorRequest{
		Resolve:   true,
		Service:   principal.MustParse("connector:discord"),
		Identity:  ExternalIdentity{Provider: "discord", Subject: "42", Display: "alice"},
		Transport: "discord",
		Channel:   ChannelConnector,
		At:        now,
	})
	if att.Origin != human || att.Author != human {
		t.Errorf("origin/author = %v/%v, want the resolved human on both", att.Origin, att.Author)
	}
	if att.Drop {
		t.Error("drop = true on a hit, want false")
	}
	if att.Info.Transport != "discord" || att.Info.Channel != ChannelConnector || !att.Info.At.Equal(now) {
		t.Errorf("info = %+v, want the binding facts", att.Info)
	}
}

// TestAttributeAuthorOnAMissFailsClosed pins ADR 0068 decision 6: an unlinked
// author keeps the declared service principal, and a subscription that requires
// a known author drops the event instead.
func TestAttributeAuthorOnAMissFailsClosed(t *testing.T) {
	service := principal.MustParse("connector:discord")
	deps := Deps{Identity: resolverFunc(func(context.Context, ExternalIdentity) (principal.Ref, bool, error) {
		return principal.Ref{}, false, nil
	})}
	req := AuthorRequest{
		Resolve:   true,
		Service:   service,
		Identity:  ExternalIdentity{Provider: "discord", Subject: "42", Display: "alice"},
		Transport: "discord",
		Channel:   ChannelConnector,
		At:        time.Now(),
	}

	att := AttributeAuthor(context.Background(), deps, req)
	if att.Origin != service || !att.Author.IsZero() {
		t.Errorf("miss: origin/author = %v/%v, want the service principal and no author", att.Origin, att.Author)
	}
	if att.Drop {
		t.Error("miss without RequireKnownAuthor: drop = true, want false")
	}

	req.RequireKnown = true
	att = AttributeAuthor(context.Background(), deps, req)
	if !att.Drop {
		t.Error("miss with RequireKnownAuthor: drop = false, want true")
	}
}

// TestAttributeAuthorFailsClosedOnAResolutionError pins the fail-closed rule: a
// resolver that cannot answer is treated exactly as a miss, never as a default
// principal.
func TestAttributeAuthorFailsClosedOnAResolutionError(t *testing.T) {
	service := principal.MustParse("connector:huly")
	deps := Deps{Identity: resolverFunc(func(context.Context, ExternalIdentity) (principal.Ref, bool, error) {
		return principal.Ref{}, false, errors.New("trust directory unreadable")
	})}
	att := AttributeAuthor(context.Background(), deps, AuthorRequest{
		Resolve:   true,
		Service:   service,
		Identity:  ExternalIdentity{Provider: "huly", Subject: "social-9"},
		Transport: "huly",
		Channel:   ChannelConnector,
		At:        time.Now(),
	})
	if att.Origin != service {
		t.Errorf("origin = %v, want the declared service principal (fail closed)", att.Origin)
	}
	if !att.Author.IsZero() {
		t.Errorf("author = %v, want zero on a resolution failure", att.Author)
	}
}

// TestAttributeAuthorSkipsZeroEvidence pins that an event carrying no author at
// all — a Huly issue assignment, for one — resolves to nothing rather than
// asking the directory about an empty account.
func TestAttributeAuthorSkipsZeroEvidence(t *testing.T) {
	service := principal.MustParse("connector:huly")
	called := false
	deps := Deps{Identity: resolverFunc(func(context.Context, ExternalIdentity) (principal.Ref, bool, error) {
		called = true
		return principal.MustParse("user:alice"), true, nil
	})}
	att := AttributeAuthor(context.Background(), deps, AuthorRequest{
		Resolve:   true,
		Service:   service,
		Identity:  ExternalIdentity{},
		Transport: "huly",
		Channel:   ChannelConnector,
		At:        time.Now(),
	})
	if called {
		t.Error("a zero ExternalIdentity was handed to the resolver")
	}
	if att.Origin != service {
		t.Errorf("origin = %v, want the declared service principal", att.Origin)
	}
}

// TestCheckRequireKnownAuthor pins the composition-time rule (ADR 0068
// decisions 4 and 6): a subscription that requires a known author is only
// meaningful when the navi actually resolves authors, so the declaration is
// refused where it cannot be served rather than swallowing every event at
// runtime.
func TestCheckRequireKnownAuthor(t *testing.T) {
	cases := []struct {
		name                          string
		resolve, requireKnown, hasRes bool
		wantErr                       bool
	}{
		{"require without resolve", false, true, true, true},
		{"require with no resolver", true, true, false, true},
		{"require with a resolver", true, true, true, false},
		{"resolve only", true, false, false, false},
		{"neither", false, false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckRequireKnownAuthor("room", tc.resolve, tc.requireKnown, tc.hasRes)
			if tc.wantErr && err == nil {
				t.Fatalf("CheckRequireKnownAuthor(%v,%v,%v) = nil, want an error", tc.resolve, tc.requireKnown, tc.hasRes)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("CheckRequireKnownAuthor(%v,%v,%v) = %v, want nil", tc.resolve, tc.requireKnown, tc.hasRes, err)
			}
			if tc.wantErr && !strings.Contains(err.Error(), "room") {
				t.Errorf("error %q does not name the subscription", err)
			}
		})
	}
}
