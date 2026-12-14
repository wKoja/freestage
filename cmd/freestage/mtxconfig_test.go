package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// Low-latency HLS stalled in hls.js (gaps where it skipped a segment's short
// last part), so both MediaMTX configurations serve plain fMP4 HLS: the one
// `freestage mediamtx-config` writes and the one docker compose mounts.
func TestMediaMTXConfigsServePlainHLS(t *testing.T) {
	var b strings.Builder
	if err := mtxConfigTemplate.Execute(&b, map[string]string{"Bind": "127.0.0.1", "Secret": "s", "AuthURL": "http://x"}); err != nil {
		t.Fatal(err)
	}
	deploy, err := os.ReadFile("../../deploy/mediamtx.yml")
	if err != nil {
		t.Fatal(err)
	}
	variant := regexp.MustCompile(`(?m)^hlsVariant: (\S+)`)
	for name, conf := range map[string]string{"mediamtx-config": b.String(), "deploy/mediamtx.yml": string(deploy)} {
		if m := variant.FindStringSubmatch(conf); m == nil || m[1] != "fmp4" {
			t.Errorf("%s: hlsVariant %v, want fmp4", name, m)
		}
		if strings.Contains(conf, "hlsPartDuration") {
			t.Errorf("%s still sets hlsPartDuration, which only low-latency HLS uses", name)
		}
	}
}
