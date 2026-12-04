package linksocks

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/rs/zerolog"
)

type fixedAccessResolver struct {
	addresses []net.IPAddr
	err       error
}

func (r fixedAccessResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return r.addresses, r.err
}

func TestEntryAccessPinsTheFirstPermittedResolvedAddress(t *testing.T) {
	ac, err := NewAccessControl([]AccessRule{{
		Addrs: []string{"10.20.0.0/24"},
		Ports: []PortSpec{SinglePort(443)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	resolver := fixedAccessResolver{addresses: []net.IPAddr{
		{IP: net.ParseIP("203.0.113.9")},
		{IP: net.ParseIP("10.20.0.8")},
	}}

	got, err := resolveAccessControlledTarget(context.Background(), ac, "api.example", 443, resolver)
	if err != nil {
		t.Fatal(err)
	}
	if got != "10.20.0.8" {
		t.Fatalf("resolved target = %q, want pinned allowed address 10.20.0.8", got)
	}
}

func TestEntryAccessRejectsHostnameWhenNoResolvedAddressIsPermitted(t *testing.T) {
	ac, err := NewAccessControl([]AccessRule{{
		Addrs: []string{"10.20.0.0/24"},
		Ports: []PortSpec{SinglePort(443)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	resolver := fixedAccessResolver{addresses: []net.IPAddr{
		{IP: net.ParseIP("203.0.113.9")},
	}}

	if _, err := resolveAccessControlledTarget(context.Background(), ac, "api.example", 443, resolver); err == nil {
		t.Fatal("resolved hostname outside the permitted range")
	}
}

func TestEntryAccessFallsBackToRelayRulesWhenTokenRulesAreEmpty(t *testing.T) {
	global, err := NewAccessControl([]AccessRule{{
		Addrs: []string{"10.20.0.0/24"},
		Ports: []PortSpec{SinglePort(443)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption().WithEntryAccessControl(global))
	defer relay.Close()

	ctx := withAccessControl(context.Background(), &AccessControl{})
	resolver := fixedAccessResolver{addresses: []net.IPAddr{
		{IP: net.ParseIP("203.0.113.9")},
	}}
	if _, err := relay.entryTargetAddressWithResolver(ctx, "api.example", 443, resolver); err == nil {
		t.Fatal("empty token rules bypassed the relay-wide entry restrictions")
	}
}

func TestEntryAccessUsesNonEmptyTokenRules(t *testing.T) {
	global, err := NewAccessControl([]AccessRule{{
		Addrs: []string{"10.20.0.0/24"},
		Ports: []PortSpec{SinglePort(443)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	token, err := NewAccessControl([]AccessRule{{
		Addrs: []string{"192.0.2.0/24"},
		Ports: []PortSpec{SinglePort(443)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption().WithEntryAccessControl(global))
	defer relay.Close()

	ctx := withAccessControl(context.Background(), token)
	resolver := fixedAccessResolver{addresses: []net.IPAddr{
		{IP: net.ParseIP("192.0.2.7")},
		{IP: net.ParseIP("10.20.0.8")},
	}}
	got, err := relay.entryTargetAddressWithResolver(ctx, "api.example", 443, resolver)
	if err != nil {
		t.Fatal(err)
	}
	if got != "192.0.2.7" {
		t.Fatalf("resolved target = %q, want token-permitted address 192.0.2.7", got)
	}
}

func TestUnrestrictedEntryPreservesHostnameWithoutResolving(t *testing.T) {
	resolver := fixedAccessResolver{err: errors.New("resolver should not be called")}
	got, err := resolveAccessControlledTarget(context.Background(), nil, "api.example", 443, resolver)
	if err != nil {
		t.Fatal(err)
	}
	if got != "api.example" {
		t.Fatalf("unrestricted target = %q, want original hostname", got)
	}
}
