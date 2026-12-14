// Package views holds the HTML: templ components for every page, plus the
// view models handlers fill in. Templates are compiled Go, so a misspelt field
// or a wrong argument is a build error rather than a page that fails to render.
//
// Run `go tool templ generate` (or `make generate`) after editing a .templ file.
package views

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"freestage/internal/billing"
	"freestage/internal/live"
	"freestage/internal/store"
)

// Site is the creator-editable identity of the deployment.
type Site struct {
	Name         string
	Tagline      string
	About        string
	Accent       string
	Currency     string
	SupportEmail string
	// Terms and Privacy are the site's policies, written in the studio; each
	// has a page only once written.
	Terms    string
	Privacy  string
	Payments bool
}

// Flash is a one-time message carried across a redirect.
type Flash struct {
	Kind string `json:"k"` // "ok" or "error"
	Msg  string `json:"m"`
}

// Page is what every layout receives.
type Page struct {
	Title       string
	Description string
	Site        Site
	User        *store.User
	Flash       *Flash
	Path        string
	Section     string // studio nav highlight
	// SourceURL is where the footer's "Freestage" link points; empty means no link.
	SourceURL string
	Unread    int
	// Static returns the cache-busted URL of an embedded static file.
	Static func(name string) string
	// Scripts are extra deferred scripts for this page.
	Scripts []string
}

// With returns a copy of p that also loads the given scripts.
func (p Page) With(scripts ...string) Page {
	p.Scripts = append(append([]string(nil), p.Scripts...), scripts...)
	return p
}

func (p Page) title() string {
	if p.Title != "" {
		return p.Title + " · " + p.Site.Name
	}
	return p.Site.Name
}

func (p Page) ogTitle() string {
	if p.Title != "" {
		return p.Title
	}
	return p.Site.Name
}

func (p Page) description() string {
	if p.Description != "" {
		return p.Description
	}
	return p.Site.Tagline
}

func (p Page) isAdmin() bool { return p.User.IsAdmin() }

// htmxConfig keeps htmx inside the site's CSP: no injected <style>, no eval
// (hx-on, js: values and trigger filters stay off), and no history snapshots
// of studio pages in localStorage.
const htmxConfig = `{"includeIndicatorStyles":false,"allowEval":false,"allowScriptTags":false,` +
	`"historyCacheSize":0,"refreshOnHistoryMiss":true}`

// --- Formatting ----------------------------------------------------------------

var currencySymbols = map[string]string{"usd": "$", "eur": "€", "gbp": "£", "brl": "R$", "cad": "CA$", "aud": "A$", "jpy": "¥"}

// Money formats an amount in minor units, e.g. 500 usd → "$5".
func Money(cents int64, currency string) string {
	currency = strings.ToLower(currency)
	amount := float64(cents) / 100
	prec := 2
	if billing.ZeroDecimal(currency) {
		amount, prec = float64(cents), 0
	} else if cents%100 == 0 {
		prec = 0
	}
	n := strconv.FormatFloat(amount, 'f', prec, 64)
	if sym, ok := currencySymbols[currency]; ok {
		return sym + n
	}
	return n + " " + strings.ToUpper(currency)
}

// Bytes formats a byte count with a binary unit, e.g. "3.0 GB".
func Bytes(n int64) string {
	f := float64(n)
	for _, unit := range []string{"B", "KB", "MB", "GB", "TB"} {
		if math.Abs(f) < 1024 || unit == "TB" {
			if unit == "B" {
				return strconv.FormatInt(n, 10) + " B"
			}
			return strconv.FormatFloat(f, 'f', 1, 64) + " " + unit
		}
		f /= 1024
	}
	return ""
}

// Duration formats a length like "1h 5m".
func Duration(d time.Duration) string {
	d = d.Round(time.Minute)
	h, m := int(d.Hours()), int(d.Minutes())%60
	switch {
	case h > 0 && m > 0:
		return fmt.Sprintf("%dh %dm", h, m)
	case h > 0:
		return fmt.Sprintf("%dh", h)
	case m > 0:
		return fmt.Sprintf("%dm", m)
	}
	return "<1m"
}

// timecode is a length as HH:MM:SS, truncated to the second.
func timecode(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	s := int(d / time.Second)
	return fmt.Sprintf("%02d:%02d:%02d", s/3600, s/60%60, s%60)
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%d d ago", int(d.Hours()/24))
	}
	return t.Format("Jan 2, 2006")
}

