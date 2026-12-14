package web

import (
	"errors"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"freestage/internal/auth"
	"freestage/internal/billing"
	mailmsg "freestage/internal/mail"
	"freestage/internal/store"
	"freestage/internal/web/views"
)

const (
	verifyTTL = 48 * time.Hour
	resetTTL  = time.Hour
)

// form echoes submitted values back into a form after a validation error.
func form(r *http.Request, err string, keys ...string) views.Form {
	f := views.Form{Values: map[string]string{}, Error: err, Next: safeNext(r.FormValue("next"))}
	for _, k := range keys {
		f.Values[k] = r.FormValue(k)
	}
	return f
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request, u *store.User) error {
	token, hash := auth.NewToken()
	if err := s.Store.CreateSession(r.Context(), hash, u.ID, sessionTTL, s.clientIP(r), r.UserAgent()); err != nil {
		return err
	}
	s.setSessionCookie(w, token)
	return nil
}

func validEmail(e string) bool {
	a, err := mail.ParseAddress(e)
	return err == nil && a.Address == e && len(e) <= 254
}

// sendVerification emails a confirmation link. Go-live emails only go to
// confirmed addresses, so nobody can sign a stranger up for them.
func (s *Server) sendVerification(r *http.Request, u *store.User) error {
	token, hash := auth.NewToken()
	if err := s.Store.CreateUserToken(r.Context(), hash, u.ID, "verify_email", verifyTTL); err != nil {
		return err
	}
	m := mailmsg.VerifyEmail(s.siteSettings(r.Context()).Name, s.Cfg.URL("/verify/"+token))
	return s.Store.EnqueueMail(r.Context(), u.Email, m.Subject, m.Body)
}

// --- Signup / login / logout ---------------------------------------------

func (s *Server) signupForm(w http.ResponseWriter, r *http.Request) {
	if currentUser(r) != nil {
		http.Redirect(w, r, "/account", http.StatusSeeOther)
		return
	}
	s.ok(w, r, views.Signup(s.page(w, r, "Create an account"), form(r, "")))
}

