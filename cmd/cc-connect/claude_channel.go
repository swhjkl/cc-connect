package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/chenhg5/cc-connect/internal/claudechannel"
)

const claudeChannelUsage = `Usage:
  cc-connect claude-channel launch SOCKET [--resume SESSION_ID] [-- CLAUDE_ARGS...]
  cc-connect claude-channel list SOCKET
  cc-connect claude-channel bind SOCKET PROJECT CHAT_SESSION_KEY CLAUDE_SESSION_ID
  cc-connect claude-channel unbind SOCKET PROJECT CHAT_SESSION_KEY`

func runClaudeChannel(args []string) error {
	if len(args) < 2 {
		return errors.New(claudeChannelUsage)
	}
	action, socket, args := args[0], args[1], args[2:]
	if !filepath.IsAbs(socket) {
		return fmt.Errorf("Claude Channel socket path must be absolute")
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
	case "mcp":
		if len(args) == 1 {
			return claudechannel.MCP(socket, args[0], os.Stdin, os.Stdout)
		}
	case "hook":
		if len(args) == 1 {
			if err := claudechannel.Hook(socket, args[0], os.Stdin); err != nil {
				slog.Debug("Claude Channel hook not relayed", "error", err)
			}
			return nil
		}
	case "list":
		if len(args) == 0 {
			sessions, err := claudechannel.Control(socket, action, "", "", "")
			for _, id := range sessions {
				fmt.Println(id)
			}
			return err
		}
	case "bind":
		if len(args) == 3 {
			_, err := claudechannel.Control(socket, action, args[0], args[1], args[2])
			return err
		}
	case "unbind":
		if len(args) == 2 {
			_, err := claudechannel.Control(socket, action, args[0], args[1], "")
			return err
		}
	}
	return errors.New(claudeChannelUsage)
}
