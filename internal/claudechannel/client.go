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
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
)

func request(ctx context.Context, socket string, input packet) (net.Conn, *json.Decoder, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, nil, err
	}
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	if err := json.NewEncoder(conn).Encode(input); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, json.NewDecoder(conn), nil
}

// List returns the IDs of the connected Claude sessions.
func List(socket string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	conn, decoder, err := request(ctx, socket, packet{Action: "list"})
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	var reply packet
	if err := decoder.Decode(&reply); err != nil {
		return nil, err
	}
	if reply.Action != "ok" {
		return nil, fmt.Errorf("Claude Channel: %s", reply.Error)
	}
	return reply.Sessions, nil
}

// Binding is the state reported by Control: the chat session key bound to a
// Claude session, both empty when there is none. Online tells whether the
// session (the bound one, else the one asked about) is connected.
type Binding struct {
	Session        string `json:"session"`
	AgentSessionID string `json:"agent_session_id"`
	Online         bool   `json:"online"`
}

// ControlError is a request the broker refused. Code is invalid_argument,
// state_conflict or internal.
type ControlError struct{ Code, Message string }

func (e *ControlError) Error() string { return e.Message }

// Control runs attach, detach or status on the binding selected by the chat
// session key and/or Claude session ID, and returns the resulting binding.
func Control(socket, action, chat, id string) (Binding, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	conn, decoder, err := request(ctx, socket, packet{Action: action, Chat: chat, SessionID: id})
	if err != nil {
		return Binding{}, err
	}
	defer conn.Close()
	var reply packet
	if err := decoder.Decode(&reply); err != nil {
		return Binding{}, err
	}
	if reply.Action != "ok" {
		return Binding{}, &ControlError{Code: reply.Code, Message: reply.Error}
	}
	return Binding{Session: reply.Chat, AgentSessionID: reply.SessionID, Online: reply.Online}, nil
}