func (s *Server) signup(w http.ResponseWriter, r *http.Request) {
	fail := func(msg string) {
		s.render(w, r, http.StatusUnprocessableEntity,
			views.Signup(s.page(w, r, "Create an account"), form(r, msg, "name", "email")))
	}
	if !s.signupLimiter.Allow(s.clientKey(r)) {
		fail("Too many accounts created from your network. Try again later.")
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	email := strings.TrimSpace(r.FormValue("email"))
	password := r.FormValue("password")
	if !validEmail(email) {
		fail("Enter a valid email address.")
		return
	}
	if len(name) > 80 {
		fail("Name is too long.")
		return
	}
	if err := auth.ValidatePassword(password); err != nil {
		fail(capitalize(err.Error()) + ".")
		return
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	u, err := s.Store.CreateUser(r.Context(), email, name, hash, store.RoleMember)
	if store.IsUniqueViolation(err) {
		fail("An account with that email already exists. Log in instead.")
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if err := s.sendVerification(r, u); err != nil {
		s.Log.Error("send verification", "err", err)
	}
	if err := s.startSession(w, r, u); err != nil {
		s.serverError(w, r, err)
		return
	}
	next := safeNext(r.FormValue("next"))
	if next == "" {
		next = "/"
	}
	s.redirectFlash(w, r, next, "ok", "Welcome! Check your inbox to confirm your email.")
}

func (s *Server) loginForm(w http.ResponseWriter, r *http.Request) {
	if currentUser(r) != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.ok(w, r, views.Login(s.page(w, r, "Log in"), form(r, "")))
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	email := strings.TrimSpace(r.FormValue("email"))
	password := r.FormValue("password")
	fail := func(msg string) {
		s.render(w, r, http.StatusUnauthorized, views.Login(s.page(w, r, "Log in"), form(r, msg, "email")))
	}
	// The attempt is counted before the password is hashed, so guesses sent
	// together can't all be checked before the first failure is recorded. A
	// right password gives it back.
	ipKey, emailKey := "ip:"+s.clientKey(r), "email:"+strings.ToLower(email)
	if !s.loginLimiter.Reserve(ipKey, emailKey) {
		fail("Too many attempts. Wait a few minutes, or reset your password.")
		return
	}
	u, err := s.Store.UserByEmail(r.Context(), email)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.loginLimiter.Release(ipKey, emailKey)
		s.serverError(w, r, err)
		return
	}
	if u == nil {
		auth.BurnTime(password)
	}
	if u == nil || auth.CheckPassword(u.PasswordHash, password) != nil || u.DisabledAt != nil {
		fail("That email and password don't match.")
		return
	}
	s.loginLimiter.Release(ipKey)
	s.loginLimiter.Reset(emailKey)
	if err := s.startSession(w, r, u); err != nil {
		s.serverError(w, r, err)
		return
	}
	next := safeNext(r.FormValue("next"))
	if next == "" {
		next = "/"
		if u.IsStaff() {
			next = "/studio"
		}
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if h := currentSessionHash(r); h != "" {
		if err := s.Store.DeleteSession(r.Context(), h); err != nil {
			s.Log.Error("delete session", "err", err)
		}
	}
	s.clearCookie(w, sessionCookie)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// --- Password reset & email verification -----------------------------------

func (s *Server) forgotForm(w http.ResponseWriter, r *http.Request) {
	s.ok(w, r, views.Forgot(s.page(w, r, "Reset password")))
}

func (s *Server) forgot(w http.ResponseWriter, r *http.Request) {
	email := strings.TrimSpace(r.FormValue("email"))
	// Same answer whether or not the account exists.
	done := func() {
		s.redirectFlash(w, r, "/login", "ok", "If an account exists for that address, a reset link is on its way.")
	}
	if !s.mailLimiter.Allow("ip:"+s.clientKey(r)) || !s.mailLimiter.Allow("email:"+strings.ToLower(email)) {
		done()
		return
	}
	u, err := s.Store.UserByEmail(r.Context(), email)
	if err != nil || u.DisabledAt != nil {
		done()
		return
	}
	token, hash := auth.NewToken()
	if err := s.Store.CreateUserToken(r.Context(), hash, u.ID, "reset_password", resetTTL); err != nil {
		s.serverError(w, r, err)
		return
	}
	m := mailmsg.ResetPassword(s.siteSettings(r.Context()).Name, s.Cfg.URL("/reset/"+token))
	if err := s.Store.EnqueueMail(r.Context(), u.Email, m.Subject, m.Body); err != nil {
		s.Log.Error("enqueue reset", "err", err)
	}
	done()
}

func (s *Server) resetForm(w http.ResponseWriter, r *http.Request) {
	s.ok(w, r, views.Reset(s.page(w, r, "Choose a new password"), r.PathValue("token"), ""))
}

func (s *Server) reset(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	password := r.FormValue("password")
	if err := auth.ValidatePassword(password); err != nil {
		s.render(w, r, http.StatusUnprocessableEntity, views.Reset(s.page(w, r, "Choose a new password"),
			token, capitalize(err.Error())+"."))
		return
	}
	uid, err := s.Store.ConsumeUserToken(r.Context(), auth.HashToken(token), "reset_password")
	if err != nil {
		s.redirectFlash(w, r, "/forgot", "error", "That reset link has expired or was already used. Request a new one.")
		return
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if err := s.Store.SetPassword(r.Context(), uid, hash); err != nil {
		s.serverError(w, r, err)
		return
	}
	// A reset means the old password may be known to someone else: end every
	// session. Receiving the link proves the mailbox, so mark it verified.
	_ = s.Store.DeleteUserSessions(r.Context(), uid, "")
	_ = s.Store.MarkEmailVerified(r.Context(), uid)
	s.redirectFlash(w, r, "/login", "ok", "Password changed. Log in with your new password.")
}

func (s *Server) verify(w http.ResponseWriter, r *http.Request) {
	uid, err := s.Store.ConsumeUserToken(r.Context(), auth.HashToken(r.PathValue("token")), "verify_email")
	if err != nil {
		s.redirectFlash(w, r, "/account", "error", "That confirmation link has expired. Send a new one from your account.")
		return
	}
	if err := s.Store.MarkEmailVerified(r.Context(), uid); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.redirectFlash(w, r, "/account", "ok", "Email confirmed.")
}

func (s *Server) resendVerification(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	if !s.mailLimiter.Allow("verify:" + strconv.FormatInt(u.ID, 10)) {
		s.redirectFlash(w, r, "/account", "error", "We've sent a few already. Check your spam folder.")
		return
	}
	if err := s.sendVerification(r, u); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.redirectFlash(w, r, "/account", "ok", "Confirmation email sent.")
}

// unsubscribe turns off go-live emails from a link in one, without logging
// in. The link itself only asks; the POST from that page (or from a mail
// client's one-click unsubscribe) makes the change.
func (s *Server) unsubscribe(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if !auth.Equal(r.PathValue("mac"), s.sign("unsubscribe", uid)) {
		s.notFound(w, r)
		return
	}
	id, _ := strconv.ParseInt(uid, 10, 64)
	u, err := s.Store.UserByID(r.Context(), id)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		s.ok(w, r, views.Unsubscribe(s.page(w, r, "Unsubscribe")))
		return
	}
	if err := s.Store.UpdateUserProfile(r.Context(), u.ID, u.Name, false); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.ok(w, r, views.ErrorPage(s.page(w, r, "Unsubscribed"), "You're unsubscribed",
		"You won't get go-live emails any more. You can turn them back on from your account."))
}

// UnsubscribeURL is the one-click opt-out link for go-live emails.
func (s *Server) UnsubscribeURL(uid int64) string {
	id := strconv.FormatInt(uid, 10)
	return s.Cfg.URL("/unsubscribe/" + id + "/" + s.sign("unsubscribe", id))
}

// --- First-run setup -----------------------------------------------------------

func (s *Server) setupForm(w http.ResponseWriter, r *http.Request) {
	if owner, _ := s.Store.HasOwner(r.Context()); owner {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	// A claim link (/setup?code=…&email=…&site_name=…) fills the form in.
	s.ok(w, r, views.Setup(s.page(w, r, "Set up your site"), form(r, "", "code", "site_name", "email")))
}

func (s *Server) setup(w http.ResponseWriter, r *http.Request) {
	if owner, _ := s.Store.HasOwner(r.Context()); owner {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	fail := func(msg string) {
		s.render(w, r, http.StatusUnprocessableEntity,
			views.Setup(s.page(w, r, "Set up your site"), form(r, msg, "code", "site_name", "name", "email")))
	}
	if !s.loginLimiter.Allow("setup:" + s.clientKey(r)) {
		fail("Too many attempts. Wait a few minutes.")
		return
	}
	if s.SetupCode == "" || !auth.Equal(strings.ToUpper(strings.TrimSpace(r.FormValue("code"))), s.SetupCode) {
		fail("That setup code is wrong. Use the code from your setup link, or the one printed in the server log when the server starts.")
		return
	}
	email := strings.TrimSpace(r.FormValue("email"))
	if !validEmail(email) {
		fail("Enter a valid email address.")
		return
	}
	if err := auth.ValidatePassword(r.FormValue("password")); err != nil {
		fail(capitalize(err.Error()) + ".")
		return
	}
	hash, err := auth.HashPassword(r.FormValue("password"))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	u, err := s.Store.CreateUser(r.Context(), email, r.FormValue("name"), hash, store.RoleOwner)
	if err != nil {
		fail("Couldn't create the account: " + err.Error())
		return
	}
	_ = s.Store.MarkEmailVerified(r.Context(), u.ID)
	if name := strings.TrimSpace(r.FormValue("site_name")); name != "" {
		_ = s.Store.SetSettings(r.Context(), map[string]string{"site.name": name})
		s.invalidateSite()
	}
	s.audit(r, "site.setup", email, "")
	if err := s.startSession(w, r, u); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.redirectFlash(w, r, "/studio", "ok", "You're the owner. Create your first channel to get an ingest URL.")
}

// --- Account -------------------------------------------------------------------

func (s *Server) accountPage(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	ms, err := s.Store.UserMemberships(r.Context(), u.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.ok(w, r, views.Account(s.page(w, r, "Your account"), views.AccountData{Memberships: ms, Now: time.Now()}))
}

// welcome is where Stripe returns a new member after checkout.
func (s *Server) welcome(w http.ResponseWriter, r *http.Request) {
	if err := s.Billing.CompleteCheckout(r.Context(), currentUser(r), r.URL.Query().Get("session_id")); err != nil {
		// The webhook will catch up; the member may just wait a few seconds.
		s.Log.Warn("complete checkout", "err", err)
	}
	s.redirectFlash(w, r, "/account", "ok", "You're in. Thanks for supporting the show!")
}

func (s *Server) updateProfile(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	name := strings.TrimSpace(r.FormValue("name"))
	if len(name) > 80 {
		s.redirectFlash(w, r, "/account", "error", "Name is too long.")
		return
	}
	if err := s.Store.UpdateUserProfile(r.Context(), u.ID, name, r.FormValue("notify_live") == "on"); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.redirectFlash(w, r, "/account", "ok", "Saved.")
}

// currentPasswordOK checks the password a signed-in user re-enters to change
// their email or password. Failures count like failed logins, so a stolen
// session can't be used to guess it.
func (s *Server) currentPasswordOK(w http.ResponseWriter, r *http.Request, u *store.User, password string) bool {
	key := "current:" + strconv.FormatInt(u.ID, 10)
	if !s.loginLimiter.Reserve(key) {
		s.redirectFlash(w, r, "/account", "error", "Too many attempts. Try again in a few minutes.")
		return false
	}
	if auth.CheckPassword(u.PasswordHash, password) != nil {
		s.redirectFlash(w, r, "/account", "error", "Your current password is wrong.")
		return false
	}
	s.loginLimiter.Release(key)
	return true
}

func (s *Server) updateEmail(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	email := strings.TrimSpace(r.FormValue("email"))
	if !s.currentPasswordOK(w, r, u, r.FormValue("password")) {
		return
	}
	if !validEmail(email) {
		s.redirectFlash(w, r, "/account", "error", "Enter a valid email address.")
		return
	}
	err := s.Store.UpdateUserEmail(r.Context(), u.ID, email)
	if store.IsUniqueViolation(err) {
		s.redirectFlash(w, r, "/account", "error", "Another account uses that email.")
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	u.Email = email
	if err := s.sendVerification(r, u); err != nil {
		s.Log.Error("send verification", "err", err)
	}
	s.redirectFlash(w, r, "/account", "ok", "Email changed. Confirm the new address from your inbox.")
}

func (s *Server) updatePassword(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	if !s.currentPasswordOK(w, r, u, r.FormValue("current")) {
		return
	}
	if err := auth.ValidatePassword(r.FormValue("password")); err != nil {
		s.redirectFlash(w, r, "/account", "error", capitalize(err.Error())+".")
		return
	}
	hash, err := auth.HashPassword(r.FormValue("password"))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if err := s.Store.SetPassword(r.Context(), u.ID, hash); err != nil {
		s.serverError(w, r, err)
		return
	}
	_ = s.Store.DeleteUserSessions(r.Context(), u.ID, currentSessionHash(r))
	s.redirectFlash(w, r, "/account", "ok", "Password changed. Other devices were signed out.")
}

func (s *Server) billingPortal(w http.ResponseWriter, r *http.Request) {
	url, err := s.Billing.Portal(r.Context(), currentUser(r))
	switch {
	case errors.Is(err, billing.ErrNoCustomer), errors.Is(err, billing.ErrDisabled):
		s.redirectFlash(w, r, "/account", "error", "There's no billing history on this account yet.")
	case err != nil:
		s.Log.Error("billing portal", "err", err)
		s.redirectFlash(w, r, "/account", "error", "Couldn't open billing. Please try again.")
	default:
		http.Redirect(w, r, url, http.StatusSeeOther)
	}
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
