// Package config loads runtime configuration from the environment.
//
// Everything an *operator* decides lives here: addresses, secrets, payment and
// mail credentials, and resource limits. Everything a *creator* decides (site
// name, tiers, channels) lives in the database and is edited in the studio.
// The split matters for managed hosting, where the operator and the creator
// are different people and the creator must not be able to lift their own
// egress cap.
package config

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var setupCodePattern = regexp.MustCompile(`^[A-Z0-9]{8,64}$`)

// DefaultSourceURL is where the footer's "Freestage" link points when
// FREESTAGE_SOURCE_URL is unset: the source code this binary was built from.
// Release builds set it with -ldflags "-X freestage/internal/config.DefaultSourceURL=...";
// a plain source build leaves it empty and the footer shows no link.
var DefaultSourceURL = ""

type Config struct {
	// Addr is the HTTP listen address. Ignored when ACMEDomain is set, in which
	// case the server listens on :80 and :443.
	Addr string
	// PublicURL is the address viewers use. Links in emails, Stripe redirects
	// and ingest instructions are built from it.
	PublicURL *url.URL
	DataDir   string
	// RecordingsDir is the folder MediaMTX records into, read by this process
	// to measure it for the recording storage limit. Empty turns that off.
	RecordingsDir string
	// Secret signs sessions-adjacent tokens (playback, setup). Generated and
	// persisted to DataDir on first run when not supplied.
	Secret []byte
	// InternalURL is how MediaMTX reaches this process, for its auth hook.
	InternalURL string
	// Dev turns on debug logging and relaxes cookie security.
	Dev bool
	// TrustProxy lists the reverse proxies whose X-Forwarded-For is believed;
	// see ParseTrustProxy. Empty means the connection's address is the client.
	TrustProxy []netip.Prefix

	ACMEDomain string
	ACMEEmail  string

	// MetricsToken guards /metrics. Empty means loopback-only.
	MetricsToken string

	// SourceURL is the footer's link to the source code the site runs: the
	// AGPL-3.0 source offer, which an operator running a modified copy points
	// at their fork. Empty renders the footer without the link.
	SourceURL string
	// SetupCode, when an operator sets it, is the first-run code instead of a
	// random one printed in the log, so it can go in a claim link. Upper case.
	SetupCode string

	MediaMTX MediaMTX
	Ingest   Ingest
	Stripe   Stripe
	SMTP     SMTP
	Limits   Limits
}

// MediaMTX holds the *internal* addresses of the media server. None of these
// are exposed to viewers: playback goes through this process, which is where
// access control and metering happen.
type MediaMTX struct {
	APIURL      string
	HLSURL      string
	WebRTCURL   string
	PlaybackURL string
	// Secret is the credential this process uses towards MediaMTX, and the one
	// MediaMTX uses when it calls back into the auth hook. It doubles as
	// MediaMTX's hlsCDNSecret so proxied HLS requests share one muxer session.
	Secret string
}

// Ingest describes the public addresses broadcasters push to.
type Ingest struct {
	Host     string
	RTMPPort int
	SRTPort  int
}

type Stripe struct {
	SecretKey string
	// WebhookSecret is only needed for an endpoint added by hand; otherwise
	// freestage registers its own endpoint with the secret key.
	WebhookSecret string
}

func (s Stripe) Enabled() bool { return s.SecretKey != "" }

type SMTP struct {
	// URL is smtp://user:pass@host:587 (STARTTLS, required unless the relay is
	// on this machine), smtps://...:465 (implicit TLS), or smtp+insecure://
	// for a relay without TLS on a network the operator trusts.
	URL  string
	From string
}

func (s SMTP) Enabled() bool { return s.URL != "" }

type Limits struct {
	// EgressBudgetGB is the monthly delivery budget in GiB. Zero disables it.
	EgressBudgetGB float64
	// EgressHardCap stops serving media once the budget is spent. Without it
	// the budget only raises alerts.
	EgressHardCap bool
	// MaxChannels caps how many channels can exist. Zero is unlimited.
	MaxChannels int
	// RecordingRetentionDays is how long MediaMTX keeps recordings. Zero keeps
	// them forever.
	RecordingRetentionDays int
	// RecordingMaxGB caps the recordings folder, in GiB; the oldest
	// recordings go first. RecordingMinFreeGB keeps that much free on its
	// disk. Zero disables either.
	RecordingMaxGB     int
	RecordingMinFreeGB int
	// MaxConnections caps the long-lived connections (chat sockets and
	// live-status streams) the server holds in total, bounding their memory
	// at roughly 50 kB each. Zero is unlimited.
	MaxConnections int
}

func (l Limits) EgressBudgetBytes() int64 {
	return int64(l.EgressBudgetGB * (1 << 30))
}

func (l Limits) RecordingMaxBytes() int64     { return int64(l.RecordingMaxGB) << 30 }
func (l Limits) RecordingMinFreeBytes() int64 { return int64(l.RecordingMinFreeGB) << 30 }

