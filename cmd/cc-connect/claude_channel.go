package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/config"
	"github.com/chenhg5/cc-connect/core"
	"github.com/chenhg5/cc-connect/internal/claudechannel"
)

const claudeChannelUsage = `Usage:
  cc-connect claude-channel setup [--config PATH]
  cc-connect claude-channel launch [--config PATH] [--resume SESSION_ID] [-- CLAUDE_ARGS...]
  cc-connect claude-channel list [--config PATH]`

func runClaudeChannel(args []string) error {
	if len(args) == 0 {
		return errors.New(claudeChannelUsage)
	}
	action, args := args[0], args[1:]
	switch action {
	case "mcp":
		if len(args) == 2 {
			return claudechannel.MCP(args[0], args[1], os.Stdin, os.Stdout)
		}
		return errors.New(claudeChannelUsage)
	case "hook":
		if len(args) == 2 {
			if err := claudechannel.Hook(args[0], args[1], os.Stdin); err != nil {
				slog.Debug("Claude Channel hook not relayed", "error", err)
			}
			return nil
		}
		return errors.New(claudeChannelUsage)
	}

	explicit := ""
	if len(args) >= 2 && args[0] == "--config" {
		explicit, args = args[1], args[2:]
	}
	configPath, err := filepath.Abs(resolveConfigPath(explicit))
	if err != nil {
		return err
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("load config %s: %w", configPath, err)
	}
	if action == "setup" && len(args) == 0 {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		return setupClaudeChannel(cfg, configPath, filepath.Join(home, ".local", "bin"), os.Stdin, os.Stdout)
	}
	socket := cfg.ClaudeChannel.Socket
	if socket == "" {
		return fmt.Errorf("Claude Channel is not configured; run: cc-connect claude-channel setup --config %s", configPath)
	}
	switch action {
	case "launch":
		var resume string
		if len(args) >= 2 && args[0] == "--resume" {
			resume, args = args[1], args[2:]
		}
		if len(args) > 0 {
			if args[0] != "--" {
				return errors.New(claudeChannelUsage)
			}
			args = args[1:]
		}
		return claudechannel.Launch(socket, resume, args)
	case "list":
		if len(args) == 0 {
			sessions, err := claudechannel.List(socket)
			for _, id := range sessions {
				fmt.Println(id)
			}
			return err
		}
	}
	return errors.New(claudeChannelUsage)
}

type claudeChannelHost struct {
	project  string
	kind     string
	options  map[string]any
	platform core.Platform
}

