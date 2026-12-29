package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestUpdateEnvKeys_RoundTripAndPreservation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.env")

	// Seed file with user comment and unrelated setting.
	initial := "# user note\nGHDRIVE_TRANSFERS=8\nGHDRIVE_TOKEN='old_tok'\n"
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	adversarial := map[string]string{
		"GHDRIVE_TOKEN": "ghp_newtok",
		"GHDRIVE_KEY":   `pass #with comment and "quotes" and 'single' and \slash and 日本語`,
		"GHDRIVE_REPO":  "alice/backup",
		"WITH_SPACE":    "  leading and trailing  ",
	}
	if err := UpdateEnvKeys(path, EnvPatch{
		Set:    adversarial,
		Delete: []string{"GHDRIVE_DEVICE_ID"},
	}); err != nil {
		t.Fatalf("UpdateEnvKeys failed: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "# user note") {
		t.Fatalf("expected user comment preserved, got:\n%s", raw)
	}
	if !strings.Contains(string(raw), "GHDRIVE_TRANSFERS=8") {
		t.Fatalf("expected unrelated key preserved, got:\n%s", raw)
	}

	parsed, err := ParseDotEnv(path)
	if err != nil {
		t.Fatalf("ParseDotEnv failed: %v", err)
	}
	for k, want := range adversarial {
		if got := parsed[k]; got != want {
			t.Errorf("key %s mismatch: got %q, want %q", k, got, want)
		}
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("expected mode 0600, got %o", info.Mode().Perm())
		}
	}

	// Deleting a key removes it cleanly without touching others.
	if err := UpdateEnvKeys(path, EnvPatch{
		Delete: []string{"GHDRIVE_KEY"},
	}); err != nil {
		t.Fatal(err)
	}
	parsed2, err := ParseDotEnv(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := parsed2["GHDRIVE_KEY"]; exists {
		t.Error("expected GHDRIVE_KEY deleted")
	}
	if parsed2["GHDRIVE_TOKEN"] != "ghp_newtok" {
		t.Error("expected GHDRIVE_TOKEN preserved after delete")
	}
}
