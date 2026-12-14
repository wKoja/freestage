// Command freestage runs a creator's live media platform: channel pages, live
// and replay playback, chat, and paid memberships, in front of a MediaMTX
// media server.
//
//	freestage                      serve (the default)
//	freestage user create          create an account, e.g. a first owner
//	freestage user password        set a password
//	freestage mediamtx-config      print a mediamtx.yml that matches this server
//	freestage version
package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/acme/autocert"
	"golang.org/x/term"

	"freestage/internal/access"
	"freestage/internal/auth"
	"freestage/internal/billing"
	"freestage/internal/chat"
	"freestage/internal/config"
	"freestage/internal/live"
	"freestage/internal/mail"
	"freestage/internal/mtx"
	"freestage/internal/playback"
	"freestage/internal/recordings"
	"freestage/internal/sealed"
	"freestage/internal/store"
	"freestage/internal/web"
)

var version = "dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "freestage:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "serve":
		return serve()
	case "user":
		return userCmd(args)
	case "mediamtx-config":
		return mtxConfigCmd()
	case "version":
		fmt.Println(version)
		return nil
	case "help", "-h", "--help":
		fmt.Println(`usage: freestage [serve | user create | user password | mediamtx-config | version]

Configuration is read from the environment; see .env.example.`)
		return nil
	}
	return fmt.Errorf("unknown command %q (try 'freestage help')", cmd)
}