// Load reads configuration from the environment.
func Load() (*Config, error) {
	c := &Config{
		Addr:          env("FREESTAGE_ADDR", ":8080"),
		DataDir:       env("FREESTAGE_DATA_DIR", "./data"),
		RecordingsDir: strings.TrimSpace(os.Getenv("FREESTAGE_RECORDINGS_DIR")),
		Dev:           envBool("FREESTAGE_DEV"),
		ACMEDomain:    os.Getenv("FREESTAGE_ACME_DOMAIN"),
		ACMEEmail:     os.Getenv("FREESTAGE_ACME_EMAIL"),
		MetricsToken:  os.Getenv("FREESTAGE_METRICS_TOKEN"),
		SourceURL:     env("FREESTAGE_SOURCE_URL", DefaultSourceURL),
		SetupCode:     strings.ToUpper(strings.TrimSpace(os.Getenv("FREESTAGE_SETUP_CODE"))),
		MediaMTX: MediaMTX{
			APIURL:      env("MEDIAMTX_API_URL", "http://127.0.0.1:9997"),
			HLSURL:      env("MEDIAMTX_HLS_URL", "http://127.0.0.1:8888"),
			WebRTCURL:   env("MEDIAMTX_WEBRTC_URL", "http://127.0.0.1:8889"),
			PlaybackURL: env("MEDIAMTX_PLAYBACK_URL", "http://127.0.0.1:9996"),
			Secret:      os.Getenv("MEDIAMTX_SECRET"),
		},
		Stripe: Stripe{
			SecretKey:     os.Getenv("STRIPE_SECRET_KEY"),
			WebhookSecret: os.Getenv("STRIPE_WEBHOOK_SECRET"),
		},
		SMTP: SMTP{
			URL:  os.Getenv("SMTP_URL"),
			From: os.Getenv("MAIL_FROM"),
		},
	}

	var err error
	if c.TrustProxy, err = ParseTrustProxy(os.Getenv("FREESTAGE_TRUST_PROXY")); err != nil {
		return nil, err
	}
	if c.SetupCode != "" && !setupCodePattern.MatchString(c.SetupCode) {
		return nil, errors.New("FREESTAGE_SETUP_CODE must be 8 to 64 letters and digits")
	}
	if c.SourceURL != "" && !webAddress(c.SourceURL) {
		return nil, errors.New("FREESTAGE_SOURCE_URL must be an http(s) address")
	}
	if c.MetricsToken != "" && len(c.MetricsToken) < 16 {
		return nil, errors.New("FREESTAGE_METRICS_TOKEN must be at least 16 characters (try: openssl rand -hex 16)")
	}
	_, port, err := net.SplitHostPort(c.Addr)
	if err != nil || port == "" {
		port = "8080"
	}
	public := env("FREESTAGE_PUBLIC_URL", "")
	if public == "" {
		if c.ACMEDomain != "" {
			public = "https://" + c.ACMEDomain
		} else {
			public = "http://localhost:" + port
		}
	}
	u, err := url.Parse(strings.TrimRight(public, "/"))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("FREESTAGE_PUBLIC_URL %q is not an absolute URL", public)
	}
	c.PublicURL = u

	c.InternalURL = strings.TrimRight(env("FREESTAGE_INTERNAL_URL", "http://127.0.0.1:"+port), "/")

	ingestHost := env("INGEST_HOST", u.Hostname())
	c.Ingest = Ingest{
		Host:     ingestHost,
		RTMPPort: envInt("INGEST_RTMP_PORT", 1935),
		SRTPort:  envInt("INGEST_SRT_PORT", 8890),
	}

	c.Limits = Limits{
		EgressBudgetGB:         envFloat("FREESTAGE_EGRESS_BUDGET_GB", 0),
		EgressHardCap:          envBool("FREESTAGE_EGRESS_HARD_CAP"),
		MaxChannels:            envInt("FREESTAGE_MAX_CHANNELS", 0),
		MaxConnections:         envInt("FREESTAGE_MAX_CONNECTIONS", 5000),
		RecordingRetentionDays: envInt("FREESTAGE_RECORDING_RETENTION_DAYS", 30),
		RecordingMaxGB:         envInt("FREESTAGE_RECORDING_MAX_GB", 0),
		RecordingMinFreeGB:     envInt("FREESTAGE_RECORDING_MIN_FREE_GB", 0),
	}
	if c.Limits.RecordingMaxGB < 0 || c.Limits.RecordingMinFreeGB < 0 {
		return nil, errors.New("FREESTAGE_RECORDING_MAX_GB and FREESTAGE_RECORDING_MIN_FREE_GB can't be negative")
	}
	if (c.Limits.RecordingMaxGB > 0 || c.Limits.RecordingMinFreeGB > 0) && c.RecordingsDir == "" {
		return nil, errors.New("the recording storage limit needs FREESTAGE_RECORDINGS_DIR, the folder MediaMTX records into")
	}

	if c.MediaMTX.Secret != "" && len(c.MediaMTX.Secret) < 24 {
		return nil, errors.New("MEDIAMTX_SECRET must be at least 24 characters")
	}
	if c.MediaMTX.Secret != "" && !isURLSafe(c.MediaMTX.Secret) {
		// It is embedded in RTSP URLs for the audio rendition command.
		return nil, errors.New("MEDIAMTX_SECRET may only contain letters, digits, '-' and '_'")
	}
	if c.SMTP.Enabled() && c.SMTP.From == "" {
		return nil, errors.New("MAIL_FROM is required when SMTP_URL is set")
	}
	return c, nil
}

