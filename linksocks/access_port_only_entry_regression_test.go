package linksocks

import (
	"context"
	"errors"
	"testing"
)

func TestEntryAccessPortOnlyRulesPreserveRemoteHostnameResolution(t *testing.T) {
	ac, err := NewAccessControl([]AccessRule{{
		Ports: []PortSpec{SinglePort(443)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	resolver := fixedAccessResolver{err: errors.New("local DNS should not be used")}

	got, err := resolveAccessControlledTarget(context.Background(), ac, "private.example", 443, resolver)
	if err != nil {
		t.Fatal(err)
	}
	if got != "private.example" {
		t.Fatalf("target = %q, want original hostname for remote resolution", got)
	}
}

func TestEntryAccessPortOnlyRulesStillRejectDisallowedPorts(t *testing.T) {
	ac, err := NewAccessControl([]AccessRule{{
		Ports: []PortSpec{SinglePort(443)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	resolver := fixedAccessResolver{err: errors.New("resolver should not be called")}

	if _, err := resolveAccessControlledTarget(context.Background(), ac, "private.example", 80, resolver); err == nil {
		t.Fatal("allowed a destination port outside the entry policy")
	}
}
