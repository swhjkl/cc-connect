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
	Project   string   `json:"project,omitempty"`
	Chat      string   `json:"chat,omitempty"`
	Event     string   `json:"event,omitempty"`
	TurnID    string   `json:"turn_id,omitempty"`
	Text      string   `json:"text,omitempty"`
	Error     string   `json:"error,omitempty"`
	Sessions  []string `json:"sessions,omitempty"`
}

type binding struct {
	Project   string `json:"project"`
	Chat      string `json:"chat"`
	SessionID string `json:"session_id"`
}

type peer struct {
	conn net.Conn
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

type sink struct {
	cancel context.CancelFunc
	events chan packet
}

type Broker struct {
	ctx          context.Context
	cancel       context.CancelFunc
	listener     *net.UnixListener
	bindingsPath string

	mu        sync.Mutex
	peers     map[string]*peer
	platforms map[string]map[string]core.Platform
	bindings  []binding
	sinks     map[string]*sink
}

func Listen(path string) (*Broker, error) {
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
		peers: make(map[string]*peer), platforms: make(map[string]map[string]core.Platform),
		bindings: bindings, sinks: make(map[string]*sink),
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

func (b *Broker) AddProject(name string, platforms []core.Platform) {
	b.mu.Lock()
	defer b.mu.Unlock()
	projectPlatforms := make(map[string]core.Platform)
	for _, p := range platforms {
		projectPlatforms[p.Name()] = p
	}
	b.platforms[name] = projectPlatforms
}

// Route takes over a bound chat. Commands remain available to the project
// engine; /codex <prompt> explicitly sends text to its configured agent.
func (b *Broker) Route(project string, msg *core.Message, content string) (string, bool, error) {
	text := strings.TrimSpace(content)
	command, commandArgs, _ := strings.Cut(text, " ")
	if msg.IsPermissionResponse || msg.IsCardAction || strings.HasPrefix(text, "!") ||
		(strings.HasPrefix(text, "/") && command != "/codex") {
		return content, false, nil
	}
	b.mu.Lock()
	var target *peer
	bound := false
	for _, binding := range b.bindings {
		if binding.Project == project && binding.Chat == msg.SessionKey {
			bound = true
			target = b.peers[binding.SessionID]
			break
		}
	}
	b.mu.Unlock()
	if !bound {
		return content, false, nil
	}
	if command == "/codex" {
		return strings.TrimSpace(commandArgs), commandArgs == "", nil
	}
	if len(msg.Images) > 0 || len(msg.Files) > 0 || msg.Audio != nil || msg.Location != nil {
		return "", true, fmt.Errorf("Claude Channel accepts text only")
	}
	if strings.TrimSpace(msg.ExtraContent) != "" {
		text = strings.TrimSpace(msg.ExtraContent + "\n" + text)
	}
	if text == "" {
		return "", true, nil
	}
	if target == nil {
		return "", true, fmt.Errorf("bound Claude session is offline")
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
		b.register(conn, decoder, request.SessionID)
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	reply := packet{Action: "ok"}
	switch request.Action {
	case "bind", "unbind":
		if err := b.changeBinding(request); err != nil {
			reply = packet{Action: "error", Error: err.Error()}
		}
	case "list":
		b.mu.Lock()
		for id := range b.peers {
			reply.Sessions = append(reply.Sessions, id)
		}
		b.mu.Unlock()
		slices.Sort(reply.Sessions)
	case "event":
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

func (b *Broker) register(conn *net.UnixConn, decoder *json.Decoder, id string) {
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

func (b *Broker) changeBinding(request packet) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	next := slices.DeleteFunc(slices.Clone(b.bindings), func(existing binding) bool {
		return existing.Project == request.Project && existing.Chat == request.Chat
	})
	if request.Action == "bind" {
		if b.peers[request.SessionID] == nil {
			return fmt.Errorf("Claude session is not connected")
		}
		if _, err := b.platformFor(request.Project, request.Chat); err != nil {
			return err
		}
		for _, existing := range next {
			if existing.SessionID == request.SessionID {
				return fmt.Errorf("Claude session is already bound to a different chat")
			}
		}
		next = append(next, binding{Project: request.Project, Chat: request.Chat, SessionID: request.SessionID})
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := core.AtomicWriteFile(b.bindingsPath, data, 0600); err != nil {
		return fmt.Errorf("save Claude Channel bindings: %w", err)
	}
	for _, old := range b.bindings {
		if old.Project == request.Project && old.Chat == request.Chat {
			if s := b.sinks[old.SessionID]; s != nil {
				s.cancel()
				delete(b.sinks, old.SessionID)
			}
		}
	}
	b.bindings = next
	return nil
}

type reconstructingPlatform interface {
	core.Platform
	core.ReplyContextReconstructor
}

func (b *Broker) platformFor(project, chat string) (reconstructingPlatform, error) {
	name, session, ok := strings.Cut(chat, ":")
	if !ok || session == "" {
		return nil, fmt.Errorf("use a complete platform session key")
	}
	p, ok := b.platforms[project][name].(reconstructingPlatform)
	if !ok {
		return nil, fmt.Errorf("project has no matching platform that can reach the bound chat")
	}
	return p, nil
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
		s := b.sinks[event.SessionID]
		if s == nil {
			reconstructor, err := b.platformFor(binding.Project, binding.Chat)
			if err != nil {
				slog.Warn("Claude Channel mirror platform unavailable", "error", err)
				return
			}
			replyCtx, err := reconstructor.ReconstructReplyCtx(binding.Chat)
			if err != nil {
				slog.Warn("Claude Channel could not reconstruct bound chat", "error", err)
				return
			}
			ctx, cancel := context.WithCancel(b.ctx)
			s = &sink{cancel: cancel, events: make(chan packet, 128)}
			b.sinks[event.SessionID] = s
			go renderMirror(ctx, reconstructor, replyCtx, s.events)
		}
		select {
		case s.events <- event:
		default:
			slog.Warn("Claude Channel mirror queue full", "event", event.Event)
		}
		return
	}
}
