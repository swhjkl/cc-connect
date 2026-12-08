package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/config"
	"github.com/chenhg5/cc-connect/core"
	"github.com/chenhg5/cc-connect/internal/claudechannel"
)

type setupChatPlatform struct{}

func (setupChatPlatform) Name() string                                { return "setupchat" }
func (setupChatPlatform) Start(core.MessageHandler) error             { return nil }
func (setupChatPlatform) Stop() error                                 { return nil }
func (setupChatPlatform) Reply(context.Context, any, string) error    { return nil }
func (setupChatPlatform) Send(context.Context, any, string) error     { return nil }
func (setupChatPlatform) ReconstructReplyCtx(key string) (any, error) { return key, nil }

func TestSetupClaudeChannelSavesConfigAndInstallsLauncher(t *testing.T) {
	core.RegisterPlatform("setupchat", func(map[string]any) (core.Platform, error) {
		return setupChatPlatform{}, nil
	})
	// t.TempDir is too long for a Unix socket path on macOS.
	dir, err := os.MkdirTemp("", "ccs-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	configPath := filepath.Join(dir, "config.toml")
	raw := `data_dir = "` + dir + `"

[[projects]]
name = "demo"

[projects.agent]
type = "codex"

[[projects.platforms]]
type = "setupchat"

[projects.platforms.options]
allow_from = "ou_owner"
group_reply_all = true
`
	if err := os.WriteFile(configPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	old := config.ConfigPath
	t.Cleanup(func() { config.ConfigPath = old })
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(dir, "bin")
	var out bytes.Buffer
	// An empty answer accepts the only allowed account.
	if err := setupClaudeChannel(cfg, configPath, binDir, strings.NewReader("\n"), &out); err != nil {
		t.Fatalf("setup: %v\n%s", err, out.String())
	}
	saved, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	want := config.ClaudeChannelConfig{
		Socket: filepath.Join(dir, "claude-channel", "claude.sock"), Project: "demo", AllowFrom: "ou_owner",
	}
	if saved.ClaudeChannel != want {
		t.Fatalf("saved %+v, want %+v", saved.ClaudeChannel, want)
	}
	launcher := filepath.Join(binDir, "claude-connect")
	script, err := os.ReadFile(launcher)
	if err != nil || !strings.Contains(string(script), "exec cc-connect claude-channel launch --config '"+configPath+"' \"$@\"") {
		t.Fatalf("launcher = %q, %v", script, err)
	}
	if info, _ := os.Stat(launcher); info.Mode().Perm()&0o100 == 0 {
		t.Fatal("launcher is not executable")
	}

	// A launcher the user already has is never overwritten.
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\necho mine\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := setupClaudeChannel(saved, configPath, binDir, strings.NewReader("\n"), &out); err != nil {
		t.Fatal(err)
	}
	if kept, _ := os.ReadFile(launcher); !strings.Contains(string(kept), "echo mine") || !strings.Contains(out.String(), "Kept the existing") {
		t.Fatalf("existing launcher was replaced or not reported:\n%s", out.String())
	}
}

func TestControlClaudeChannelPrintsVerifiableJSON(t *testing.T) {
	dir, err := os.MkdirTemp("", "ccc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	run := func(action string, args ...string) (int, string) {
		var out bytes.Buffer
		return controlClaudeChannel(socket, action, args, &out), out.String()
	}
	if code, out := run("status", "--session", "setupchat:1"); code != 5 || !strings.Contains(out, `"code":"unavailable"`) {
		t.Fatalf("without a service: exit %d, %s", code, out)
	}
	broker, err := claudechannel.Listen(socket, []core.Platform{setupChatPlatform{}}, "ou_owner")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(broker.Close)
	const first, second = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	bound := `{"data":{"session":"setupchat:1","agent_session_id":"` + first + `","online":false},"ok":true,"schema_version":1}` + "\n"
	if code, out := run("attach", "--session", "setupchat:1", "--agent-session-id", first); code != 0 || out != bound {
		t.Fatalf("attach: exit %d, %s", code, out)
	}
	if code, out := run("status", "--agent-session-id", first); code != 0 || out != bound {
		t.Fatalf("status: exit %d, %s", code, out)
	}
	if code, out := run("attach", "--session", "setupchat:1", "--agent-session-id", second); code != 4 || !strings.Contains(out, `"code":"state_conflict"`) {
		t.Fatalf("conflicting attach: exit %d, %s", code, out)
	}
	if code, out := run("attach", "--session", "setupchat:1"); code != 2 || !strings.Contains(out, `"code":"invalid_argument"`) {
		t.Fatalf("incomplete attach: exit %d, %s", code, out)
	}
	if code, out := run("detach", "--bogus", "x"); code != 2 || !strings.Contains(out, `"ok":false`) {
		t.Fatalf("unknown flag: exit %d, %s", code, out)
	}
	if code, out := run("detach", "--session", "setupchat:1"); code != 0 || !strings.Contains(out, `"session":""`) {
		t.Fatalf("detach: exit %d, %s", code, out)
	}
}
