package claudechannel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/google/uuid"
)

type packet struct {
	Action    string   `json:"action"`
	SessionID string   `json:"session_id,omitempty"`
	Chat      string   `json:"chat,omitempty"`
	Online    bool     `json:"online,omitempty"`
	Event     string   `json:"event,omitempty"`
	TurnID    string   `json:"turn_id,omitempty"`
	Text      string   `json:"text,omitempty"`
	Error     string   `json:"error,omitempty"`
	Code      string   `json:"code,omitempty"`
	Sessions  []string `json:"sessions,omitempty"`
}

// binding ties one Claude session to one chat. Chat is a chat-level session
// key; participant- or thread-scoped keys extend it.
type binding struct {
	Chat      string `json:"chat"`
	SessionID string `json:"session_id"`
}

type peer struct {
	conn net.Conn
	mu   sync.Mutex
}

// sink feeds one session's mirror; stop ends its renderer.
type sink struct {
	events chan packet
	stop   context.CancelFunc
}

func (p *peer) send(text string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.conn.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return err
	}
	return json.NewEncoder(p.conn).Encode(packet{Action: "prompt", Text: text})
}

type Broker struct {
	ctx          context.Context
	cancel       context.CancelFunc
	listener     *net.UnixListener
	bindingsPath string
	platforms    []core.Platform
	allowFrom    string

	mu       sync.Mutex
	peers    map[string]*peer
	bindings []binding
	sinks    map[string]sink
}

// Listen serves Claude sessions on a private Unix socket. A session is
// mirrored to the chat attached to it, where only allowFrom may prompt it.
func Listen(path string, platforms []core.Platform, allowFrom string) (*Broker, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("Claude Channel socket path must be absolute")
	}
	bindingsPath := path + ".bindings.json"
	var bindings []binding
	data, err := os.ReadFile(bindingsPath)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &bindings); err != nil {
			return nil, fmt.Errorf("read Claude Channel bindings: %w", err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("open Claude Channel bindings: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, fmt.Errorf("create Claude Channel socket directory: %w", err)
	}
	dir, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("open Claude Channel socket directory: %w", err)
	}
	if dir.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("Claude Channel socket directory must be private (0700)")
	}
	if err := removeStaleSocket(path); err != nil {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("listen on Claude Channel socket: %w", err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("restrict Claude Channel socket: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &Broker{
		ctx: ctx, cancel: cancel, listener: listener, bindingsPath: bindingsPath,
		platforms: platforms, allowFrom: allowFrom,
		peers: make(map[string]*peer), bindings: bindings, sinks: make(map[string]sink),
	}
	go b.accept()
	return b, nil
}

// removeStaleSocket deletes a socket left behind by a crashed broker, but
// refuses to replace one that still accepts connections.
func removeStaleSocket(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect Claude Channel socket: %w", err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("Claude Channel socket path exists and is not a socket")
	}
	if conn, err := net.DialTimeout("unix", path, time.Second); err == nil {
		_ = conn.Close()
		return fmt.Errorf("Claude Channel socket is already in use by another process")
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove stale Claude Channel socket: %w", err)
	}
	return nil
}

func (b *Broker) Close() {
	b.cancel()
	_ = b.listener.Close()
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, peer := range b.peers {
		_ = peer.conn.Close()
	}
}

// Route gives a bound chat to its Claude session: the chat has one agent, and
// it is Claude. Commands, approvals and card actions stay with the engine.
func (b *Broker) Route(msg *core.Message, content string) (bool, error) {
	text := strings.TrimSpace(content)
	if msg.IsPermissionResponse || msg.IsCardAction || strings.HasPrefix(text, "!") || strings.HasPrefix(text, "/") {
		return false, nil
	}
	b.mu.Lock()
	var target *peer
	sessionID := ""
	for _, binding := range b.bindings {
		if msg.SessionKey == binding.Chat || strings.HasPrefix(msg.SessionKey, binding.Chat+":") {
			sessionID = binding.SessionID
			target = b.peers[sessionID]
			break
		}
	}
	b.mu.Unlock()
	if sessionID == "" {
		return false, nil
	}
	if msg.UserID != b.allowFrom {
		slog.Warn("Claude Channel ignored a message from another chat member", "user", msg.UserID)
		return true, nil
	}
	if len(msg.Images) > 0 || len(msg.Files) > 0 || msg.Audio != nil || msg.Location != nil {
		return true, core.ErrInboundRouteTextOnly
	}
	if strings.TrimSpace(msg.ExtraContent) != "" {
		text = strings.TrimSpace(msg.ExtraContent + "\n" + text)
	}
	if text == "" {
		return true, nil
	}
	if target == nil {
		return true, &core.InboundRouteOfflineError{ResumeCommand: "claude-connect --resume " + sessionID}
	}
	return true, target.send(text)
}

func (b *Broker) accept() {
	for {
		conn, err := b.listener.AcceptUnix()
		if err != nil {
			return
		}
		go b.handle(conn)
	}
}

func (b *Broker) handle(conn *net.UnixConn) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	decoder := json.NewDecoder(io.LimitReader(conn, 256<<10))
	var request packet
	if err := decoder.Decode(&request); err != nil {
		return
	}
	if request.Action == "register" {
		b.register(conn, decoder, request)
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	reply := packet{Action: "ok"}
	switch request.Action {
	case "list":
		b.mu.Lock()
		for id := range b.peers {
			reply.Sessions = append(reply.Sessions, id)
		}
		b.mu.Unlock()
		slices.Sort(reply.Sessions)
	case "event":
		b.mirror(request)
	case "attach", "detach", "status":
		reply = b.control(request)
	default:
		reply = packet{Action: "error", Error: "unknown Claude Channel request"}
	}
	if err := json.NewEncoder(conn).Encode(reply); err != nil && request.Action != "event" {
		slog.Debug("Claude Channel control reply failed", "error", err)
	}
}

