// Package chat is live chat over WebSockets: one room per channel, history in
// SQLite, moderation by staff. Rooms live in memory, which is correct for a
// single-process deployment and keeps message fan-out a loop over a map.
package chat

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"freestage/internal/access"
	"freestage/internal/ratelimit"
	"freestage/internal/store"
)

const (
	maxBody      = 500 // runes
	historySize  = 60
	pingInterval = 30 * time.Second
	// closeNoAccess is the WebSocket close code for a viewer turned away by
	// refresh; chat.js shows the reason instead of reconnecting.
	closeNoAccess = 4403
	// frameLimit caps the frames one socket may send per second. The page
	// sends a few a minute, so a client over it is flooding and is dropped.
	frameLimit = 20
	// recheck is how often an open socket re-reads its viewer and channel, so
	// a lapsed membership, a demoted moderator or a channel made private
	// reaches connections that are already open.
	recheck      = time.Minute
	readTimeout  = 75 * time.Second
	writeTimeout = 10 * time.Second
)

type Hub struct {
	Store      *store.Store
	Access     *access.Service
	Log        *slog.Logger
	PublicHost string
	// Audit records moderation actions.
	Audit func(ctx context.Context, actorID int64, action, subject, detail string)

	mu       sync.Mutex
	rooms    map[int64]map[*client]struct{}
	limiter  *ratelimit.Limiter
	upgrader websocket.Upgrader
	once     sync.Once
}

type client struct {
	conn *websocket.Conn
	// window and frames count incoming frames; only the read loop (and the
	// control-frame handlers it runs) touches them.
	window  time.Time
	frames  int
	send    chan []byte
	room    int64 // the channel's id; fixed for the connection's life
	userID  int64
	session string     // the hash of the signed-in user's session token
	mu      sync.Mutex // guards ch and viewer, which refresh replaces
	ch      *store.Channel
	viewer  access.Viewer
}

// state returns the client's current viewer and channel.
func (c *client) state() (access.Viewer, *store.Channel) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.viewer, c.ch
}

type outUser struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
}

type out struct {
	Type        string     `json:"type"`
	ID          int64      `json:"id,omitempty"`
	User        *outUser   `json:"user,omitempty"`
	Body        string     `json:"body,omitempty"`
	At          *time.Time `json:"at,omitempty"`
	Messages    []out      `json:"messages,omitempty"`
	CanChat     bool       `json:"can_chat,omitempty"`
	Reason      string     `json:"reason,omitempty"`
	CanModerate bool       `json:"can_moderate,omitempty"`
	Me          int64      `json:"me,omitempty"`
}

type in struct {
	Type    string `json:"type"`
	Body    string `json:"body"`
	ID      int64  `json:"id"`
	UserID  int64  `json:"user_id"`
	Minutes int    `json:"minutes"`
}

func (h *Hub) init() {
	h.once.Do(func() {
		h.rooms = map[int64]map[*client]struct{}{}
		h.limiter = ratelimit.New(5, 10*time.Second)
		h.upgrader = websocket.Upgrader{
			ReadBufferSize:  1024,
			WriteBufferSize: 4096,
			CheckOrigin:     h.checkOrigin,
		}
	})
}

// checkOrigin accepts same-origin connections, judged against both the
// request's Host and the configured public host (a proxy may rewrite Host).
func (h *Hub) checkOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host) || strings.EqualFold(u.Host, h.PublicHost)
}

// Serve upgrades the request and runs the client until it disconnects.
// session is the hash of the session u signed in with, "" when anonymous.
func (h *Hub) Serve(w http.ResponseWriter, r *http.Request, ch *store.Channel, u *store.User, session string) {
	h.init()
	v, err := h.Access.Viewer(r.Context(), u)
	if err != nil {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	if !access.CanWatch(v, ch) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // the upgrader already answered
	}
	c := &client{conn: conn, send: make(chan []byte, 64), room: ch.ID, ch: ch, viewer: v}
	if u != nil {
		c.userID, c.session = u.ID, session
	}
	conn.SetReadLimit(4096)

	history, err := h.Store.RecentChat(r.Context(), ch.ID, historySize)
	if err != nil {
		h.Log.Error("load chat history", "err", err)
	}
	hello := out{Type: "hello", Messages: make([]out, 0, len(history))}
	for _, m := range history {
		hello.Messages = append(hello.Messages, message(m))
	}
	denial := access.CanChat(v, ch, time.Now())
	hello.CanChat, hello.Reason = denial == access.DenyNone, string(denial)
	hello.CanModerate = access.CanModerate(v)
	if u != nil {
		hello.Me = u.ID
	}
	c.send <- encode(hello)

	h.join(c)
	defer h.leave(c)
	done := make(chan struct{})
	defer close(done)
	go c.writePump()
	go h.watch(c, done)
	h.readPump(c)
}