func loadConfig() (*config.Config, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	if err := cfg.LoadSecrets(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func openStore(ctx context.Context, cfg *config.Config) (*store.Store, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return nil, err
	}
	return store.Open(ctx, filepath.Join(cfg.DataDir, "freestage.db"))
}

func serve() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	level := slog.LevelInfo
	if cfg.Dev {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := openStore(ctx, cfg)
	if err != nil {
		return err
	}
	defer st.Close()

	mc := mtx.New(cfg.MediaMTX.APIURL, cfg.MediaMTX.Secret)
	acc := access.NewService(st)

	var sender mail.Sender = mail.LogSender{Log: log}
	if cfg.SMTP.Enabled() {
		if sender, err = mail.NewSMTPSender(cfg.SMTP.URL, cfg.SMTP.From); err != nil {
			return err
		}
	}

	srv := &web.Server{Cfg: cfg, Store: st, Access: acc, MTX: mc, Log: log, Version: version}
	ev := &events{st: st, srv: srv, cfg: cfg, log: log}

	notify := func(ctx context.Context, kind, text, link string) {
		if err := st.AddNotification(ctx, kind, text, link); err != nil {
			log.Error("add notification", "err", err)
		}
	}
	bill := &billing.Service{
		Store: st, WebhookSecret: cfg.Stripe.WebhookSecret, Access: acc, Log: log,
		URL: cfg.URL, SiteName: ev.siteName, Notify: notify, SettingsKey: sealed.Key(cfg.Secret), Background: ctx,
	}
	if err := bill.MigrateSettings(ctx); err != nil {
		return err
	}
	// STRIPE_SECRET_KEY wins over a key saved in the studio.
	stripeKey := cfg.Stripe.SecretKey
	if stripeKey == "" {
		var readable bool
		if stripeKey, readable = bill.StoredKey(ctx); !readable {
			log.Warn("the Stripe key saved in the studio can't be read (the instance secret changed); payments are off until it is entered again")
		}
	}
	if stripeKey != "" {
		bill.SetClient(billing.NewStripeClient(stripeKey, "", log))
	}

	retention := "0s"
	if d := cfg.Limits.RecordingRetentionDays; d > 0 {
		retention = fmt.Sprintf("%dh", d*24)
	}
	tracker := live.New(st, mc, log, live.Hooks{
		Started:     ev.started,
		Ended:       ev.ended,
		BudgetAlert: ev.budgetAlert,
	}, live.Options{
		BudgetBytes:       cfg.Limits.EgressBudgetBytes(),
		HardCap:           cfg.Limits.EgressHardCap,
		MTXSecret:         cfg.MediaMTX.Secret,
		RecordDeleteAfter: retention,
	})

	proxy, err := playback.NewProxy(cfg.MediaMTX.Secret, cfg.MediaMTX.HLSURL, cfg.MediaMTX.WebRTCURL, cfg.MediaMTX.PlaybackURL)
	if err != nil {
		return err
	}
	proxy.Signer = playback.NewSigner(cfg.Secret, 12*time.Hour)
	proxy.Store, proxy.Access, proxy.Live, proxy.Log = st, acc, tracker, log
	proxy.ClientIP = srv.ClientIP

	hub := &chat.Hub{Store: st, Access: acc, Log: log, PublicHost: cfg.PublicURL.Host,
		Audit: func(ctx context.Context, actor int64, action, subject, detail string) {
			_ = st.Audit(ctx, actor, action, subject, detail, "")
		}}
	ev.chat = hub

	ev.prune = &recordings.Pruner{Dir: cfg.RecordingsDir, MaxBytes: cfg.Limits.RecordingMaxBytes(),
		MinFreeBytes: cfg.Limits.RecordingMinFreeBytes(), Store: st, MTX: mc, Notify: notify, Log: log}

	srv.Live, srv.Proxy, srv.Billing, srv.Chat = tracker, proxy, bill, hub
	if owner, err := st.HasOwner(ctx); err == nil && !owner {
		srv.SetupCode = openSetup(cfg, log)
	}
	if err := srv.Init(); err != nil {
		return err
	}

	go tracker.Run(ctx)
	go (&mail.Worker{Store: st, Sender: sender, Log: log}).Run(ctx)
	go housekeeping(ctx, st, bill, ev.prune, cfg.Limits.RecordingRetentionDays, log)
	if bill.Enabled() {
		go bill.KeepWebhookRegistered(ctx)
		go func() {
			if err := bill.NoteStartupKey(ctx, stripeKey); err != nil && ctx.Err() == nil {
				log.Error("check the stripe key's account", "err", err)
			}
		}()
	}

	return listen(ctx, cfg, srv.Handler(), srv.InternalHandler(), log)
}

// listen serves until ctx is cancelled, then drains in-flight requests.
// internal serves MediaMTX's auth hook and the healthcheck when the site
// itself is on built-in HTTPS.
func listen(ctx context.Context, cfg *config.Config, h, internal http.Handler, log *slog.Logger) error {
	servers := []*http.Server{}
	errc := make(chan error, 3)
	newServer := func(addr string, h http.Handler) *http.Server {
		return &http.Server{
			Addr:              addr,
			Handler:           h,
			ReadHeaderTimeout: 10 * time.Second,
			// No WriteTimeout: live media, server-sent events and chat are
			// long-lived responses by design.
			IdleTimeout: 120 * time.Second,
		}
	}
	if cfg.ACMEDomain != "" {
		m := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(cfg.ACMEDomain),
			Cache:      autocert.DirCache(filepath.Join(cfg.DataDir, "acme")),
			Email:      cfg.ACMEEmail,
		}
		https := newServer(":443", h)
		https.TLSConfig = &tls.Config{GetCertificate: m.GetCertificate, MinVersion: tls.VersionTLS12,
			NextProtos: []string{"h2", "http/1.1", "acme-tls/1"}}
		http80 := newServer(":80", m.HTTPHandler(nil))
		// MediaMTX's auth hook and the container healthcheck still call
		// FREESTAGE_INTERNAL_URL over plain HTTP, which points at this address.
		plain := newServer(cfg.Addr, internal)
		servers = append(servers, https, http80, plain)
		go func() { errc <- https.ListenAndServeTLS("", "") }()
		go func() { errc <- http80.ListenAndServe() }()
		go func() { errc <- plain.ListenAndServe() }()
		log.Info("serving with automatic HTTPS", "domain", cfg.ACMEDomain, "internal_addr", cfg.Addr)
	} else {
		s := newServer(cfg.Addr, h)
		servers = append(servers, s)
		go func() { errc <- s.ListenAndServe() }()
		log.Info("serving", "addr", cfg.Addr, "public_url", cfg.PublicURL.String())
	}

	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	log.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(sctx)
	}
	// Give the tracker a moment to flush its counters (it watches ctx too).
	time.Sleep(500 * time.Millisecond)
	return nil
}