func Hook(socket, id string, input io.Reader) error {
	var event struct {
		Name       string `json:"hook_event_name"`
		SessionID  string `json:"session_id"`
		TurnID     string `json:"turn_id"`
		Delta      string `json:"delta"`
		FinalReply string `json:"last_assistant_message"`
	}
	if err := json.NewDecoder(io.LimitReader(input, 2<<20)).Decode(&event); err != nil {
		return err
	}
	if event.SessionID != id {
		return nil
	}
	text := event.Delta
	if event.Name == "Stop" || event.Name == "StopFailure" {
		text = event.FinalReply
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	conn, _, err := request(ctx, socket, packet{
		Action: "event", SessionID: id, Event: event.Name, TurnID: event.TurnID, Text: text,
	})
	if err != nil {
		return err
	}
	return conn.Close()
}

func MCP(socket, id string, input io.Reader, output io.Writer) error {
	if !validID(id) {
		return fmt.Errorf("invalid Claude session ID")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	encoder := json.NewEncoder(output)
	var writeMu sync.Mutex
	write := func(message map[string]any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		message["jsonrpc"] = "2.0"
		return encoder.Encode(message)
	}
	decoder := json.NewDecoder(input)
	started := false
	for {
		var message struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := decoder.Decode(&message); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if message.Method == "notifications/initialized" && !started {
			started = true
			go receivePrompts(ctx, socket, id, write)
		}
		if message.ID == nil {
			continue
		}
		reply := map[string]any{"id": message.ID}
		switch message.Method {
		case "initialize":
			reply["result"] = map[string]any{
				"protocolVersion": "2025-03-26",
				"serverInfo":      map[string]string{"name": "cc-connect-claude", "version": "1"},
				"capabilities":    map[string]any{"experimental": map[string]any{"claude/channel": map[string]any{}}},
				"instructions":    "Reply normally after a channel message. The bridge mirrors the terminal response.",
			}
		case "ping":
			reply["result"] = map[string]any{}
		default:
			reply["error"] = map[string]any{"code": -32601, "message": "Method not found"}
		}
		if err := write(reply); err != nil {
			return err
		}
	}
}

func receivePrompts(ctx context.Context, socket, id string, emit func(map[string]any) error) {
	for ctx.Err() == nil {
		if err := receiveConnected(ctx, socket, id, emit); err != nil && ctx.Err() == nil {
			slog.Debug("Claude Channel connection interrupted", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func receiveConnected(ctx context.Context, socket, id string, emit func(map[string]any) error) error {
	connectCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	conn, decoder, err := request(connectCtx, socket, packet{Action: "register", SessionID: id})
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	var reply packet
	if err := decoder.Decode(&reply); err != nil {
		return err
	}
	if reply.Action != "ok" {
		return fmt.Errorf("register Claude Channel: %s", reply.Error)
	}
	_ = conn.SetDeadline(time.Time{})
	for {
		var prompt packet
		if err := decoder.Decode(&prompt); err != nil {
			return err
		}
		if prompt.Action == "prompt" {
			err := emit(map[string]any{
				"method": "notifications/claude/channel",
				"params": map[string]any{"content": prompt.Text, "meta": map[string]string{"source": "cc-connect"}},
			})
			if err != nil {
				return err
			}
		}
	}
}

// Launch replaces this process with a Claude session connected to the broker.
// SessionEnv names the environment variable that tells a launched session its
// own ID, so it can attach a chat to itself.
const SessionEnv = "CC_CONNECT_CLAUDE_SESSION_ID"

func Launch(socket, resume string, extraArgs []string) error {
	if runtime.GOOS == "windows" {
		return fmt.Errorf("Claude Channel launch requires a Unix socket and POSIX shell")
	}
	id := uuid.NewString()
	sessionArg := "--session-id"
	if resume != "" {
		if !validID(resume) {
			return fmt.Errorf("invalid Claude session ID for resume")
		}
		id = resume
		sessionArg = "--resume"
	}
	for _, arg := range extraArgs {
		flag, _, _ := strings.Cut(arg, "=")
		switch flag {
		case "--resume", "-r", "--continue", "-c", "--session-id", "--fork-session", "--print", "-p":
			return fmt.Errorf("Claude Channel launch controls session identity and requires interactive mode")
		}
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	const name = "cc-connect-claude"
	mcp, err := json.Marshal(map[string]any{"mcpServers": map[string]any{
		name: map[string]any{"command": executable, "args": []string{"claude-channel", "mcp", socket, id}},
	}})
	if err != nil {
		return err
	}
	quote := func(arg string) string { return "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'" }
	hookCommand := quote(executable) + " claude-channel hook " + quote(socket) + " " + quote(id)
	hooks := make(map[string]any)
	for _, name := range []string{"UserPromptSubmit", "MessageDisplay", "Stop", "StopFailure"} {
		hooks[name] = []any{map[string]any{"hooks": []any{
			map[string]any{"type": "command", "command": hookCommand, "timeout": 1},
		}}}
	}
	settings, err := json.Marshal(map[string]any{"hooks": hooks})
	if err != nil {
		return err
	}
	args := []string{
		sessionArg, id, "--settings", string(settings), "--mcp-config", string(mcp),
		"--dangerously-load-development-channels", "server:" + name,
	}
	claude, err := exec.LookPath("claude")
	if err != nil {
		return fmt.Errorf("find Claude CLI: %w", err)
	}
	// Replace this process so terminal signals such as Ctrl+C reach Claude
	// alone and Claude's exit status becomes the launcher's.
	argv := append([]string{claude}, append(args, extraArgs...)...)
	// Setenv replaces a value inherited from an enclosing launcher session.
	if err := os.Setenv(SessionEnv, id); err != nil {
		return err
	}
	// Claude moves a session to the background by forking it under a new ID,
	// and a background session loads no development channel: it would keep
	// mirroring but never hear the chat. Keep the session in this terminal.
	if err := os.Setenv("CLAUDE_CODE_DISABLE_AGENT_VIEW", "1"); err != nil {
		return err
	}
	if err := syscall.Exec(claude, argv, os.Environ()); err != nil {
		return fmt.Errorf("run Claude Channel session: %w", err)
	}
	return nil
}