func validID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

func (b *Broker) register(conn *net.UnixConn, decoder *json.Decoder, request packet) {
	id := request.SessionID
	if !validID(id) {
		_ = json.NewEncoder(conn).Encode(packet{Action: "error", Error: "invalid Claude session ID"})
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	p := &peer{conn: conn}
	p.mu.Lock()
	b.mu.Lock()
	if b.ctx.Err() != nil || b.peers[id] != nil {
		b.mu.Unlock()
		p.mu.Unlock()
		_ = json.NewEncoder(conn).Encode(packet{Action: "error", Error: "Claude session already connected or broker stopping"})
		return
	}
	b.peers[id] = p
	b.mu.Unlock()

	defer func() {
		b.mu.Lock()
		delete(b.peers, id)
		b.mu.Unlock()
	}()
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	err := json.NewEncoder(conn).Encode(packet{Action: "ok"})
	p.mu.Unlock()
	if err != nil {
		return
	}
	var unexpected packet
	_ = decoder.Decode(&unexpected)
}

// control attaches a chat to a Claude session, detaches it, or reports the
// binding selected by request.Chat and/or request.SessionID. The reply
// carries the resulting binding. A session need not be connected to be
// attached; the binding takes effect once it is.
func (b *Broker) control(request packet) packet {
	fail := func(code, message string) packet {
		return packet{Action: "error", Code: code, Error: message}
	}
	chat, id := request.Chat, request.SessionID
	if id != "" && !validID(id) {
		return fail("invalid_argument", "invalid Claude session ID")
	}
	if chat == "" && id == "" || request.Action == "attach" && (chat == "" || id == "") {
		return fail("invalid_argument", "a chat session key and a Claude session ID are required")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	byChat, byID := -1, -1
	for i, existing := range b.bindings {
		if chat != "" && existing.Chat == chat {
			byChat = i
		}
		if id != "" && existing.SessionID == id {
			byID = i
		}
	}
	// Given both, they must name the same binding (or, to attach, none):
	// an existing binding is never replaced or removed through the other key.
	if chat != "" && id != "" && byChat != byID {
		return fail("state_conflict", "the chat or the Claude session is bound elsewhere")
	}
	found := max(byChat, byID)
	switch {
	case request.Action == "attach" && found < 0:
		if _, err := b.platformFor(chat); err != nil {
			return fail("invalid_argument", err.Error())
		}
		if err := b.saveBindings(append(slices.Clone(b.bindings), binding{Chat: chat, SessionID: id})); err != nil {
			return fail("internal", err.Error())
		}
	case request.Action == "detach" && found >= 0:
		id = b.bindings[found].SessionID
		if err := b.saveBindings(slices.Delete(slices.Clone(b.bindings), found, found+1)); err != nil {
			return fail("internal", err.Error())
		}
		// A later attach must not keep mirroring into the old chat.
		if old, ok := b.sinks[id]; ok {
			old.stop()
			delete(b.sinks, id)
		}
		chat = ""
	case found >= 0:
		chat, id = b.bindings[found].Chat, b.bindings[found].SessionID
	case request.Action != "attach":
		chat = ""
	}
	reply := packet{Action: "ok", Chat: chat, Online: b.peers[id] != nil}
	if chat != "" {
		reply.SessionID = id
	}
	return reply
}

// saveBindings persists next and makes it current. The caller holds b.mu.
func (b *Broker) saveBindings(next []binding) error {
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := core.AtomicWriteFile(b.bindingsPath, data, 0600); err != nil {
		return fmt.Errorf("save Claude Channel bindings: %w", err)
	}
	b.bindings = next
	return nil
}

type reconstructingPlatform interface {
	core.Platform
	core.ReplyContextReconstructor
}

func (b *Broker) platformFor(chat string) (reconstructingPlatform, error) {
	name, _, _ := strings.Cut(chat, ":")
	for _, p := range b.platforms {
		if r, ok := p.(reconstructingPlatform); ok && p.Name() == name {
			return r, nil
		}
	}
	return nil, fmt.Errorf("project has no matching platform that can reach the bound chat")
}

func (b *Broker) mirror(event packet) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.peers[event.SessionID] == nil {
		return
	}
	for _, binding := range b.bindings {
		if binding.SessionID != event.SessionID {
			continue
		}
		events := b.sinks[event.SessionID].events
		if events == nil {
			reconstructor, err := b.platformFor(binding.Chat)
			if err != nil {
				slog.Warn("Claude Channel mirror platform unavailable", "error", err)
				return
			}
			replyCtx, err := reconstructor.ReconstructReplyCtx(binding.Chat)
			if err != nil {
				slog.Warn("Claude Channel could not reconstruct bound chat", "error", err)
				return
			}
			events = make(chan packet, 128)
			ctx, stop := context.WithCancel(b.ctx)
			b.sinks[event.SessionID] = sink{events, stop}
			go renderMirror(ctx, reconstructor, replyCtx, events)
		}
		select {
		case events <- event:
		default:
			slog.Warn("Claude Channel mirror queue full", "event", event.Event)
		}
		return
	}
}
