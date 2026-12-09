package chat

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"freestage/internal/access"
	"freestage/internal/store"
)

func TestChatRoundTripAndModeration(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ch, _ := st.CreateChannel(ctx, store.ChannelInput{Slug: "show", Title: "Show", Access: store.AccessPublic,
		ChatMode: store.ChatSignedIn, AudioKbps: 128}, "k")
	fan, _ := st.CreateUser(ctx, "fan@x.io", "Fan", "h", store.RoleMember)
	mod, _ := st.CreateUser(ctx, "mod@x.io", "Mod", "h", store.RoleModerator)
	users := map[string]*store.User{"fan": fan, "mod": mod}

	hub := &Hub{Store: st, Access: access.NewService(st), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hub.Serve(w, r, ch, users[r.URL.Query().Get("as")], "")
	}))
	defer srv.Close()

	dial := func(as string) *websocket.Conn {
		c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/?as="+as, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	read := func(c *websocket.Conn) out {
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		var m out
		if err := c.ReadJSON(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	anon := dial("")
	if h := read(anon); h.Type != "hello" || h.CanChat || h.Reason != string(access.DenySignIn) {
		t.Fatalf("anonymous hello = %+v", h)
	}
	fanConn := dial("fan")
	if h := read(fanConn); !h.CanChat || h.CanModerate {
		t.Fatalf("fan hello = %+v", h)
	}
	modConn := dial("mod")
	if h := read(modConn); !h.CanModerate {
		t.Fatalf("mod hello = %+v", h)
	}

	// Anonymous viewers can't post.
	anon.WriteJSON(in{Type: "send", Body: "hi"})
	if e := read(anon); e.Type != "error" {
		t.Fatalf("anonymous send = %+v", e)
	}

	// A message reaches everyone, cleaned of control characters.
	fanConn.WriteJSON(in{Type: "send", Body: "  hello\x07 there\n "})
	for _, c := range []*websocket.Conn{anon, fanConn, modConn} {
		if m := read(c); m.Type != "msg" || m.Body != "hello there" || m.User.Name != "Fan" {
			t.Fatalf("broadcast = %+v", m)
		}
	}

	// Moderators can delete; members can't.
	msgs, _ := st.RecentChat(ctx, ch.ID, 10)
	fanConn.WriteJSON(in{Type: "delete", ID: msgs[0].ID})
	modConn.WriteJSON(in{Type: "delete", ID: msgs[0].ID})
	if d := read(anon); d.Type != "delete" || d.ID != msgs[0].ID {
		t.Fatalf("delete broadcast = %+v", d)
	}
	if left, _ := st.RecentChat(ctx, ch.ID, 10); len(left) != 0 {
		t.Fatal("deleted message still in history")
	}

	// A timeout takes effect on the open connection immediately.
	modConn.WriteJSON(in{Type: "ban", UserID: fan.ID, Minutes: 5})
	read(anon) // the system notice
	fanConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		m := read(fanConn)
		if m.Type == "system" {
			break
		}
	}
	fanConn.WriteJSON(in{Type: "send", Body: "let me talk"})
	if e := read(fanConn); e.Type != "error" || e.Reason != string(access.DenyBanned) {
		t.Fatalf("banned send = %+v", e)
	}
}

// Open sockets pick up access changes: a demoted moderator loses moderation,
// and a viewer who may no longer watch is dropped.
func TestRefreshAppliesAccessChanges(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	in := store.ChannelInput{Slug: "show", Title: "Show", Access: store.AccessPublic, ChatMode: store.ChatSignedIn, AudioKbps: 128}
	ch, _ := st.CreateChannel(ctx, in, "k")
	mod, _ := st.CreateUser(ctx, "mod@x.io", "Mod", "h", store.RoleModerator)
	hub := &Hub{Store: st, Access: access.NewService(st), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	v, _ := hub.Access.ViewerByID(ctx, mod.ID)
	modClient := &client{room: ch.ID, userID: mod.ID, ch: ch, viewer: v}
	if _, _, ok := hub.moderator(modClient); !ok {
		t.Fatal("a moderator should moderate")
	}
	st.SetRole(ctx, mod.ID, store.RoleMember)
	hub.Access.Forget(mod.ID)
	if _, _, ok := hub.moderator(modClient); ok {
		t.Fatal("a demoted moderator kept moderation rights")
	}

	anon := &client{room: ch.ID, ch: ch}
	if ok, _ := hub.refresh(anon); !ok {
		t.Fatal("anyone may watch a public channel")
	}
	in.Access = store.AccessMembers
	if err := st.UpdateChannel(ctx, ch.ID, in); err != nil {
		t.Fatal(err)
	}
	if ok, reason := hub.refresh(anon); ok || reason == "" {
		t.Fatalf("an anonymous viewer kept a channel that became members-only (reason %q)", reason)
	}
}

// A socket ends with the session it was opened under, so a stolen cookie's
// connection can't keep posting after the victim logs out.
func TestSocketEndsWithItsSession(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ch, _ := st.CreateChannel(ctx, store.ChannelInput{Slug: "show", Title: "Show", Access: store.AccessPublic,
		ChatMode: store.ChatSignedIn, AudioKbps: 128}, "k")
	fan, _ := st.CreateUser(ctx, "fan@x.io", "Fan", "h", store.RoleMember)
	st.CreateSession(ctx, "session-hash", fan.ID, time.Hour, "", "")
	hub := &Hub{Store: st, Access: access.NewService(st), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hub.Serve(w, r, ch, fan, "session-hash")
	}))
	defer srv.Close()
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	var hello out
	if err := c.ReadJSON(&hello); err != nil || !hello.CanChat {
		t.Fatalf("hello = %+v, %v", hello, err)
	}

	st.DeleteSession(ctx, "session-hash") // logout
	c.WriteJSON(in{Type: "send", Body: "still me"})
	for {
		var m out
		if err := c.ReadJSON(&m); err != nil {
			break // closed, as it should be
		}
		if m.Type == "msg" {
			t.Fatal("a message was accepted after logout")
		}
	}
	if msgs, _ := st.RecentChat(ctx, ch.ID, 10); len(msgs) != 0 {
		t.Fatalf("stored after logout: %+v", msgs)
	}
}