// watch refreshes the client every recheck until done, closing the
// connection once the viewer may no longer watch the channel.
func (h *Hub) watch(c *client, done <-chan struct{}) {
	t := time.NewTicker(recheck)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			if ok, reason := h.refresh(c); !ok {
				h.drop(c, reason)
				return
			}
		}
	}
}

// refresh re-reads the client's session, viewer and channel, and reports
// whether the client may stay. When it may not, reason says why, except for
// an ended session (logout, password change): that client may reconnect,
// signed out. A database error keeps the current state.
func (h *Hub) refresh(c *client) (ok bool, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if c.session != "" {
		if _, _, err := h.Store.SessionUser(ctx, c.session); errors.Is(err, store.ErrNotFound) {
			return false, ""
		}
	}
	ch, err := h.Store.ChannelByID(ctx, c.room)
	if errors.Is(err, store.ErrNotFound) {
		return false, "This channel is gone."
	}
	if err != nil {
		return true, ""
	}
	v, err := h.Access.ViewerByID(ctx, c.userID)
	if err != nil {
		return true, ""
	}
	c.mu.Lock()
	c.viewer, c.ch = v, ch
	c.mu.Unlock()
	switch {
	case !access.CanWatch(v, ch):
		return false, "You no longer have access to this channel."
	case ch.ChatMode == store.ChatOff:
		return false, "Chat is off."
	}
	return true, ""
}

// drop closes a client that refresh turned away. A reason goes out with a
// close code that tells chat.js to show it rather than reconnect.
func (h *Hub) drop(c *client, reason string) {
	if reason != "" {
		msg := websocket.FormatCloseMessage(closeNoAccess, reason)
		c.conn.WriteControl(websocket.CloseMessage, msg, time.Now().Add(writeTimeout))
	}
	c.conn.Close()
}

func message(m store.ChatMessage) out {
	at := m.CreatedAt
	return out{Type: "msg", ID: m.ID, Body: m.Body, At: &at,
		User: &outUser{ID: m.UserID, Name: store.PublicName(m.UserID, m.UserName), Role: m.UserRole}}
}

func encode(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func (h *Hub) join(c *client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.rooms[c.room] == nil {
		h.rooms[c.room] = map[*client]struct{}{}
	}
	h.rooms[c.room][c] = struct{}{}
}

func (h *Hub) leave(c *client) {
	h.mu.Lock()
	if room := h.rooms[c.room]; room != nil {
		if _, ok := room[c]; ok {
			delete(room, c)
			close(c.send)
		}
		if len(room) == 0 {
			delete(h.rooms, c.room)
		}
	}
	h.mu.Unlock()
	c.conn.Close()
}

// broadcast sends to every client in a room. A client whose buffer is full is
// too slow to keep up and is disconnected rather than allowed to stall others.
func (h *Hub) broadcast(channelID int64, msg []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.rooms[channelID] {
		select {
		case c.send <- msg:
		default:
			delete(h.rooms[channelID], c)
			close(c.send)
		}
	}
}

// System posts a notice to a room, e.g. "We're live".
func (h *Hub) System(channelID int64, text string) {
	h.init()
	now := time.Now().UTC()
	h.broadcast(channelID, encode(out{Type: "system", Body: text, At: &now}))
}

// Watchers returns how many chat connections a channel has.
func (h *Hub) Watchers(channelID int64) int {
	h.init()
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.rooms[channelID])
}

func (c *client) writePump() {
	ping := time.NewTicker(pingInterval)
	defer ping.Stop()
	for {
		select {
		case msg, ok := <-c.send:
			c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
			if !ok {
				c.conn.WriteMessage(websocket.CloseMessage, nil)
				c.conn.Close()
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				c.conn.Close()
				return
			}
		case <-ping.C:
			c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				c.conn.Close()
				return
			}
		}
	}
}

// flooding counts a frame and reports whether the client is over frameLimit.
func (c *client) flooding() bool {
	if now := time.Now(); now.Sub(c.window) >= time.Second {
		c.window, c.frames = now, 0
	}
	c.frames++
	return c.frames > frameLimit
}

var errFlood = errors.New("chat: too many frames")

func (h *Hub) readPump(c *client) {
	c.conn.SetReadDeadline(time.Now().Add(readTimeout))
	c.conn.SetPongHandler(func(string) error {
		if c.flooding() {
			return errFlood
		}
		c.conn.SetReadDeadline(time.Now().Add(readTimeout))
		return nil
	})
	// gorilla's own ping handler answers every ping; this one counts them first.
	c.conn.SetPingHandler(func(data string) error {
		if c.flooding() {
			return errFlood
		}
		err := c.conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(writeTimeout))
		var ne net.Error
		if err == websocket.ErrCloseSent || errors.As(err, &ne) {
			return nil
		}
		return err
	})
	for {
		_, raw, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		if c.flooding() {
			return
		}
		var m in
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		switch m.Type {
		case "send":
			h.handleSend(c, m.Body)
		case "delete":
			h.handleDelete(c, m.ID)
		case "ban":
			h.handleBan(c, m.UserID, m.Minutes)
		}
	}
}

