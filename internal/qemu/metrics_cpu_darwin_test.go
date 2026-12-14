//go:build darwin

package qemu

import (
	"testing"
	"time"
)

func TestParsePsCPUTime(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want time.Duration
		ok   bool
	}{
		{"just started", "0:00.12", 120 * time.Millisecond, true},
		{"long running", "111:52.05", 111*time.Minute + 52*time.Second + 50*time.Millisecond, true},
		{"over 100 minutes", "12345:06.78", 12345*time.Minute + 6*time.Second + 780*time.Millisecond, true},
		{"leading and trailing space", "  0:01.50\n", 1500 * time.Millisecond, true},
		{"single digit fraction", "1:02.5", time.Minute + 2*time.Second + 500*time.Millisecond, true},
		{"empty", "", 0, false},
		{"no fraction", "12:34", 0, false},
		{"hours field", "1:02:03.00", 0, false},
		{"negative minutes", "-1:00.00", 0, false},
		{"garbage", "abc", 0, false},
		{"seconds out of range", "1:60.00", 0, false},
		{"fraction too long", "0:00.123", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parsePsCPUTime(tc.in)
			if tc.ok {
				if err != nil {
					t.Fatalf("parse(%q): %v", tc.in, err)
				}
				if got != tc.want {
					t.Fatalf("parse(%q) = %s, want %s", tc.in, got, tc.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("parse(%q) = %s, want error", tc.in, got)
			}
		})
	}
}
