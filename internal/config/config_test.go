package config

import (
	"os"
	"path/filepath"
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
