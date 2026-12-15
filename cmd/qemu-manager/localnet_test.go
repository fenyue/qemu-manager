package main

import (
	"net"
	"strings"
	"testing"
)

func TestCanonicalCIDR(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"192.168.1.51/24", "192.168.1.0/24"},
		{"192.168.1.0/24", "192.168.1.0/24"},
		{"10.1.2.3/8", "10.0.0.0/8"},
		{" 172.16.5.4/12 ", "172.16.0.0/12"},
	}
	for _, tc := range cases {
		got, err := canonicalCIDR(tc.in)
		if err != nil {
			t.Fatalf("canonicalCIDR(%q): %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("canonicalCIDR(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if _, err := canonicalCIDR("not-a-cidr"); err == nil {
		t.Error("canonicalCIDR accepted invalid input")
	}
}

func TestValidateCIDR(t *testing.T) {
	for _, ok := range []string{"192.168.1.0/24", "10.0.0.0/8", "172.16.0.0/12", "2001:db8::/64"} {
		if _, err := validateCIDR(ok); err != nil {
			t.Errorf("validateCIDR(%q) unexpectedly failed: %v", ok, err)
		}
	}
	for _, bad := range []string{"0.0.0.0/0", "10.0.0.0/7", "::/0", "2001:db8::/8", ""} {
		if _, err := validateCIDR(bad); err == nil {
			t.Errorf("validateCIDR(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestCIDRContains(t *testing.T) {
	cases := []struct {
		parent, child string
		want          bool
	}{
		{"192.168.0.0/16", "192.168.1.0/24", true},
		{"192.168.1.0/24", "192.168.0.0/16", false},
		{"10.0.0.0/8", "10.1.2.0/24", true},
		{"10.0.0.0/8", "192.168.1.0/24", false},
		{"0.0.0.0/0", "192.168.1.0/24", true},
		{"not-a-cidr", "192.168.1.0/24", false},
	}
	for _, tc := range cases {
		if got := cidrContains(tc.parent, tc.child); got != tc.want {
			t.Errorf("cidrContains(%q, %q) = %v, want %v", tc.parent, tc.child, got, tc.want)
		}
	}
}

func TestMergeCIDRs(t *testing.T) {
	cases := []struct {
		name             string
		existing, detect []string
		wantMerged       []string
		wantAdded        []string
	}{
		{
			name:       "covered by broader existing",
			existing:   []string{"192.168.0.0/16"},
			detect:     []string{"192.168.1.0/24"},
			wantMerged: []string{"192.168.0.0/16"},
			wantAdded:  nil,
		},
		{
			name:       "exact duplicate",
			existing:   []string{"192.168.1.0/24"},
			detect:     []string{"192.168.1.51/24"},
			wantMerged: []string{"192.168.1.0/24"},
			wantAdded:  nil,
		},
		{
			name:       "add ten range",
			existing:   []string{"192.168.1.0/24"},
			detect:     []string{"10.1.2.3/8"},
			wantMerged: []string{"10.0.0.0/8", "192.168.1.0/24"},
			wantAdded:  []string{"10.0.0.0/8"},
		},
		{
			name:       "broader detected is added",
			existing:   []string{"10.1.0.0/16"},
			detect:     []string{"10.0.0.0/8"},
			wantMerged: []string{"10.0.0.0/8", "10.1.0.0/16"},
			wantAdded:  []string{"10.0.0.0/8"},
		},
		{
			name:       "invalid existing preserved",
			existing:   []string{"not-a-cidr"},
			detect:     []string{"10.0.0.0/8"},
			wantMerged: []string{"10.0.0.0/8", "not-a-cidr"},
			wantAdded:  []string{"10.0.0.0/8"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			merged, added := mergeCIDRs(tc.existing, tc.detect)
			if strings.Join(merged, ",") != strings.Join(tc.wantMerged, ",") {
				t.Fatalf("merged = %v, want %v", merged, tc.wantMerged)
			}
			if strings.Join(added, ",") != strings.Join(tc.wantAdded, ",") {
				t.Fatalf("added = %v, want %v", added, tc.wantAdded)
			}
		})
	}
}

func TestLanSubnetsFromAddrs(t *testing.T) {
	addrs := []net.Addr{
		ipNet("192.168.1.51/24"),
		ipNet("10.1.2.3/8"),
		ipNet("169.254.1.1/16"),
		ipNet("127.0.0.1/8"),
		ipNet("2001:db8::1/64"),
	}
	got := lanSubnetsFromAddrs(addrs)
	want := []string{"10.0.0.0/8", "192.168.1.0/24"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("lanSubnetsFromAddrs = %v, want %v", got, want)
	}
}

func TestIsPhysicalLANInterface(t *testing.T) {
	up := net.FlagUp
	cases := []struct {
		name  string
		flags net.Flags
		want  bool
	}{
		{"en0", up, true},
		{"en7", up, true},
		{"utun3", up, false},
		{"bridge0", up, false},
		{"vmnet1", up, false},
		{"awdl0", up, false},
		{"lo0", up | net.FlagLoopback, false},
		{"en0", 0, false},
	}
	for _, tc := range cases {
		if got := isPhysicalLANInterface(tc.name, tc.flags); got != tc.want {
			t.Errorf("isPhysicalLANInterface(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestDefaultsCommand(t *testing.T) {
	got := defaultsCommand("AllowedEthernetLocalNetworkAddresses",
		[]string{"192.168.1.0/24", "10.0.0.0/8"})
	want := "/usr/bin/defaults write /Library/Preferences/com.apple.network.local-network.plist " +
		"AllowedEthernetLocalNetworkAddresses -array '192.168.1.0/24' '10.0.0.0/8'"
	if got != want {
		t.Fatalf("defaultsCommand = %q, want %q", got, want)
	}
}

func TestDedupeStrings(t *testing.T) {
	got := dedupeStrings([]string{"10.0.0.0/8", "10.0.0.0/8", "192.168.1.0/24"})
	if strings.Join(got, ",") != "10.0.0.0/8,192.168.1.0/24" {
		t.Fatalf("dedupeStrings = %v", got)
	}
	if got := dedupeStrings(nil); got != nil {
		t.Fatalf("dedupeStrings(nil) = %v, want nil", got)
	}
}

func ipNet(s string) net.Addr {
	ip, network, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	return &net.IPNet{IP: ip, Mask: network.Mask}
}