// Pings count toward the frame limit: each one costs the server a pong.
func TestPingFloodIsDropped(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ch, _ := st.CreateChannel(ctx, store.ChannelInput{Slug: "show", Title: "Show", Access: store.AccessPublic,
		ChatMode: store.ChatSignedIn, AudioKbps: 128}, "k")
	hub := &Hub{Store: st, Access: access.NewService(st), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hub.Serve(w, r, ch, nil, "")
	}))
	defer srv.Close()
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := 0; i < frameLimit+5; i++ {
		if err := c.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)); err != nil {
			break
		}
	}
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		if _, _, err := c.ReadMessage(); err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				t.Fatal("a ping flood was not disconnected")
			}
			return
		}
	}
}

// room serves a chat room for ch and returns how to join it as one of users
// (by key, "" for anonymous) and how to read the next message.
func room(t *testing.T, st *store.Store, ch *store.Channel, users map[string]*store.User) (func(string) *websocket.Conn, func(*websocket.Conn) out) {
	t.Helper()
	hub := &Hub{Store: st, Access: access.NewService(st), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hub.Serve(w, r, ch, users[r.URL.Query().Get("as")], "")
	}))
	t.Cleanup(srv.Close)
	dial := func(as string) *websocket.Conn {
		c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/?as="+as, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	read := func(c *websocket.Conn) out {
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		var m out
		if err := c.ReadJSON(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	return dial, read
}

// Chat is public. Someone who never set a display name must not be shown
// under the start of their email address, live, in history or when timed
// out, and must keep one recognisable name throughout.
func TestNamelessChattersDoNotShowTheirEmail(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ch, _ := st.CreateChannel(ctx, store.ChannelInput{Slug: "show", Title: "Show", Access: store.AccessPublic,
		ChatMode: store.ChatSignedIn, AudioKbps: 128}, "k")
	fan, _ := st.CreateUser(ctx, "jane.doe.1985@x.io", "", "h", store.RoleMember)
	mod, _ := st.CreateUser(ctx, "mod@x.io", "Mod", "h", store.RoleModerator)
	dial, read := room(t, st, ch, map[string]*store.User{"fan": fan, "mod": mod})

	fanConn, watcher := dial("fan"), dial("")
	read(fanConn)
	read(watcher)
	fanConn.WriteJSON(in{Type: "send", Body: "hello"})
	live := read(watcher).User.Name
	if live == "" || strings.Contains(live, "jane") {
		t.Fatalf("live message shown as %q", live)
	}
	late := dial("")
	if h := read(late); len(h.Messages) != 1 || h.Messages[0].User.Name != live {
		t.Fatalf("history shows %+v, live showed %q", h.Messages, live)
	}
	modConn := dial("mod")
	read(modConn)
	modConn.WriteJSON(in{Type: "ban", UserID: fan.ID, Minutes: 5})
	if s := read(late); s.Type != "system" || strings.Contains(s.Body, "jane") || !strings.Contains(s.Body, live) {
		t.Fatalf("timeout notice = %q", s.Body)
	}
}

// Text-direction overrides would let a message display as something other
// than what was typed ("txt.exe" shown as "exe.txt"); they are dropped, as
// are invisible spaces. Joiners stay: emoji sequences are built from them.
func TestDirectionOverridesAreDropped(t *testing.T) {
	r := func(c rune) string { return string(c) }
	rlo, rli, pdi, zwsp, bom, zwj := r(0x202E), r(0x2067), r(0x2069), r(0x200B), r(0xFEFF), r(0x200D)
	family := "family " + r(0x1F468) + zwj + r(0x1F469) + zwj + r(0x1F467)
	for in, want := range map[string]string{
		"invoice" + rlo + "fdp.exe":     "invoicefdp.exe",
		rli + "hidden" + pdi + " order": "hidden order",
		"a" + zwsp + "b" + bom:          "ab",
		family:                          family,
	} {
		if got := clean(in); got != want {
			t.Errorf("clean(%+q) = %+q, want %+q", in, got, want)
		}
	}
}
