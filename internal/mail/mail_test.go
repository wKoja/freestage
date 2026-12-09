package mail

import (
	"bufio"
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
)

// plainRelay is an SMTP server that never offers STARTTLS. It counts the
// messages it accepts.
func plainRelay(t *testing.T) (addr string, delivered *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	delivered = new(atomic.Int32)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				r := bufio.NewReader(conn)
				say := func(s string) { conn.Write([]byte(s + "\r\n")) }
				say("220 relay ESMTP")
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					switch cmd := strings.ToUpper(strings.TrimSpace(line)); {
					case strings.HasPrefix(cmd, "EHLO"):
						say("250-relay")
						say("250 8BITMIME")
					case cmd == "DATA":
						say("354 go ahead")
						for {
							l, err := r.ReadString('\n')
							if err != nil {
								return
							}
							if l == ".\r\n" {
								break
							}
						}
						delivered.Add(1)
						say("250 queued")
					case cmd == "QUIT":
						say("221 bye")
						return
					default:
						say("250 ok")
					}
				}
			}()
		}
	}()
	return ln.Addr().String(), delivered
}

// sender returns a sender for rawURL whose connections reach relay,
// whatever host the URL names.
func sender(t *testing.T, rawURL, relay string) *SMTPSender {
	t.Helper()
	s, err := NewSMTPSender(rawURL, "Site <site@example.test>")
	if err != nil {
		t.Fatal(err)
	}
	s.dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, relay)
	}
	return s
}

// Mail carries password-reset links. A relay elsewhere that offers no
// STARTTLS (or an attacker who strips it from the greeting) must not get
// them in the clear.
func TestRemoteRelayWithoutTLSIsRefused(t *testing.T) {
	relay, delivered := plainRelay(t)
	err := sender(t, "smtp://mail.example.test:587", relay).Send(context.Background(), "fan@example.test", "Reset", "link")
	if err == nil || delivered.Load() != 0 {
		t.Fatalf("sent in plaintext to a remote relay: err=%v, delivered=%d", err, delivered.Load())
	}
}

// A relay on this machine never crosses a network, and one on a network
// the operator trusts can be allowed explicitly with smtp+insecure://.
func TestPlaintextRelaysThatAreAllowed(t *testing.T) {
	for _, rawURL := range []string{"smtp://localhost:25", "smtp://127.0.0.1:25", "smtp://[::1]:25",
		"smtp+insecure://relay.internal:25"} {
		relay, delivered := plainRelay(t)
		if err := sender(t, rawURL, relay).Send(context.Background(), "fan@example.test", "Hi", "body"); err != nil || delivered.Load() != 1 {
			t.Errorf("%s: err=%v, delivered=%d", rawURL, err, delivered.Load())
		}
	}
}