// LoadSecrets resolves secrets that may be generated on first run. It is
// separate from Load so commands that only print configuration can call it
// without needing a writable data directory up front.
func (c *Config) LoadSecrets() error {
	if s := os.Getenv("FREESTAGE_SECRET"); s != "" {
		if len(s) < 32 {
			return errors.New("FREESTAGE_SECRET must be at least 32 characters")
		}
		c.Secret = []byte(s)
	} else {
		if err := os.MkdirAll(c.DataDir, 0o750); err != nil {
			return err
		}
		path := filepath.Join(c.DataDir, "secret.key")
		b, err := os.ReadFile(path)
		switch {
		case err == nil:
			// An empty or truncated file (say, a disk that filled up during
			// the first write) would make every signature guessable.
			s := strings.TrimSpace(string(b))
			if len(s) < 32 {
				return fmt.Errorf("%s holds %d characters, fewer than the 32 a secret needs; "+
					"delete it to have a new one generated", path, len(s))
			}
			c.Secret = []byte(s)
		case errors.Is(err, os.ErrNotExist):
			raw := make([]byte, 32)
			if _, err := rand.Read(raw); err != nil {
				return err
			}
			s := hex.EncodeToString(raw)
			if err := os.WriteFile(path, []byte(s+"\n"), 0o600); err != nil {
				return fmt.Errorf("persist secret: %w", err)
			}
			c.Secret = []byte(s)
		default:
			return err
		}
	}
	if c.MediaMTX.Secret == "" {
		// Derived rather than random so `freestage mediamtx-config` prints the
		// same value the server will use, with no extra state to keep in sync.
		m := hmac.New(sha256.New, c.Secret)
		m.Write([]byte("mediamtx"))
		c.MediaMTX.Secret = hex.EncodeToString(m.Sum(nil))[:40]
	}
	return nil
}

// privateNets are where a reverse proxy normally sits: on this host, on a
// container network, or on a private LAN.
var privateNets = []string{"127.0.0.0/8", "::1/128", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7"}

// ParseTrustProxy reads FREESTAGE_TRUST_PROXY: "true" trusts proxies on this
// host or a private network; otherwise a comma-separated list of addresses
// and CIDR ranges (a CDN's, say). Unset or "false" trusts none.
func ParseTrustProxy(v string) ([]netip.Prefix, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	if b, err := strconv.ParseBool(v); err == nil {
		if !b {
			return nil, nil
		}
		v = strings.Join(privateNets, ",")
	}
	var out []netip.Prefix
	for _, s := range strings.Split(v, ",") {
		s = strings.TrimSpace(s)
		p, err := netip.ParsePrefix(s)
		if err != nil {
			a, aerr := netip.ParseAddr(s)
			if aerr != nil {
				return nil, fmt.Errorf("FREESTAGE_TRUST_PROXY: %q is not an address or CIDR range", s)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// Trusted reports whether addr is one of the trusted proxies.
func (c *Config) Trusted(addr string) bool {
	a, err := netip.ParseAddr(addr)
	if err != nil {
		return false
	}
	a = a.Unmap()
	for _, p := range c.TrustProxy {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// Secure reports whether cookies should carry the Secure flag.
func (c *Config) Secure() bool { return c.PublicURL.Scheme == "https" && !c.Dev }

// URL builds an absolute public URL for path.
func (c *Config) URL(path string) string {
	return c.PublicURL.String() + path
}

// RTMPURL is the "Server" field broadcasters paste into their encoder.
func (c *Config) RTMPURL() string {
	return "rtmp://" + hostPort(c.Ingest.Host, c.Ingest.RTMPPort, 1935) + "/live"
}

// SRTURL is the full SRT publish URL for a channel.
func (c *Config) SRTURL(slug, key string) string {
	return "srt://" + hostPort(c.Ingest.Host, c.Ingest.SRTPort, -1) +
		"?streamid=publish:live/" + slug + ":publisher:" + key
}

func hostPort(host string, port, omit int) string {
	if port == omit {
		return host
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func isURLSafe(s string) bool {
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// webAddress reports whether s is an absolute http or https URL with a host.
func webAddress(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envBool(key string) bool {
	v, _ := strconv.ParseBool(os.Getenv(key))
	return v
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

func envFloat(key string, def float64) float64 {
	if v, err := strconv.ParseFloat(os.Getenv(key), 64); err == nil {
		return v
	}
	return def
}