func housekeeping(ctx context.Context, st *store.Store, bill *billing.Service, prune *recordings.Pruner, retentionDays int, log *slog.Logger) {
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		if err := st.PurgeExpired(ctx); err != nil && ctx.Err() == nil {
			log.Error("purge sessions", "err", err)
		}
		if retentionDays > 0 {
			cutoff := time.Now().AddDate(0, 0, -retentionDays)
			if err := st.ExpireRecordings(ctx, cutoff); err != nil && ctx.Err() == nil {
				log.Error("expire recordings", "err", err)
			}
		}
		_ = st.PurgeSentMail(ctx, 30*24*time.Hour)
		_ = st.PurgeChat(ctx, 180*24*time.Hour)
		if err := prune.Run(ctx); err != nil && ctx.Err() == nil {
			log.Error("prune recordings", "err", err)
		}
		if bill.Enabled() && resyncDue(bill.LastResync(ctx), time.Now()) {
			_, _ = bill.Resync(ctx, false) // logged and shown in the studio
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// resyncDue says whether housekeeping should mirror Stripe again: daily, and
// hourly while the last run failed.
func resyncDue(last billing.ResyncResult, now time.Time) bool {
	return last.At.IsZero() || last.Err != "" || now.Sub(last.At) >= 24*time.Hour
}

// --- user ----------------------------------------------------------------

// readPassword prompts for a password and reads the whole line, so a
// passphrase of several words works. A terminal doesn't echo it.
func readPassword() (string, error) {
	fmt.Fprint(os.Stderr, "Password: ")
	if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
		b, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		return string(b), err
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func userCmd(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: freestage user [create|password] ...")
	}
	sub, args := args[0], args[1:]
	fs := flag.NewFlagSet("user "+sub, flag.ContinueOnError)
	email := fs.String("email", "", "account email")
	name := fs.String("name", "", "display name (create only)")
	role := fs.String("role", store.RoleMember, "owner, admin, moderator or member (create only)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *email == "" {
		return errors.New("-email is required")
	}
	password := os.Getenv("FREESTAGE_PASSWORD")
	if password == "" {
		var err error
		if password, err = readPassword(); err != nil || password == "" {
			return errors.New("no password given (type it, or set FREESTAGE_PASSWORD)")
		}
	}
	if err := auth.ValidatePassword(password); err != nil {
		return err
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	ctx := context.Background()
	st, err := openStore(ctx, cfg)
	if err != nil {
		return err
	}
	defer st.Close()

	switch sub {
	case "create":
		switch *role {
		case store.RoleOwner, store.RoleAdmin, store.RoleModerator, store.RoleMember:
		default:
			return fmt.Errorf("unknown role %q", *role)
		}
		u, err := st.CreateUser(ctx, *email, *name, hash, *role)
		if err != nil {
			return err
		}
		_ = st.MarkEmailVerified(ctx, u.ID)
		fmt.Printf("created %s (%s)\n", u.Email, u.Role)
	case "password":
		u, err := st.UserByEmail(ctx, *email)
		if err != nil {
			return fmt.Errorf("%s: %w", *email, err)
		}
		if err := st.SetPassword(ctx, u.ID, hash); err != nil {
			return err
		}
		_ = st.DeleteUserSessions(ctx, u.ID, "")
		fmt.Printf("password updated for %s; existing sessions signed out\n", u.Email)
	default:
		return fmt.Errorf("unknown user command %q", sub)
	}
	return nil
}
