package claudechannel

import (
	"context"
	"errors"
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

func control(t *testing.T, socket, action, chat, id string) Binding {
	t.Helper()
	got, err := Control(socket, action, chat, id)
	if err != nil {
		t.Fatalf("%s %q %q: %v", action, chat, id, err)
	}
	return got
}

func refused(t *testing.T, socket, action, chat, id, code string) {
	t.Helper()
	_, err := Control(socket, action, chat, id)
	var refusal *ControlError
	if !errors.As(err, &refusal) || refusal.Code != code {
		t.Fatalf("%s %q %q: %v, want %s", action, chat, id, err, code)
	}
}

func TestBrokerBindsAttachedChatsToClaudeSessions(t *testing.T) {
	socket := shortSocket(t)
	platform := testPlatform{deliveries: make(chan testDelivery, 4)}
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
	chats := map[string]string{first: "chat:1", second: "chat:2"}
	// An unattached session stays usable but is neither routed nor mirrored.
	if got := control(t, socket, "status", "", first); got != (Binding{Online: true}) {
		t.Fatalf("unattached session status = %+v", got)
	}
	if handled, err := broker.Route(&core.Message{SessionKey: "chat:1:owner", UserID: "owner"}, "plain"); err != nil || handled {
		t.Fatalf("unattached chat changed project delivery: %t, %v", handled, err)
	}
	for id, chat := range chats {
		want := Binding{Session: chat, AgentSessionID: id, Online: true}
		if got := control(t, socket, "attach", chat, id); got != want {
			t.Fatalf("attach = %+v, want %+v", got, want)
		}
		// Attaching again is a no-op that reports the same binding.
		if got := control(t, socket, "attach", chat, id); got != want {
			t.Fatalf("repeated attach = %+v, want %+v", got, want)
		}
		if got := control(t, socket, "status", chat, ""); got != want {
			t.Fatalf("status = %+v, want %+v", got, want)
		}
	}
	// Neither side of an existing binding is replaced.
	refused(t, socket, "attach", chats[first], second, "state_conflict")
	refused(t, socket, "attach", chats[first], uuid.NewString(), "state_conflict")
	refused(t, socket, "attach", "chat:3", first, "state_conflict")
	refused(t, socket, "detach", chats[first], second, "state_conflict")
	refused(t, socket, "attach", "elsewhere:1", uuid.NewString(), "invalid_argument")
	refused(t, socket, "attach", "chat:3", "not-a-session", "invalid_argument")
	refused(t, socket, "status", "", "", "invalid_argument")
	relay := func(b *Broker, id, user, text string) {
		t.Helper()
		// Platforms scope group session keys by participant.
		msg := &core.Message{SessionKey: chats[id] + ":" + user, UserID: user}
		if handled, err := b.Route(msg, text); err != nil || !handled {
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

	owner := &core.Message{SessionKey: chats[first] + ":owner", UserID: "owner"}
	if handled, err := broker.Route(owner, "/status"); err != nil || handled {
		t.Fatalf("engine command was intercepted: %t, %v", handled, err)
	}
	approval := &core.Message{SessionKey: owner.SessionKey, UserID: "owner", IsPermissionResponse: true}
	if handled, err := broker.Route(approval, "allow"); err != nil || handled {
		t.Fatalf("approval was intercepted: %t, %v", handled, err)
	}
	image := &core.Message{SessionKey: owner.SessionKey, UserID: "owner", Images: []core.ImageAttachment{{}}}
	if _, err := broker.Route(image, ""); !errors.Is(err, core.ErrInboundRouteTextOnly) {
		t.Fatalf("attachment error = %v, want text-only", err)
	}
	if handled, err := broker.Route(&core.Message{SessionKey: "chat:other:owner", UserID: "owner"}, "plain"); err != nil || handled {
		t.Fatalf("unrelated chat changed project delivery: %t, %v", handled, err)
	}

	stopSecond()
	awaitSessions(t, socket, 1)
	var offline *core.InboundRouteOfflineError
	handled, err := broker.Route(&core.Message{SessionKey: chats[second], UserID: "owner"}, "anyone there")
	if !handled || !errors.As(err, &offline) || !strings.HasSuffix(offline.ResumeCommand, "--resume "+second) {
		t.Fatalf("offline session: handled=%t err=%v", handled, err)
	}

	// A chat can be attached before its session connects, and moving a
	// session to another chat moves its mirror too.
	third := uuid.NewString()
	if got := control(t, socket, "attach", "chat:3", third); got != (Binding{Session: "chat:3", AgentSessionID: third}) {
		t.Fatalf("offline attach = %+v", got)
	}
	if got := control(t, socket, "detach", "", first); got != (Binding{Online: true}) {
		t.Fatalf("detach = %+v", got)
	}
	if got := control(t, socket, "detach", "", first); got != (Binding{Online: true}) {
		t.Fatalf("repeated detach = %+v", got)
	}
	if handled, err := broker.Route(owner, "plain"); err != nil || handled {
		t.Fatalf("detached chat still routed to Claude: %t, %v", handled, err)
	}
	control(t, socket, "attach", "chat:4", first)
	stop := fmt.Sprintf(`{"hook_event_name":"Stop","session_id":%q,"last_assistant_message":"moved"}`, first)
	if err := Hook(socket, first, strings.NewReader(stop)); err != nil {
		t.Fatal(err)
	}
	awaitValue(t, platform.deliveries, testDelivery{chat: "chat:4", text: "moved"})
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
