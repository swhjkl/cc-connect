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
	Cwd       string   `json:"cwd,omitempty"`
	Event     string   `json:"event,omitempty"`
	TurnID    string   `json:"turn_id,omitempty"`
	Text      string   `json:"text,omitempty"`
	Error     string   `json:"error,omitempty"`
	Sessions  []string `json:"sessions,omitempty"`
}

// binding ties one Claude session to the chat created for it. Chat is a
// chat-level session key; participant- or thread-scoped keys extend it.
type binding struct {
	Chat      string `json:"chat"`
	SessionID string `json:"session_id"`
}

type peer struct {
	conn net.Conn
	cwd  string
	mu   sync.Mutex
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
	invite       string

	mu       sync.Mutex
	peers    map[string]*peer
	bindings []binding
	creating map[string]bool // sessions whose chat is being created
	sinks    map[string]chan packet
}

// Listen serves Claude sessions on a private Unix socket. Each new session
// gets its own chat on one of platforms, with invite as its member.
func Listen(path string, platforms []core.Platform, invite string) (*Broker, error) {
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
		platforms: platforms, invite: invite,
		peers: make(map[string]*peer), bindings: bindings, sinks: make(map[string]chan packet),
		creating: make(map[string]bool),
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

// Route takes over a session's chat. Commands remain available to the project
// engine; /codex <prompt> explicitly sends text to its configured agent.
func (b *Broker) Route(msg *core.Message, content string) (string, bool, error) {
	text := strings.TrimSpace(content)
	command, commandArgs, _ := strings.Cut(text, " ")
	if msg.IsPermissionResponse || msg.IsCardAction || strings.HasPrefix(text, "!") ||
		(strings.HasPrefix(text, "/") && command != "/codex") {
		return content, false, nil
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
		return content, false, nil
	}
	if command == "/codex" {
		return strings.TrimSpace(commandArgs), commandArgs == "", nil
	}
	if msg.UserID != b.invite {
		slog.Warn("Claude Channel ignored a message from another chat member", "user", msg.UserID)
		return "", true, nil
	}
	if len(msg.Images) > 0 || len(msg.Files) > 0 || msg.Audio != nil || msg.Location != nil {
		return "", true, core.ErrInboundRouteTextOnly
	}
	if strings.TrimSpace(msg.ExtraContent) != "" {
		text = strings.TrimSpace(msg.ExtraContent + "\n" + text)
	}
	if text == "" {
		return "", true, nil
	}
	if target == nil {
		return "", true, &core.InboundRouteOfflineError{ResumeCommand: "claude-connect --resume " + sessionID}
	}
	return "", true, target.send(text)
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
		// The chat appears with the session's first prompt, so a Claude that
		// is opened and closed unused leaves nothing behind.
		if request.Event == "UserPromptSubmit" {
			if err := b.ensureChat(request.SessionID); err != nil {
				slog.Error("Claude Channel could not create a chat for the session", "session", request.SessionID, "error", err)
			}
		}
		b.mirror(request)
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
	p := &peer{conn: conn, cwd: request.Cwd}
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

// ensureChat creates and binds a chat for a connected session that has none.
// Resumed sessions keep the chat already saved for their ID.
func (b *Broker) ensureChat(id string) error {
	b.mu.Lock()
	p := b.peers[id]
	bound := slices.ContainsFunc(b.bindings, func(existing binding) bool { return existing.SessionID == id })
	if p == nil || bound || b.creating[id] {
		b.mu.Unlock()
		return nil
	}
	b.creating[id] = true
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.creating, id)
		b.mu.Unlock()
	}()
	cwd := p.cwd
	var creator core.ChatCreator
	for _, p := range b.platforms {
		if c, ok := p.(interface {
			core.ChatCreator
			core.ReplyContextReconstructor
		}); ok {
			creator = c
			break
		}
	}
	if creator == nil {
		return fmt.Errorf("project has no platform that can create chats")
	}
	ctx, cancel := context.WithTimeout(b.ctx, 15*time.Second)
	defer cancel()
	chat, err := creator.CreateChat(ctx, filepath.Base(cwd)+" · "+id[:8], []string{b.invite})
	if err != nil {
		return err
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	next := append(slices.Clone(b.bindings), binding{Chat: chat, SessionID: id})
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
		events := b.sinks[event.SessionID]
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
			b.sinks[event.SessionID] = events
			go renderMirror(b.ctx, reconstructor, replyCtx, events)
		}
		select {
		case events <- event:
		default:
			slog.Warn("Claude Channel mirror queue full", "event", event.Event)
		}
		return
	}
}
