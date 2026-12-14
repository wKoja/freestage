package main

import (
	"bytes"
	"log/slog"
	"net/url"
	"strings"
	"testing"

	"freestage/internal/config"
)

func testConfig(code string) *config.Config {
	u, _ := url.Parse("https://site.example.test")
	return &config.Config{PublicURL: u, SetupCode: code}
}

// An operator's code arrives in the claim link, so it never goes in the log.
func TestOperatorSetupCodeIsNotLogged(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	if code := openSetup(testConfig("CLAIM2026ABC"), log); code != "CLAIM2026ABC" {
		t.Fatalf("code = %q, want the operator's", code)
	}
	if strings.Contains(buf.String(), "CLAIM2026ABC") || !strings.Contains(buf.String(), "https://site.example.test/setup") {
		t.Fatalf("log = %q, want the setup URL and no code", buf.String())
	}
}

// Without one, a random code is made and printed, as before.
func TestGeneratedSetupCodeIsLogged(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	code := openSetup(testConfig(""), log)
	if len(code) != 8 || !strings.Contains(buf.String(), "code="+code) {
		t.Fatalf("code %q, log %q: want an 8-character code in the log", code, buf.String())
	}
}