// setupClaudeChannel picks the project and account for Claude chats, verifies
// that the bot can create one, saves [claude_channel] and installs the
// claude-connect launcher into binDir.
func setupClaudeChannel(cfg *config.Config, configPath, binDir string, in io.Reader, out io.Writer) error {
	if runtime.GOOS == "windows" {
		return fmt.Errorf("Claude Channel requires a Unix socket and POSIX shell")
	}
	var hosts []claudeChannelHost
	for _, proj := range cfg.Projects {
		for _, pc := range proj.Platforms {
			opts := map[string]any{"cc_data_dir": cfg.DataDir, "cc_project": proj.Name}
			for k, v := range pc.Options {
				opts[k] = v
			}
			p, err := core.CreatePlatform(pc.Type, opts)
			if err != nil {
				continue
			}
			if _, ok := p.(core.ChatCreator); ok {
				hosts = append(hosts, claudeChannelHost{proj.Name, pc.Type, pc.Options, p})
			}
		}
	}
	if len(hosts) == 0 {
		return fmt.Errorf("no project has a platform that can create chats (Lark or Feishu)")
	}
	reader := bufio.NewReader(in)
	ask := func(prompt string) string {
		fmt.Fprint(out, prompt)
		line, _ := reader.ReadString('\n')
		return strings.TrimSpace(line)
	}

	host := hosts[0]
	if len(hosts) > 1 {
		for i, h := range hosts {
			fmt.Fprintf(out, "  %d) project %s (%s)\n", i+1, h.project, h.kind)
			if h.project == cfg.ClaudeChannel.Project {
				host = h
			}
		}
		if answer := ask(fmt.Sprintf("Project for Claude chats [%s]: ", host.project)); answer != "" {
			n, err := strconv.Atoi(answer)
			if err != nil || n < 1 || n > len(hosts) {
				return fmt.Errorf("choose a number between 1 and %d", len(hosts))
			}
			host = hosts[n-1]
		}
	}
	fmt.Fprintf(out, "Project: %s (%s)\n", host.project, host.kind)

	// Never guess the account: offer a default only when exactly one is known.
	invite := cfg.ClaudeChannel.Invite
	if allowed, _ := host.options["allow_from"].(string); invite == "" && allowed != "*" && allowed != "" && !strings.Contains(allowed, ",") {
		invite = strings.TrimSpace(allowed)
	}
	prompt := "Account to add to each Claude chat (send /whoami to the bot to see your ID): "
	if invite != "" {
		prompt = fmt.Sprintf("Account to add to each Claude chat [%s]: ", invite)
	}
	if answer := ask(prompt); answer != "" {
		invite = answer
	}
	if invite == "" {
		return fmt.Errorf("an account ID is required")
	}

	replyAll, _ := host.options["group_reply_all"].(bool)
	if mention, ok := host.options["require_mention"].(bool); ok && !mention {
		replyAll = true
	}
	if !replyAll {
		fmt.Fprintln(out, "Warning: set group_reply_all = true on this platform, or Claude only sees messages that @mention the bot.")
	}

	socket := cfg.ClaudeChannel.Socket
	if socket == "" {
		dataDir, err := filepath.Abs(cfg.DataDir)
		if err != nil {
			return err
		}
		socket = filepath.Join(dataDir, "claude-channel", "claude.sock")
	}
	if len(socket) >= 104 { // macOS sun_path limit
		return fmt.Errorf("socket path %s is too long for a Unix socket; set a shorter data_dir", socket)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	chat, err := host.platform.(core.ChatCreator).CreateChat(ctx, "CC-Connect setup check", []string{invite})
	if err != nil {
		return fmt.Errorf("the bot could not create a chat; grant it the group-creation permission and check the account ID: %w", err)
	}
	if r, ok := host.platform.(core.ReplyContextReconstructor); ok {
		if replyCtx, err := r.ReconstructReplyCtx(chat); err == nil {
			err = host.platform.Send(ctx, replyCtx, "Setup check passed. Each Claude session will get its own chat like this one. You can leave this chat.")
			if err != nil {
				fmt.Fprintf(out, "Warning: the chat was created but a message could not be sent: %v\n", err)
			}
		}
	}
	fmt.Fprintln(out, "Created a test chat; check that it appeared in your chat list.")
	fmt.Fprintln(out, "The bot also needs the permission to receive all group messages.")

	config.ConfigPath = configPath
	err = config.SaveClaudeChannel(config.ClaudeChannelConfig{Socket: socket, Project: host.project, Invite: invite})
	if err != nil {
		return fmt.Errorf("save config: %w", err)
	}
	fmt.Fprintf(out, "Saved [claude_channel] to %s\n", configPath)

	launcher, installed, err := installClaudeLauncher(binDir, configPath)
	if err != nil {
		return err
	}
	if !installed {
		fmt.Fprintf(out, "Kept the existing %s; it was not written by this setup.\n", launcher)
	} else {
		fmt.Fprintf(out, "Installed %s\n", launcher)
	}
	if !slices.Contains(filepath.SplitList(os.Getenv("PATH")), binDir) {
		fmt.Fprintf(out, "Add %s to your PATH.\n", binDir)
	}
	if _, err := exec.LookPath("cc-connect"); err != nil {
		fmt.Fprintln(out, "Warning: cc-connect is not on your PATH; the launcher needs it.")
	}
	fmt.Fprintln(out, "Restart cc-connect (for example: cc-connect daemon restart), then run claude-connect in any directory.")
	return nil
}

// installClaudeLauncher writes the claude-connect wrapper. It keeps a
// different existing file and reports installed=false.
func installClaudeLauncher(binDir, configPath string) (path string, installed bool, err error) {
	path = filepath.Join(binDir, "claude-connect")
	quoted := "'" + strings.ReplaceAll(configPath, "'", `'"'"'`) + "'"
	script := "#!/bin/sh\nexec cc-connect claude-channel launch --config " + quoted + " \"$@\"\n"
	existing, err := os.ReadFile(path)
	if err == nil {
		return path, string(existing) == script, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return path, false, fmt.Errorf("inspect %s: %w", path, err)
	}
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return path, false, fmt.Errorf("create %s: %w", binDir, err)
	}
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		return path, false, fmt.Errorf("install %s: %w", path, err)
	}
	return path, true, nil
}