// reply sends to one client. It takes the hub lock because broadcast may
// close a slow client's channel concurrently; sending on it then would panic.
func (h *Hub) reply(c *client, msg out) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.rooms[c.room][c]; !ok {
		return
	}
	select {
	case c.send <- encode(msg):
	default:
	}
}

func (h *Hub) handleSend(c *client, body string) {
	v, ch := c.state()
	if d := access.CanChat(v, ch, time.Now()); d != access.DenyNone {
		h.reply(c, out{Type: "error", Reason: string(d)})
		return
	}
	body = clean(body)
	if body == "" {
		return
	}
	if !v.User.IsStaff() && !h.limiter.Allow(strconv.FormatInt(v.User.ID, 10)) {
		h.reply(c, out{Type: "error", Reason: "Slow down a little."})
		return
	}
	// Re-checked per message, after the cheap checks above, so a socket can't
	// keep posting as someone who has since logged out or lost access.
	if ok, reason := h.refresh(c); !ok {
		h.drop(c, reason)
		return
	}
	v, ch = c.state()
	if d := access.CanChat(v, ch, time.Now()); d != access.DenyNone {
		h.reply(c, out{Type: "error", Reason: string(d)})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, at, err := h.Store.AddChatMessage(ctx, c.room, v.User.ID, body)
	if err != nil {
		h.Log.Error("save chat message", "err", err)
		h.reply(c, out{Type: "error", Reason: "Message not sent."})
		return
	}
	h.broadcast(c.room, encode(out{Type: "msg", ID: id, Body: body, At: &at,
		User: &outUser{ID: v.User.ID, Name: v.User.PublicName(), Role: v.User.Role}}))
}

// moderator re-reads the client before a moderation action, so a role
// removed since the connection opened no longer counts.
func (h *Hub) moderator(c *client) (access.Viewer, *store.Channel, bool) {
	// Most callers aren't moderators; turn them away before the database.
	if v, _ := c.state(); !access.CanModerate(v) {
		return v, nil, false
	}
	if ok, reason := h.refresh(c); !ok {
		h.drop(c, reason)
		return access.Viewer{}, nil, false
	}
	v, ch := c.state()
	return v, ch, access.CanModerate(v)
}

func (h *Hub) handleDelete(c *client, id int64) {
	if id == 0 {
		return
	}
	v, ch, ok := h.moderator(c)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.Store.DeleteChatMessage(ctx, c.room, id); err != nil {
		h.Log.Error("delete chat message", "err", err)
		return
	}
	h.broadcast(c.room, encode(out{Type: "delete", ID: id}))
	if h.Audit != nil {
		h.Audit(ctx, v.User.ID, "chat.delete", ch.Slug, strconv.FormatInt(id, 10))
	}
}

func (h *Hub) handleBan(c *client, userID int64, minutes int) {
	if userID == 0 || userID == c.userID {
		return
	}
	v, _, ok := h.moderator(c)
	if !ok {
		return
	}
	if minutes <= 0 || minutes > 60*24*365 {
		minutes = 10
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	target, err := h.Store.UserByID(ctx, userID)
	if err != nil || target.IsStaff() {
		return
	}
	until := time.Now().Add(time.Duration(minutes) * time.Minute).UTC()
	if err := h.Store.SetChatBan(ctx, userID, &until); err != nil {
		h.Log.Error("ban chatter", "err", err)
		return
	}
	h.Access.Forget(userID) // or a refresh would restore the cached, unbanned viewer
	// Apply to the banned user's open connections, in every room.
	h.mu.Lock()
	for _, room := range h.rooms {
		for cl := range room {
			cl.mu.Lock()
			if cl.viewer.User != nil && cl.viewer.User.ID == userID {
				u := *cl.viewer.User
				u.ChatBannedUntil = &until
				cl.viewer.User = &u
			}
			cl.mu.Unlock()
		}
	}
	h.mu.Unlock()
	h.System(c.room, target.PublicName()+" was timed out.")
	if h.Audit != nil {
		h.Audit(ctx, v.User.ID, "chat.ban", target.Email, strconv.Itoa(minutes)+" minutes")
	}
}

// clean trims, drops invisible and direction-changing characters, and caps
// length.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		if store.Hidden(r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > maxBody {
		s = string([]rune(s)[:maxBody])
	}
	return s
}
