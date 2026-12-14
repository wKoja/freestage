package web

import (
	"net/http"
	"net/url"

	"freestage/internal/web/views"
)

func (s *Server) routes(mux *http.ServeMux) {
	// Viewer pages
	mux.HandleFunc("GET /{$}", s.home)
	mux.HandleFunc("GET /c/{slug}", s.channelPage)
	mux.HandleFunc("GET /c/{slug}/replay/{id}", s.replayPage)
	mux.HandleFunc("GET /embed/{slug}", s.embedPage)
	mux.HandleFunc("GET /membership", s.membershipPage)
	mux.HandleFunc("POST /membership/join", s.join)
	mux.HandleFunc("GET /theme.css", s.themeCSS)
	mux.HandleFunc("GET /robots.txt", s.robots)
	mux.HandleFunc("GET /terms", s.policy("Terms", func(site views.Site) string { return site.Terms }))
	mux.HandleFunc("GET /privacy", s.policy("Privacy policy", func(site views.Site) string { return site.Privacy }))
	mux.Handle("GET /static/", s.static)

	// Player, live status, chat
	mux.HandleFunc("POST /api/channels/{slug}/play", s.playToken)
	mux.HandleFunc("GET /api/channels/{slug}/status", s.channelStatus)
	mux.HandleFunc("GET /api/channels/{slug}/events", s.channelEvents)
	mux.HandleFunc("GET /ws/chat/{slug}", s.chatSocket)

	// Media, behind access checks and metering (internal/playback)
	mux.HandleFunc("GET /media/{token}/hls/{variant}/{file}", s.Proxy.HLS)
	mux.HandleFunc("/media/{token}/rtc/{variant}/{rest...}", s.Proxy.WHEP)
	mux.HandleFunc("GET /media/{token}/replay/{broadcast}", s.Proxy.Replay)
	mux.HandleFunc("/ingest/whip/{slug}", s.Proxy.WHIP)
	mux.HandleFunc("/ingest/whip/{slug}/{rest...}", s.Proxy.WHIP)
	mux.HandleFunc("POST /internal/mediamtx/auth", s.Proxy.AuthHook)

	// Accounts
	mux.HandleFunc("GET /signup", s.signupForm)
	mux.HandleFunc("POST /signup", s.signup)
	mux.HandleFunc("GET /login", s.loginForm)
	mux.HandleFunc("POST /login", s.login)
	mux.HandleFunc("POST /logout", s.logout)
	mux.HandleFunc("GET /forgot", s.forgotForm)
	mux.HandleFunc("POST /forgot", s.forgot)
	mux.HandleFunc("GET /reset/{token}", s.resetForm)
	mux.HandleFunc("POST /reset/{token}", s.reset)
	mux.HandleFunc("GET /verify/{token}", s.verify)
	mux.HandleFunc("GET /unsubscribe/{uid}/{mac}", s.unsubscribe)
	mux.HandleFunc("POST /unsubscribe/{uid}/{mac}", s.unsubscribe)
	mux.HandleFunc("GET /setup", s.setupForm)
	mux.HandleFunc("POST /setup", s.setup)

	mux.HandleFunc("GET /account", s.signedIn(s.accountPage))
	mux.HandleFunc("GET /account/welcome", s.signedIn(s.welcome))
	mux.HandleFunc("POST /account/profile", s.signedIn(s.updateProfile))
	mux.HandleFunc("POST /account/email", s.signedIn(s.updateEmail))
	mux.HandleFunc("POST /account/password", s.signedIn(s.updatePassword))
	mux.HandleFunc("POST /account/verify", s.signedIn(s.resendVerification))
	mux.HandleFunc("POST /account/billing", s.signedIn(s.billingPortal))

	// Studio
	mux.HandleFunc("GET /studio", s.staff(s.dashboard))
	mux.HandleFunc("GET /studio/live", s.staff(s.dashboardLive))
	mux.HandleFunc("GET /studio/channels", s.admin(s.channelsList))
	mux.HandleFunc("GET /studio/channels/new", s.admin(s.channelNew))
	mux.HandleFunc("POST /studio/channels", s.admin(s.channelCreate))
	mux.HandleFunc("GET /studio/channels/{id}", s.admin(s.channelEdit))
	mux.HandleFunc("POST /studio/channels/{id}", s.admin(s.channelUpdate))
	mux.HandleFunc("POST /studio/channels/{id}/rotate-key", s.admin(s.channelRotateKey))
	mux.HandleFunc("POST /studio/channels/{id}/end", s.admin(s.channelEnd))
	mux.HandleFunc("POST /studio/channels/{id}/allow", s.admin(s.channelAllow))
	mux.HandleFunc("POST /studio/channels/{id}/delete", s.admin(s.channelDelete))
	mux.HandleFunc("GET /studio/channels/{id}/status", s.admin(s.channelStatusPanel))
	mux.HandleFunc("GET /studio/channels/{id}/go-live", s.admin(s.goLive))
	mux.HandleFunc("GET /studio/broadcasts", s.admin(s.broadcastsList))
	mux.HandleFunc("POST /studio/broadcasts/{id}", s.admin(s.broadcastUpdate))
	mux.HandleFunc("GET /studio/broadcasts/{id}/download", s.admin(s.broadcastDownload))
	mux.HandleFunc("GET /studio/tiers", s.admin(s.tiersList))
	mux.HandleFunc("GET /studio/tiers/new", s.admin(s.tierNew))
	mux.HandleFunc("POST /studio/tiers", s.admin(s.tierCreate))
	mux.HandleFunc("GET /studio/tiers/{id}", s.admin(s.tierEdit))
	mux.HandleFunc("POST /studio/tiers/{id}", s.admin(s.tierUpdate))
	mux.HandleFunc("POST /studio/tiers/{id}/archive", s.admin(s.tierArchive))
	mux.HandleFunc("GET /studio/members", s.staff(s.membersList))
	mux.HandleFunc("GET /studio/members/{id}", s.staff(s.memberDetail))
	mux.HandleFunc("POST /studio/members/{id}/comp", s.admin(s.memberComp))
	mux.HandleFunc("POST /studio/members/{id}/revoke/{mid}", s.admin(s.memberRevoke))
	mux.HandleFunc("POST /studio/members/{id}/role", s.owner(s.memberRole))
	mux.HandleFunc("POST /studio/members/{id}/disable", s.admin(s.memberDisable))
	mux.HandleFunc("POST /studio/members/{id}/enable", s.admin(s.memberEnable))
	mux.HandleFunc("POST /studio/members/{id}/chat-ban", s.staff(s.memberChatBan))
	mux.HandleFunc("GET /studio/settings", s.admin(s.settingsPage))
	mux.HandleFunc("POST /studio/settings", s.admin(s.settingsSave))
	mux.HandleFunc("POST /studio/settings/stripe", s.studioKey(s.stripeKeySave))
	mux.HandleFunc("POST /studio/settings/stripe/remove", s.studioKey(s.stripeKeyRemove))
	mux.HandleFunc("POST /studio/settings/stripe/switch", s.owner(s.stripeSwitch))
	mux.HandleFunc("POST /studio/settings/stripe/resync", s.admin(s.stripeResync))
	mux.HandleFunc("POST /studio/settings/stripe/resync-force", s.owner(s.stripeResyncForce))
	mux.HandleFunc("GET /studio/activity", s.admin(s.activity))
	mux.HandleFunc("POST /studio/activity/read", s.admin(s.markRead))

	// Integrations & operations
	mux.HandleFunc("POST /webhooks/stripe", s.stripeWebhook)
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /metrics", s.metrics)

	mux.HandleFunc("/", s.notFound)
}

