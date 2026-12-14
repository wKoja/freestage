package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/a-h/templ"

	"freestage/internal/web/views"
)

//go:embed static
var embedded embed.FS

// --- Site settings ------------------------------------------------------------

var defaultSite = views.Site{
	Name:     "My Channel",
	Tagline:  "Live shows, replays and a members' community.",
	Accent:   "#2346ff",
	Currency: "usd",
}

var hexColor = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

func (s *Server) siteSettings(ctx context.Context) views.Site {
	s.smu.Lock()
	defer s.smu.Unlock()
	if s.site != nil && time.Since(s.siteTime) < time.Minute {
		site := *s.site
		site.Payments = s.Billing.Enabled() // the studio can turn payments on or off at any time
		return site
	}
	site := defaultSite
	if kv, err := s.Store.Settings(ctx); err == nil {
		set := func(dst *string, key string) {
			if v := kv[key]; v != "" {
				*dst = v
			}
		}
		set(&site.Name, "site.name")
		set(&site.Tagline, "site.tagline")
		set(&site.About, "site.about")
		set(&site.Accent, "site.accent")
		set(&site.Currency, "site.currency")
		set(&site.SupportEmail, "site.support_email")
		set(&site.Terms, "site.terms")
		set(&site.Privacy, "site.privacy")
	} else {
		s.Log.Error("load settings", "err", err)
	}
	if !hexColor.MatchString(site.Accent) {
		site.Accent = defaultSite.Accent
	}
	site.Payments = s.Billing.Enabled()
	s.site, s.siteTime = &site, time.Now()
	return site
}

// SiteName is the creator's site name, for emails sent outside a request.
func (s *Server) SiteName(ctx context.Context) string { return s.siteSettings(ctx).Name }

func (s *Server) invalidateSite() {
	s.smu.Lock()
	s.site = nil
	s.smu.Unlock()
}

// --- Rendering -------------------------------------------------------------

// page builds what every layout needs.
func (s *Server) page(w http.ResponseWriter, r *http.Request, title string) views.Page {
	p := views.Page{
		Title:     title,
		Site:      s.siteSettings(r.Context()),
		User:      currentUser(r),
		Flash:     s.takeFlash(w, r),
		Path:      r.URL.Path,
		Static:    s.static.url,
		SourceURL: s.Cfg.SourceURL,
	}
	if p.User.IsStaff() && strings.HasPrefix(r.URL.Path, "/studio") {
		// The activity feed names members and payments: admins only.
		if p.User.IsAdmin() {
			p.Unread, _ = s.Store.UnreadNotifications(r.Context())
		}
		p.Section = strings.SplitN(strings.TrimPrefix(r.URL.Path, "/studio/"), "/", 2)[0]
		if r.URL.Path == "/studio" {
			p.Section = "dashboard"
		}
	}
	return p
}

// fragmentPage is page for htmx fragments: no flash, which belongs to the
// next full page the visitor loads (perhaps in another tab).
func (s *Server) fragmentPage(r *http.Request) views.Page {
	return views.Page{Site: s.siteSettings(r.Context()), User: currentUser(r), Path: r.URL.Path, Static: s.static.url}
}

// render writes a page or fragment. It renders into a buffer first so a
// failure halfway through becomes a clean 500 rather than half a page.
func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, c templ.Component) {
	var buf bytes.Buffer
	if err := c.Render(r.Context(), &buf); err != nil {
		s.Log.Error("render", "path", logPath(r.URL.Path), "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Vary", "HX-Request")
	w.WriteHeader(status)
	w.Write(buf.Bytes())
}

// ok renders with status 200.
func (s *Server) ok(w http.ResponseWriter, r *http.Request, c templ.Component) {
	s.render(w, r, http.StatusOK, c)
}

// htmx reports whether r came from htmx and wants a fragment. A history
// restore (the back button after an htmx navigation) needs the whole page.
func htmx(r *http.Request) bool {
	return r.Header.Get("HX-Request") == "true" && r.Header.Get("HX-History-Restore-Request") != "true"
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusNotFound, views.ErrorPage(s.page(w, r, "Not found"),
		"Nothing here", "That page doesn't exist, or it isn't public."))
}

func (s *Server) serverError(w http.ResponseWriter, r *http.Request, err error) {
	s.Log.Error("handler error", "path", logPath(r.URL.Path), "err", err)
	s.render(w, r, http.StatusInternalServerError, views.ErrorPage(s.page(w, r, "Error"),
		"Something went wrong", "The error has been logged. Try again in a moment."))
}

// --- Static files ----------------------------------------------------------

type staticFiles struct {
	fsys   fs.FS
	hashes map[string]string
}

func loadStatic() (*staticFiles, error) {
	sub, err := fs.Sub(embedded, "static")
	if err != nil {
		return nil, err
	}
	sf := &staticFiles{fsys: sub, hashes: map[string]string{}}
	err = fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(sub, p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		sf.hashes[p] = hex.EncodeToString(sum[:])[:10]
		return nil
	})
	return sf, err
}

// url returns a cache-busted URL; the file can then be cached forever.
func (sf *staticFiles) url(name string) string {
	return "/static/" + name + "?v=" + sf.hashes[name]
}

func (sf *staticFiles) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/static/")
	if _, ok := sf.hashes[name]; !ok {
		http.NotFound(w, r)
		return
	}
	b, err := fs.ReadFile(sf.fsys, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if ct := mime.TypeByExtension(filepath.Ext(name)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if r.URL.Query().Get("v") != "" {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=300")
	}
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(b))
}
