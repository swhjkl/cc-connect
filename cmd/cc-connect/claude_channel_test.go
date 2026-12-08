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
)

type setupChatPlatform struct{ members *[]string }

func (setupChatPlatform) Name() string                                { return "setupchat" }
func (setupChatPlatform) Start(core.MessageHandler) error             { return nil }
func (setupChatPlatform) Stop() error                                 { return nil }
func (setupChatPlatform) Reply(context.Context, any, string) error    { return nil }
func (setupChatPlatform) Send(context.Context, any, string) error     { return nil }
func (setupChatPlatform) ReconstructReplyCtx(key string) (any, error) { return key, nil }
func (p setupChatPlatform) CreateChat(_ context.Context, _ string, members []string) (string, error) {
	*p.members = members
	return "setupchat:1", nil
}

func TestSetupClaudeChannelSavesConfigAndInstallsLauncher(t *testing.T) {
	var invited []string
	core.RegisterPlatform("setupchat", func(map[string]any) (core.Platform, error) {
		return setupChatPlatform{members: &invited}, nil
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
	if len(invited) != 1 || invited[0] != "ou_owner" {
		t.Fatalf("setup check invited %v", invited)
	}
	saved, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	want := config.ClaudeChannelConfig{
		Socket: filepath.Join(dir, "claude-channel", "claude.sock"), Project: "demo", Invite: "ou_owner",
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