// signedIn requires an account, sending visitors to log in first.
func (s *Server) signedIn(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if currentUser(r) == nil {
			if htmx(r) {
				// A poll or in-place action from a page whose session ended:
				// send the whole page to the login form, and back to it after.
				next := "/studio"
				if u, err := url.Parse(r.Header.Get("HX-Current-URL")); err == nil && u.Path != "" {
					next = u.RequestURI()
				}
				w.Header().Set("HX-Redirect", "/login?next="+url.QueryEscape(next))
				w.WriteHeader(http.StatusNoContent)
				return
			}
			http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
			return
		}
		h(w, r)
	}
}

func (s *Server) requireRole(ok func(*Server, *http.Request) bool, h http.HandlerFunc) http.HandlerFunc {
	return s.signedIn(func(w http.ResponseWriter, r *http.Request) {
		if !ok(s, r) {
			s.notFound(w, r) // don't advertise that the studio exists
			return
		}
		h(w, r)
	})
}

func (s *Server) staff(h http.HandlerFunc) http.HandlerFunc {
	return s.requireRole(func(_ *Server, r *http.Request) bool { return currentUser(r).IsStaff() }, h)
}

func (s *Server) admin(h http.HandlerFunc) http.HandlerFunc {
	return s.requireRole(func(_ *Server, r *http.Request) bool { return currentUser(r).IsAdmin() }, h)
}

func (s *Server) owner(h http.HandlerFunc) http.HandlerFunc {
	return s.requireRole(func(_ *Server, r *http.Request) bool { return currentUser(r).IsOwner() }, h)
}
