package main

import "testing"

func TestReleaseStatus(t *testing.T) {
	for _, tc := range []struct {
		current, latest, want string
		available             bool
	}{
		{"v0.1.15", "v0.1.14", "Installed version is newer than the latest release (v0.1.14).", false},
		{"0.1.15+build", "v0.1.15", "Up to date.", false},
		{"v0.1.15", "v0.1.16", "Version v0.1.16 is available.", true},
		{"dev", "v0.1.15", "Could not compare the installed version with the latest release.", false},
		{"v0.1.15", "", "Could not compare the installed version with the latest release.", false},
	} {
		got, available := releaseStatus(tc.current, tc.latest)
		if got != tc.want || available != tc.available {
			t.Errorf("%s vs %s: got %q, %v", tc.current, tc.latest, got, available)
		}
	}
}
