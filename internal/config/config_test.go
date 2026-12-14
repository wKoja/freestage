package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A secret.key left empty or cut short (a disk that filled up during the
// first write, a bad restore) must stop the server. Starting with it would
// sign playback tokens and derive the MediaMTX secret from a key anyone can
// guess.
func TestShortSecretFileIsRefused(t *testing.T) {
	t.Setenv("FREESTAGE_SECRET", "")
	for _, content := range []string{"", "\n", "   \n", "0123456789abcdef0123456789abcde\n"} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "secret.key"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		c := &Config{DataDir: dir}
		if err := c.LoadSecrets(); err == nil {
			t.Errorf("secret.key %q was accepted", content)
		}
	}
}

// The secret generated on first run is kept and used again on the next.
func TestGeneratedSecretPersists(t *testing.T) {
	t.Setenv("FREESTAGE_SECRET", "")
	dir := t.TempDir()
	first := &Config{DataDir: dir}
	if err := first.LoadSecrets(); err != nil {
		t.Fatal(err)
	}
	if len(first.Secret) < 32 {
		t.Fatalf("generated a %d-byte secret", len(first.Secret))
	}
	second := &Config{DataDir: dir}
	if err := second.LoadSecrets(); err != nil {
		t.Fatal(err)
	}
	if string(second.Secret) != string(first.Secret) {
		t.Fatal("the secret changed between starts")
	}
}

// The footer links to FREESTAGE_SOURCE_URL on every public page, so anything
// that isn't a plain web address (a javascript: URL, a relative path) must stop
// the server instead of reaching the page.
func TestSourceURLMustBeWebAddress(t *testing.T) {
	for _, bad := range []string{"javascript:alert(1)", "/relative", "ftp://x.test/r", "https://"} {
		t.Setenv("FREESTAGE_SOURCE_URL", bad)
		if _, err := Load(); err == nil {
			t.Errorf("FREESTAGE_SOURCE_URL=%q was accepted", bad)
		}
	}
	t.Setenv("FREESTAGE_SOURCE_URL", "https://git.example.org/me/freestage")
	if c, err := Load(); err != nil || c.SourceURL != "https://git.example.org/me/freestage" {
		t.Fatalf("got %+v, %v", c, err)
	}
	t.Setenv("FREESTAGE_SOURCE_URL", "")
	if c, err := Load(); err != nil || c.SourceURL != DefaultSourceURL {
		t.Fatalf("default: got %+v, %v", c, err)
	}
}

// A build without a source address (make build, docker compose --build before
// the first release) shows the footer without a link rather than a
// placeholder address that may belong to a stranger.
func TestUnsetSourceURLMeansNoLink(t *testing.T) {
	t.Setenv("FREESTAGE_SOURCE_URL", "")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.SourceURL != "" {
		t.Fatalf("source builds link to %q", c.SourceURL)
	}
}

// FREESTAGE_SETUP_CODE lets an operator (Freestage Cloud) set the first-run
// code and send it in a claim link: letters and digits, 8 to 64 of them.
func TestSetupCodeMustBeLettersAndDigits(t *testing.T) {
	for _, bad := range []string{"short", "has space 123", strings.Repeat("A", 65), "dash-ed-code"} {
		t.Setenv("FREESTAGE_SETUP_CODE", bad)
		if _, err := Load(); err == nil {
			t.Errorf("FREESTAGE_SETUP_CODE=%q was accepted", bad)
		}
	}
	t.Setenv("FREESTAGE_SETUP_CODE", "Claim2026Abc")
	if c, err := Load(); err != nil || c.SetupCode != "CLAIM2026ABC" {
		t.Fatalf("got %+v, %v", c, err)
	}
	t.Setenv("FREESTAGE_SETUP_CODE", "")
	if c, err := Load(); err != nil || c.SetupCode != "" {
		t.Fatalf("unset: got %+v, %v", c, err)
	}
}

// The recording storage limit is opt-in and needs the folder MediaMTX
// records into, to measure it.
func TestRecordingLimitNeedsTheFolder(t *testing.T) {
	t.Setenv("FREESTAGE_RECORDINGS_DIR", "")
	t.Setenv("FREESTAGE_RECORDING_MAX_GB", "")
	t.Setenv("FREESTAGE_RECORDING_MIN_FREE_GB", "")
	if c, err := Load(); err != nil || c.RecordingsDir != "" || c.Limits.RecordingMaxGB != 0 || c.Limits.RecordingMinFreeGB != 0 {
		t.Fatalf("unset: %+v, %v", c, err)
	}
	t.Setenv("FREESTAGE_RECORDING_MAX_GB", "50")
	if _, err := Load(); err == nil {
		t.Fatal("a cap without FREESTAGE_RECORDINGS_DIR was accepted")
	}
	t.Setenv("FREESTAGE_RECORDINGS_DIR", "/recordings")
	t.Setenv("FREESTAGE_RECORDING_MIN_FREE_GB", "5")
	c, err := Load()
	if err != nil || c.RecordingsDir != "/recordings" || c.Limits.RecordingMaxGB != 50 || c.Limits.RecordingMinFreeGB != 5 {
		t.Fatalf("set: %+v, %v", c, err)
	}
	if c.Limits.RecordingMaxBytes() != 50<<30 || c.Limits.RecordingMinFreeBytes() != 5<<30 {
		t.Fatalf("bytes: %d, %d", c.Limits.RecordingMaxBytes(), c.Limits.RecordingMinFreeBytes())
	}
	t.Setenv("FREESTAGE_RECORDING_MAX_GB", "-1")
	if _, err := Load(); err == nil {
		t.Fatal("a negative cap was accepted")
	}
}
