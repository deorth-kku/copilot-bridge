package sshconfig

import (
	"os"
	"path/filepath"
	"testing"
)

// fixture mirrors the SHAPE of a real ssh config (fictional hosts).
const fixture = `# a comment line
host alpha
HostName alpha.example

Host BETA GAMMA
	HostName shared.example
host solo
HostName 192.0.2.10
Host ignored
User somebody
Port 2222
host trailing
`

func writeFixture(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(p, []byte(fixture), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoad(t *testing.T) {
	cfg, err := Load(writeFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	// Fold the entries: the last entry for a Host pattern wins (a
	// HostName line extends its block's patterns).
	byHost := map[string]string{}
	for _, e := range cfg.Entries {
		byHost[e.Host] = e.HostName
	}
	want := map[string]string{
		"alpha":    "alpha.example",
		"beta":     "shared.example",
		"gamma":    "shared.example",
		"solo":     "192.0.2.10",
		"ignored":  "",
		"trailing": "",
	}
	for h, hn := range want {
		if got := byHost[h]; got != hn {
			t.Errorf("host %q: HostName = %q, want %q", h, got, hn)
		}
	}
	if len(byHost) != len(want) {
		t.Errorf("parsed %d hosts, want %d: %v", len(byHost), len(want), byHost)
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope")); err == nil {
		t.Fatal("want an error for a missing config file")
	}
}