func hours(sec int64) string { return strconv.FormatFloat(float64(sec)/3600, 'f', 1, 64) }

func date(t time.Time) string { return t.Format("Jan 2, 2006") }

func datetime(t time.Time) string { return t.Format("Jan 2, 2006 15:04 MST") }

func iso(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func cents(c int64) string { return strconv.FormatFloat(float64(c)/100, 'f', 2, 64) }

func itoa[T ~int | ~int64](n T) string { return strconv.FormatInt(int64(n), 10) }

// seconds joins durations for a data attribute: "97.121,24.99".
func seconds(ds []float64) string {
	s := make([]string, len(ds))
	for i, d := range ds {
		s[i] = strconv.FormatFloat(d, 'f', -1, 64)
	}
	return strings.Join(s, ",")
}

func ftoa(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// paragraphs splits text on blank lines.
func paragraphs(s string) []string {
	var out []string
	for _, p := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n\n") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func pct(a, b int64) int64 {
	if b <= 0 {
		return 0
	}
	return min(100, a*100/b)
}

func jsonAttr(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// --- Shared view models --------------------------------------------------------

// ChannelCard pairs a channel with its live status for listings.
type ChannelCard struct {
	Channel store.Channel
	Status  live.Status
}

func liveCount(cards []ChannelCard) int {
	n := 0
	for _, c := range cards {
		if c.Status.Live {
			n++
		}
	}
	return n
}

func replayTitle(b store.Broadcast) string {
	if b.Title != "" {
		return b.Title
	}
	return b.ChannelTitle
}

// Form echoes submitted values back after a validation error.
type Form struct {
	Values map[string]string
	Error  string
	Next   string
}

func (f Form) Value(key string) string { return f.Values[key] }

func withNext(path, next string) string {
	if next == "" {
		return path
	}
	return path + "?next=" + url.QueryEscape(next)
}

func upper(s string) string { return strings.ToUpper(s) }

// priceValue shows a price in minor units for editing, or nothing when unset.
func priceValue(c int64, currency string) string {
	switch {
	case c == 0:
		return ""
	case billing.ZeroDecimal(currency):
		return itoa(c)
	}
	return cents(c)
}

func bitrateHint(kbps int) string {
	switch kbps {
	case 64:
		return " — speech"
	case 128:
		return " — music"
	case 256:
		return " — high fidelity"
	}
	return ""
}

const deleteReplayConfirm = "Delete this recording permanently? This cannot be undone."

// State is what the studio's status panel shows: "live", "blocked" (publishing
// paused after an ended broadcast) or "idle".
func (c ChannelStatus) State() string {
	switch {
	case c.Status.Live:
		return "live"
	case c.Blocked:
		return "blocked"
	}
	return "idle"
}

func (m MemberResults) pageURL(page int) string {
	v := url.Values{"page": {itoa(page)}}
	if m.Q != "" {
		v.Set("q", m.Q)
	}
	if m.Staff {
		v.Set("staff", "1")
	}
	return "/studio/members?" + v.Encode()
}

// stripeStatus is the Payments panel's status line, followed by the
// account id when known.
func stripeStatus(live bool, account string) string {
	mode := "test mode"
	if live {
		mode = "live mode"
	}
	if account == "" {
		return "Connected to Stripe, " + mode + "."
	}
	return "Connected to Stripe, " + mode + ", account"
}

func resyncSummary(r billing.ResyncResult) string {
	switch {
	case r.Err != "":
		return "stopped: " + r.Err
	case r.Held > 0:
		return fmt.Sprintf("%d synced; %d memberships Stripe no longer has were kept, in case the key is for the wrong account.", r.Synced, r.Held)
	}
	return fmt.Sprintf("%d synced, %d ended.", r.Synced, r.Ended)
}

// storageLine reads "Recordings: 12.3 GB of 50 GB · 41.0 GB free on disk".
func storageLine(s Storage) string {
	line := "Recordings: " + Bytes(s.Used)
	if s.Max > 0 {
		line += " of " + strconv.FormatInt(s.Max>>30, 10) + " GB"
	}
	return line + " · " + Bytes(s.Free) + " free on disk"
}
