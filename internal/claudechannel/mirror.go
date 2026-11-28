package claudechannel

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type mirrorState struct {
	active   bool
	turnID   string
	closedID string
	text     string
	rendered string
	handle   any
}

func renderMirror(ctx context.Context, p core.Platform, replyCtx any, events <-chan packet) {
	var state mirrorState
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	starter, canStart := p.(core.PreviewStarter)
	updater, canUpdate := p.(core.MessageUpdater)
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if state.active && canStart && canUpdate {
				state.renderPreview(ctx, starter, updater, replyCtx, firstPart(state.text))
			}
		case event := <-events:
			if state.apply(event) {
				state.finish(ctx, p, updater, replyCtx)
			}
		}
	}
}

func (state *mirrorState) apply(event packet) bool {
	switch event.Event {
	case "UserPromptSubmit":
		*state = mirrorState{active: true, closedID: state.closedID}
	case "MessageDisplay":
		if state.active && (event.TurnID == "" || event.TurnID != state.closedID) {
			state.turnID = event.TurnID
			state.text += event.Text
		}
	case "Stop", "StopFailure":
		if !state.active {
			*state = mirrorState{closedID: state.closedID}
		}
		if event.Text != "" {
			state.text = event.Text
		}
		state.active = false
		if state.turnID != "" {
			state.closedID = state.turnID
		}
		return true
	}
	return false
}

func firstPart(text string) string {
	parts := core.SplitMessageCodeFenceAware(strings.TrimSpace(text), 1800)
	if len(parts) == 0 {
		return ""
	}
	return parts[0]
}

func (state *mirrorState) renderPreview(ctx context.Context, starter core.PreviewStarter, updater core.MessageUpdater, replyCtx any, text string) {
	if text == "" || text == state.rendered || ctx.Err() != nil {
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var err error
	if state.handle == nil {
		state.handle, err = starter.SendPreviewStart(sendCtx, replyCtx, text)
	} else {
		err = updater.UpdateMessage(sendCtx, state.handle, text)
	}
	if err != nil {
		slog.Warn("Claude Channel preview failed", "error", err)
		return
	}
	state.rendered = text
}

func (state *mirrorState) finish(ctx context.Context, p core.Platform, updater core.MessageUpdater, replyCtx any) {
	text := strings.TrimSpace(state.text)
	if text == "" || ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	parts := core.SplitMessageCodeFenceAware(text, 1800)
	if state.handle != nil && len(parts) > 0 {
		if parts[0] == state.rendered {
			parts = parts[1:]
		} else if err := updater.UpdateMessage(ctx, state.handle, parts[0]); err == nil {
			parts = parts[1:]
		} else {
			slog.Warn("Claude Channel final preview edit failed", "error", err)
		}
	}
	for _, part := range parts {
		if err := p.Send(ctx, replyCtx, part); err != nil {
			slog.Warn("Claude Channel final delivery failed", "error", err)
			return
		}
	}
}
