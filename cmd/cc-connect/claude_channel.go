package main

import (
	"bufio"
	"encoding/json"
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

	"github.com/chenhg5/cc-connect/config"
	"github.com/chenhg5/cc-connect/core"
	"github.com/chenhg5/cc-connect/internal/claudechannel"
)

const claudeChannelUsage = `Usage:
  cc-connect claude-channel setup [--config PATH]
  cc-connect claude-channel launch [--config PATH] [--resume SESSION_ID] [-- CLAUDE_ARGS...]
  cc-connect claude-channel list [--config PATH]
  cc-connect claude-channel attach [--config PATH] --session <platform:chat> --agent-session-id <claude-session-id>
  cc-connect claude-channel detach [--config PATH] [--session <platform:chat>] [--agent-session-id <claude-session-id>]
  cc-connect claude-channel status [--config PATH] [--session <platform:chat>] [--agent-session-id <claude-session-id>]

attach, detach and status print one JSON object. attach binds an existing chat
to a Claude session and refuses to replace a binding of either. detach and
status need at least one selector; given both, they must name the same binding.`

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
	case "attach", "detach", "status":
		if code := controlClaudeChannel(socket, action, args, os.Stdout); code != 0 {
			os.Exit(code)
		}
		return nil
	}
	return errors.New(claudeChannelUsage)
}

// controlClaudeChannel runs attach, detach or status against the running
// service and prints the lifecycle-style JSON envelope scripts verify. Its
// exit codes match `cc-connect sessions attach`.
func controlClaudeChannel(socket, action string, args []string, stdout io.Writer) int {
	var chat, id string
	fail := func(exit int, code, message string) int {
		_ = json.NewEncoder(stdout).Encode(map[string]any{
			"schema_version": 1, "ok": false, "error": map[string]string{"code": code, "message": message},
		})
		return exit
	}
	for ; len(args) >= 2; args = args[2:] {
		switch args[0] {
		case "--session":
			chat = args[1]
		case "--agent-session-id":
			id = args[1]
		default:
			return fail(2, "invalid_argument", "unknown argument "+args[0])
		}
	}
	if len(args) != 0 {
		return fail(2, "invalid_argument", args[0]+" requires a value")
	}
	binding, err := claudechannel.Control(socket, action, chat, id)
	var refused *claudechannel.ControlError
	switch {
	case errors.As(err, &refused) && refused.Code == "invalid_argument":
		return fail(2, refused.Code, refused.Message)
	case errors.As(err, &refused) && refused.Code == "state_conflict":
		return fail(4, refused.Code, refused.Message)
	case errors.As(err, &refused):
		return fail(1, refused.Code, refused.Message)
	case err != nil:
		return fail(5, "unavailable", "Claude Channel is not running: "+err.Error())
	}
	_ = json.NewEncoder(stdout).Encode(map[string]any{"schema_version": 1, "ok": true, "data": binding})
	return 0
}

type claudeChannelHost struct {
	project string
	kind    string
	options map[string]any
}

// setupClaudeChannel picks the project and the account allowed to prompt
// Claude, saves [claude_channel] and installs the claude-connect launcher
// into binDir. Chats are created elsewhere and bound with attach.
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
			if _, ok := p.(core.ReplyContextReconstructor); ok {
				hosts = append(hosts, claudeChannelHost{proj.Name, pc.Type, pc.Options})
			}
		}
	}
	if len(hosts) == 0 {
		return fmt.Errorf("no project has a platform that can mirror into an attached chat")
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
	allowFrom := cfg.ClaudeChannel.AllowFrom
	if allowed, _ := host.options["allow_from"].(string); allowFrom == "" && allowed != "*" && allowed != "" && !strings.Contains(allowed, ",") {
		allowFrom = strings.TrimSpace(allowed)
	}
	prompt := "Account allowed to prompt Claude (send /whoami to the bot to see your ID): "
	if allowFrom != "" {
		prompt = fmt.Sprintf("Account allowed to prompt Claude [%s]: ", allowFrom)
	}
	if answer := ask(prompt); answer != "" {
		allowFrom = answer
	}
	if allowFrom == "" {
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

	config.ConfigPath = configPath
	err := config.SaveClaudeChannel(config.ClaudeChannelConfig{Socket: socket, Project: host.project, AllowFrom: allowFrom})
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
	fmt.Fprintln(out, "A session is mirrored once a chat is attached to it: cc-connect claude-channel attach --session <platform:chat> --agent-session-id <id>")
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
