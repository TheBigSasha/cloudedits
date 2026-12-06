package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A flag written after a positional argument is not parsed by the flag package; the command
// must refuse rather than run against the default data directory.
func TestPINRefusesFlagsAfterPositionals(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	dataDir := t.TempDir()
	for _, args := range [][]string{
		{"set", "2468", "--data-dir", dataDir},
		{"clear", "extra", "--data-dir", dataDir},
		{"status", "--bogus"},
	} {
		if code := cmdPIN(args); code != exitUsage {
			t.Fatalf("cmdPIN(%v) = %d, want exitUsage", args, code)
		}
	}
	// Nothing was written under the scratch HOME, i.e. the default data directory was not used.
	var wrote []string
	_ = filepath.Walk(home, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			wrote = append(wrote, p)
		}
		return nil
	})
	if len(wrote) > 0 {
		t.Fatalf("refused commands wrote files: %v", wrote)
	}
	if code := cmdPIN([]string{"--data-dir", dataDir, "status"}); code != exitOK {
		t.Fatalf("well-formed status = %d", code)
	}
}
