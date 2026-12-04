package linksocks

import "testing"

func TestAccessControlRejectsMixedIPFamilyRanges(t *testing.T) {
	for _, addressRange := range []string{
		"192.0.2.1-2001:db8::1",
		"2001:db8::1-192.0.2.1",
	} {
		t.Run(addressRange, func(t *testing.T) {
			if _, err := NewAccessControl([]AccessRule{{Addrs: []string{addressRange}}}); err == nil {
				t.Fatalf("accepted mixed IPv4/IPv6 range %q", addressRange)
			}
		})
	}
}

func TestAccessControlAcceptsIPv4MappedIPv6Range(t *testing.T) {
	if _, err := NewAccessControl([]AccessRule{{
		Addrs: []string{"192.0.2.1-::ffff:192.0.2.255"},
	}}); err != nil {
		t.Fatalf("rejected an IPv4-mapped IPv6 range: %v", err)
	}
}

func TestAccessControlIPv4MappedCIDRMatchesFullSubnet(t *testing.T) {
	ac, err := NewAccessControl([]AccessRule{{Addrs: []string{"::ffff:192.0.2.0/120"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		host string
		want bool
	}{
		{"192.0.2.0", true},
		{"192.0.2.129", true},
		{"::ffff:192.0.2.255", true},
		{"192.0.3.0", false},
		{"2001:db8::1", false},
	} {
		if got := ac.Allow(tc.host, 443); got != tc.want {
			t.Errorf("Allow(%q) = %t, want %t", tc.host, got, tc.want)
		}
	}
}
