package claudechannel

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/google/uuid"
)

type testDelivery struct{ chat, text string }

type testChat struct {
	key, name string
	members   []string
}

type testPlatform struct {
	deliveries chan testDelivery
	created    chan testChat
	chats      *atomic.Int32
}

func (p testPlatform) CreateChat(_ context.Context, name string, members []string) (string, error) {
	chat := testChat{key: fmt.Sprintf("chat:%d", p.chats.Add(1)), name: name, members: members}
	p.created <- chat
	return chat.key, nil
}

func (testPlatform) Name() string                    { return "chat" }
func (testPlatform) Start(core.MessageHandler) error { return nil }
func (testPlatform) Stop() error                     { return nil }
func (p testPlatform) ReconstructReplyCtx(key string) (any, error) {
	return key, nil
}
func (p testPlatform) Send(ctx context.Context, replyCtx any, text string) error {
	select {
	case p.deliveries <- testDelivery{chat: replyCtx.(string), text: text}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (p testPlatform) Reply(ctx context.Context, replyCtx any, text string) error {
	return p.Send(ctx, replyCtx, text)
}

func shortSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "cc-claude-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "s")
}

func awaitSessions(t *testing.T, socket string, count int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		ids, err := List(socket)
		if err == nil && len(ids) == count {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected %d connected Claude sessions", count)
}

func awaitValue[T comparable](t *testing.T, values <-chan T, want T) {
	t.Helper()
	select {
	case value := <-values:
		if value != want {
			t.Fatalf("received %#v, want %#v", value, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("missing %#v", want)
	}
}

func TestBrokerGivesEachClaudeSessionItsOwnChat(t *testing.T) {
	socket := shortSocket(t)
	platform := testPlatform{deliveries: make(chan testDelivery, 4), created: make(chan testChat, 4), chats: new(atomic.Int32)}
	start := func() *Broker {
		t.Helper()
		broker, err := Listen(socket, []core.Platform{platform}, "owner")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(broker.Close)
		return broker
	}
	broker := start()
	first, second := uuid.NewString(), uuid.NewString()
	firstInbox, secondInbox := make(chan string, 4), make(chan string, 4)
	stopSecond := func() {}
	for id, inbox := range map[string]chan string{first: firstInbox, second: secondInbox} {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		if id == second {
			stopSecond = cancel
		}
		go receivePrompts(ctx, socket, id, func(msg map[string]any) error {
			inbox <- msg["params"].(map[string]any)["content"].(string)
			return nil
		})
	}
	awaitSessions(t, socket, 2)
	if got := platform.chats.Load(); got != 0 {
		t.Fatalf("opening Claude created %d chats before any prompt", got)
	}
	for _, id := range []string{first, second} {
		prompt := fmt.Sprintf(`{"hook_event_name":"UserPromptSubmit","session_id":%q}`, id)
		if err := Hook(socket, id, strings.NewReader(prompt)); err != nil {
			t.Fatal(err)
		}
	}
	chats := make(map[string]string)
	for range 2 {
		select {
		case chat := <-platform.created:
			if len(chat.members) != 1 || chat.members[0] != "owner" {
				t.Fatalf("chat members = %v, want the configured account", chat.members)
			}
			for _, id := range []string{first, second} {
				if strings.HasSuffix(chat.name, id[:8]) {
					chats[id] = chat.key
				}
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing chat after a session's first prompt")
		}
	}
	if len(chats) != 2 {
		t.Fatalf("chat names do not identify sessions: %v", chats)
	}
	relay := func(b *Broker, id, user, text string) {
		t.Helper()
		// Platforms scope group session keys by participant.
		msg := &core.Message{SessionKey: chats[id] + ":" + user, UserID: user}
		if _, handled, err := b.Route(msg, text); err != nil || !handled {
			t.Fatalf("Claude chat not handled: %v", err)
		}
	}
	relay(broker, first, "guest", "from another member")
	relay(broker, first, "owner", "for first")
	relay(broker, second, "owner", "for second")
	awaitValue(t, firstInbox, "for first")
	awaitValue(t, secondInbox, "for second")

	for _, id := range []string{first, second} {
		output := "answer " + id
		prompt := fmt.Sprintf(`{"hook_event_name":"Stop","session_id":%q,"last_assistant_message":%q}`, id, output)
		if err := Hook(socket, id, strings.NewReader(prompt)); err != nil {
			t.Fatal(err)
		}
		awaitValue(t, platform.deliveries, testDelivery{chat: chats[id], text: output})
	}

	broker.Close()
	broker = start()
	awaitSessions(t, socket, 2)
	relay(broker, first, "owner", "after restart")
	awaitValue(t, firstInbox, "after restart")
	if got := platform.chats.Load(); got != 2 {
		t.Fatalf("resumed sessions created chats again: %d", got)
	}

	owner := &core.Message{SessionKey: chats[first] + ":owner", UserID: "owner"}
	if got, handled, err := broker.Route(owner, "/codex keep existing project"); err != nil || handled || got != "keep existing project" {
		t.Fatalf("unexpected existing agent route: %q, %t, %v", got, handled, err)
	}
	approval := &core.Message{SessionKey: owner.SessionKey, UserID: "owner", IsPermissionResponse: true}
	if got, handled, err := broker.Route(approval, "allow"); err != nil || handled || got != "allow" {
		t.Fatalf("existing agent approval could be intercepted: %q, %t, %v", got, handled, err)
	}
	image := &core.Message{SessionKey: owner.SessionKey, UserID: "owner", Images: []core.ImageAttachment{{}}}
	if _, _, err := broker.Route(image, ""); !errors.Is(err, core.ErrInboundRouteTextOnly) {
		t.Fatalf("attachment error = %v, want text-only", err)
	}
	if got, handled, err := broker.Route(&core.Message{SessionKey: "chat:other:owner", UserID: "owner"}, "plain"); err != nil || handled || got != "plain" {
		t.Fatalf("unrelated chat changed project delivery: %q, %t, %v", got, handled, err)
	}

	stopSecond()
	awaitSessions(t, socket, 1)
	var offline *core.InboundRouteOfflineError
	_, handled, err := broker.Route(&core.Message{SessionKey: chats[second], UserID: "owner"}, "anyone there")
	if !handled || !errors.As(err, &offline) || !strings.HasSuffix(offline.ResumeCommand, "--resume "+second) {
		t.Fatalf("offline session: handled=%t err=%v", handled, err)
	}
}

func TestMirrorUsesStopTextOverLateDisplayBatch(t *testing.T) {
	var state mirrorState
	state.apply(packet{Event: "UserPromptSubmit"})
	state.apply(packet{Event: "MessageDisplay", TurnID: "first", Text: "first "})
	if !state.apply(packet{Event: "Stop", Text: "first final"}) {
		t.Fatal("expected a completed mirror")
	}
	state.apply(packet{Event: "MessageDisplay", TurnID: "first", Text: "final"})
	if state.text != "first final" {
		t.Fatalf("late batch changed final text: %q", state.text)
	}
	state.apply(packet{Event: "UserPromptSubmit"})
	state.apply(packet{Event: "MessageDisplay", TurnID: "first", Text: "late"})
	state.apply(packet{Event: "MessageDisplay", TurnID: "second", Text: "next"})
	if state.text != "next" {
		t.Fatalf("new turn included stale text: %q", state.text)
	}
}
