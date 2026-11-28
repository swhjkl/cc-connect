package claudechannel

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/google/uuid"
)

type testDelivery struct{ chat, text string }

type testPlatform struct{ deliveries chan testDelivery }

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
		ids, err := Control(socket, "list", "", "", "")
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

func TestBrokerKeepsClaudeSessionsIsolatedAcrossRestart(t *testing.T) {
	socket := shortSocket(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	platform := testPlatform{deliveries: make(chan testDelivery, 4)}
	start := func() *Broker {
		t.Helper()
		broker, err := Listen(socket)
		if err != nil {
			t.Fatal(err)
		}
		broker.AddProject("project", []core.Platform{platform})
		t.Cleanup(broker.Close)
		return broker
	}
	broker := start()
	first, second := uuid.NewString(), uuid.NewString()
	firstInbox, secondInbox := make(chan string, 4), make(chan string, 4)
	for id, inbox := range map[string]chan string{first: firstInbox, second: secondInbox} {
		go receivePrompts(ctx, socket, id, func(msg map[string]any) error {
			inbox <- msg["params"].(map[string]any)["content"].(string)
			return nil
		})
	}
	awaitSessions(t, socket, 2)
	const firstChat, secondChat = "chat:111", "chat:222"
	for chat, id := range map[string]string{firstChat: first, secondChat: second} {
		if _, err := Control(socket, "bind", "project", chat, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Control(socket, "bind", "project", "chat:333", first); err == nil {
		t.Fatal("same Claude session was allowed to mirror into two chats")
	}
	relay := func(chat, text string) {
		t.Helper()
		if _, handled, err := broker.Route("project", &core.Message{SessionKey: chat}, text); err != nil || !handled {
			t.Fatalf("native route not handled: %v", err)
		}
	}
	relay(firstChat, "for first")
	relay(secondChat, "for second")
	awaitValue(t, firstInbox, "for first")
	awaitValue(t, secondInbox, "for second")

	for id, output := range map[string]string{first: "first answer", second: "second answer"} {
		prompt := fmt.Sprintf(`{"hook_event_name":"Stop","session_id":%q,"last_assistant_message":%q}`, id, output)
		if err := Hook(socket, id, strings.NewReader(prompt)); err != nil {
			t.Fatal(err)
		}
		chat := firstChat
		if id == second {
			chat = secondChat
		}
		awaitValue(t, platform.deliveries, testDelivery{chat: chat, text: output})
	}

	broker.Close()
	broker = start()
	awaitSessions(t, socket, 2)
	relay(firstChat, "after restart")
	awaitValue(t, firstInbox, "after restart")
	if got, handled, err := broker.Route("project", &core.Message{SessionKey: firstChat}, "/codex keep existing project"); err != nil || handled || got != "keep existing project" {
		t.Fatalf("unexpected existing agent route: %q, %t, %v", got, handled, err)
	}
	if got, handled, err := broker.Route("project", &core.Message{
		SessionKey: firstChat, IsPermissionResponse: true,
	}, "allow"); err != nil || handled || got != "allow" {
		t.Fatalf("existing agent approval could be intercepted: %q, %t, %v", got, handled, err)
	}
	if _, err := Control(socket, "unbind", "project", firstChat, ""); err != nil {
		t.Fatal(err)
	}
	if got, handled, err := broker.Route("project", &core.Message{SessionKey: firstChat}, "unbound"); err != nil || handled || got != "unbound" {
		t.Fatalf("unbound route changed project delivery: %q, %t, %v", got, handled, err)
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
