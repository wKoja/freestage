// Package mail delivers email through a database outbox. Callers enqueue in
// the same request that caused the email, so a crash or an SMTP outage delays
// mail instead of losing it; a worker drains the outbox with retries.
package mail

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"net/url"
	"strings"
	"time"

	"freestage/internal/store"
)

const maxAttempts = 8

// Sender delivers one message.
type Sender interface {
	Send(ctx context.Context, to, subject, body string) error
}

// LogSender prints mail instead of sending it, for development and for
// deployments that have not configured SMTP yet.
type LogSender struct{ Log *slog.Logger }

func (l LogSender) Send(_ context.Context, to, subject, body string) error {
	l.Log.Info("email (SMTP not configured, not sent)", "to", to, "subject", subject, "body", body)
	return nil
}

// SMTPSender sends via an SMTP relay. smtps:// connects over TLS from the
// start. smtp:// upgrades with STARTTLS, and refuses a relay that doesn't
// offer it unless the relay is on this machine: mail carries password-reset
// links. smtp+insecure:// allows plaintext, for a relay on a network the
// operator trusts.
type SMTPSender struct {
	host     string
	port     string
	implicit bool
	// plaintext allows a relay without STARTTLS (smtp+insecure://).
	plaintext bool
	user      string
	pass      string
	from      *mail.Address
	// dial connects for smtp://; nil means a plain TCP dial. Tests replace it.
	dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

func NewSMTPSender(rawURL, from string) (*SMTPSender, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	addr, err := mail.ParseAddress(from)
	if err != nil {
		return nil, fmt.Errorf("MAIL_FROM: %w", err)
	}
	s := &SMTPSender{host: u.Hostname(), port: u.Port(), from: addr}
	switch u.Scheme {
	case "smtp", "smtp+insecure":
		s.plaintext = u.Scheme == "smtp+insecure"
		if s.port == "" {
			s.port = "587"
		}
	case "smtps":
		s.implicit = true
		if s.port == "" {
			s.port = "465"
		}
	default:
		return nil, fmt.Errorf("SMTP_URL scheme must be smtp, smtps or smtp+insecure, got %q", u.Scheme)
	}
	if u.User != nil {
		s.user = u.User.Username()
		s.pass, _ = u.User.Password()
	}
	return s, nil
}

func (s *SMTPSender) Send(ctx context.Context, to, subject, body string) error {
	addr := net.JoinHostPort(s.host, s.port)
	d := net.Dialer{Timeout: 15 * time.Second}
	var conn net.Conn
	var err error
	if s.implicit {
		conn, err = tls.DialWithDialer(&d, "tcp", addr, &tls.Config{ServerName: s.host})
	} else if s.dial != nil {
		conn, err = s.dial(ctx, "tcp", addr)
	} else {
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return err
	}
	conn.SetDeadline(time.Now().Add(60 * time.Second))
	c, err := smtp.NewClient(conn, s.host)
	if err != nil {
		conn.Close()
		return err
	}
	defer c.Close()
	if !s.implicit {
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(&tls.Config{ServerName: s.host}); err != nil {
				return err
			}
		} else if !s.plaintext && !onThisMachine(s.host) {
			return fmt.Errorf("SMTP relay %s does not offer STARTTLS, so mail would cross the network unencrypted; "+
				"use smtps://, a relay with STARTTLS, or smtp+insecure:// if the network is trusted", s.host)
		}
	}
	if s.user != "" {
		if err := c.Auth(smtp.PlainAuth("", s.user, s.pass, s.host)); err != nil {
			return err
		}
	}
	if err := c.Mail(s.from.Address); err != nil {
		return err
	}
	if err := c.Rcpt(to); err != nil {
		return err
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(compose(s.from.String(), to, subject, body)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	// The relay accepted the message when DATA completed. Some drop the line
	// instead of answering QUIT; failing now would send it again.
	_ = c.Quit()
	return nil
}

// onThisMachine reports whether host is a loopback name or address.
func onThisMachine(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func compose(from, to, subject, body string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", from)
	fmt.Fprintf(&b, "To: %s\r\n", to)
	fmt.Fprintf(&b, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", subject))
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	b.WriteString("Content-Transfer-Encoding: 8bit\r\n\r\n")
	b.WriteString(strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n"))
	return []byte(b.String())
}

// Worker drains the outbox.
type Worker struct {
	Store  *store.Store
	Sender Sender
	Log    *slog.Logger
}

func (w *Worker) Run(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		w.drain(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (w *Worker) drain(ctx context.Context) {
	for {
		batch, err := w.Store.DueMail(ctx, 50)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				w.Log.Error("read outbox", "err", err)
			}
			return
		}
		if len(batch) == 0 {
			return
		}
		for _, m := range batch {
			if ctx.Err() != nil {
				return
			}
			sctx, cancel := context.WithTimeout(ctx, 90*time.Second)
			err := w.Sender.Send(sctx, m.To, m.Subject, m.Body)
			cancel()
			if err == nil {
				if err := w.Store.MarkMailSent(ctx, m.ID); err != nil {
					w.Log.Error("mark mail sent", "err", err)
				}
				continue
			}
			// Exponential backoff: 1m, 2m, 4m ... then park it for good.
			retry := time.Minute << m.Attempts
			if m.Attempts+1 >= maxAttempts {
				retry = 100 * 365 * 24 * time.Hour
				w.Log.Error("giving up on email", "to", m.To, "subject", m.Subject, "err", err)
			} else {
				w.Log.Warn("email failed, will retry", "to", m.To, "in", retry, "err", err)
			}
			if err := w.Store.MarkMailFailed(ctx, m.ID, err.Error(), retry); err != nil {
				w.Log.Error("mark mail failed", "err", err)
				return
			}
		}
		if len(batch) < 50 {
			return
		}
	}
}
