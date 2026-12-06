package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type closeoutAgentSession struct {
	id         string
	closeCalls int
}

type blockingListAgent struct {
	called  chan struct{}
	release chan struct{}
}

type delayedLifecycleMirrorAgent struct {
	*interactiveQuestionMirrorAgent
	openStarted chan struct{}
	allowOpen   chan struct{}
	openOnce    sync.Once
	listed      []AgentSessionInfo
}

type exactLifecycleMirrorAgent struct {
	*blockingReconcileQuestionAgent
	resolveStarted chan string
	allowResolve   chan struct{}
}

func (a *exactLifecycleMirrorAgent) ResolveSession(ctx context.Context, id string) (*AgentSessionInfo, error) {
	a.resolveStarted <- id
	select {
	case <-a.allowResolve:
		return &AgentSessionInfo{ID: id, Summary: "new task"}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (*exactLifecycleMirrorAgent) ListSessions(context.Context) ([]AgentSessionInfo, error) {
	return nil, errors.New("exact attach must not list sessions")
}

func (a *delayedLifecycleMirrorAgent) OpenConversationObserver(ctx context.Context, sessionID string) (ConversationObserver, error) {
	a.openOnce.Do(func() { close(a.openStarted) })
	select {
	case <-a.allowOpen:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return a.interactiveQuestionMirrorAgent.OpenConversationObserver(ctx, sessionID)
}

func (a *delayedLifecycleMirrorAgent) ListSessions(context.Context) ([]AgentSessionInfo, error) {
	return append([]AgentSessionInfo(nil), a.listed...), nil
}

func (a *blockingListAgent) Name() string { return "stub" }
func (a *blockingListAgent) StartSession(context.Context, string) (AgentSession, error) {
	return &closeoutAgentSession{id: "thread-new"}, nil
}
func (a *blockingListAgent) ListSessions(context.Context) ([]AgentSessionInfo, error) {
	close(a.called)
	<-a.release
	return []AgentSessionInfo{{ID: "thread-new", Summary: "new"}}, nil
}
func (a *blockingListAgent) Stop() error { return nil }

func (s *closeoutAgentSession) Send(string, string, []ImageAttachment, []FileAttachment) error {
	return nil
}
func (s *closeoutAgentSession) RespondPermission(string, PermissionResult) error { return nil }
func (s *closeoutAgentSession) Events() <-chan Event                             { return make(chan Event) }
func (s *closeoutAgentSession) CurrentSessionID() string                         { return s.id }
func (s *closeoutAgentSession) Alive() bool                                      { return true }
func (s *closeoutAgentSession) Close() error                                     { s.closeCalls++; return nil }

func setupBusyCloseout(t *testing.T) (*Engine, *APIServer, string, string, *closeoutAgentSession) {
	t.Helper()
	tmp := t.TempDir()
	worktree := filepath.Join(tmp, "worktree")
	if err := os.Mkdir(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	e := NewEngine("project", &stubAgent{}, []Platform{&stubPlatformEngine{n: "feishu"}}, "", LangEnglish)
	e.SetMultiWorkspace(tmp, filepath.Join(tmp, "bindings.json"))
	sessionKey := "feishu:chat:user"
	e.workspaceBindings.Bind("project:project", "feishu:chat", "", worktree)
	ws := e.workspacePool.GetOrCreate(worktree)
	ws.mu.Lock()
	ws.agent = e.agent
	ws.sessions = NewSessionManager("")
	active := ws.sessions.GetOrCreateActive(sessionKey)
	active.SetAgentSessionID("thread-exact", "stub")
	if !active.TryLock() {
		t.Fatal("expected session lock")
	}
	ws.mu.Unlock()
	live := &closeoutAgentSession{id: "thread-exact"}
	e.interactiveStates[worktree+":"+sessionKey] = &interactiveState{agentSession: live, currentSessionKey: sessionKey, workspaceDir: worktree}
	s := &APIServer{mux: http.NewServeMux(), engines: map[string]*Engine{"project": e}}
	s.mux.HandleFunc("/lifecycle/workspace/unbind", s.handleWorkspaceUnbind)
	return e, s, worktree, sessionKey, live
}

func postCloseout(t *testing.T, s *APIServer, body map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, "/lifecycle/workspace/unbind", bytes.NewReader(b))
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, r)
	return w
}

func TestLifecycleWorkspaceUnbind_BusyExactCASPreservesActiveTurn(t *testing.T) {
	e, server, worktree, sessionKey, live := setupBusyCloseout(t)
	w := postCloseout(t, server, map[string]string{"project": "project", "session": sessionKey, "worktree": worktree, "expected_agent_session_id": "thread-exact"})
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var envelope struct {
		SchemaVersion int  `json:"schema_version"`
		OK            bool `json:"ok"`
		Result        struct {
			CloseoutGuard CloseoutGuard `json:"closeout_guard"`
		} `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.SchemaVersion != 1 || !envelope.OK || !envelope.Result.CloseoutGuard.Verified || !envelope.Result.CloseoutGuard.ActiveTurnPreserved {
		t.Fatalf("unexpected response: %s", w.Body.String())
	}
	if live.closeCalls != 0 {
		t.Fatalf("active process was closed %d times", live.closeCalls)
	}
	if e.workspaceBindings.LookupExact("project:project", "feishu:chat") != nil {
		t.Fatal("route was not removed")
	}
	if e.interactiveStates[worktree+":"+sessionKey] == nil {
		t.Fatal("active state was removed")
	}
}

func TestWorkspaceRoute_ExactExistingRouteIsIdempotentWhileBusy(t *testing.T) {
	e, _, worktree, sessionKey, live := setupBusyCloseout(t)
	result, err := e.WorkspaceRoute(sessionKey, worktree)
	if err != nil {
		t.Fatalf("exact busy route should be idempotent: %v", err)
	}
	if result.Changed || result.Status != "already_routed" || result.Worktree != worktree {
		t.Fatalf("unexpected route result: %#v", result)
	}
	if live.closeCalls != 0 {
		t.Fatal("idempotent route interrupted the active process")
	}
	if binding := e.workspaceBindings.LookupExact("project:project", "feishu:chat"); binding == nil || normalizeWorkspacePath(binding.Workspace) != worktree {
		t.Fatalf("idempotent route changed binding: %#v", binding)
	}
}

func TestWorkspaceRoute_NewRouteRemainsBlockedWhileTargetSessionBusy(t *testing.T) {
	e, _, worktree, sessionKey, _ := setupBusyCloseout(t)
	changed, err := e.workspaceBindings.UnbindCAS("project:project", "feishu:chat", worktree)
	if err != nil || !changed {
		t.Fatalf("remove existing route: changed=%v err=%v", changed, err)
	}
	if _, err := e.WorkspaceRoute(sessionKey, worktree); err == nil {
		t.Fatal("new route succeeded while target session was busy")
	}
	if binding := e.workspaceBindings.LookupExact("project:project", "feishu:chat"); binding != nil {
		t.Fatalf("busy route unexpectedly created binding: %#v", binding)
	}
}

func TestSessionsAttach_IdempotentAttachWaitsForConversationObserverBeforeReturning(t *testing.T) {
	tmp := t.TempDir()
	worktree := filepath.Join(tmp, "worktree")
	if err := os.Mkdir(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	agent := &delayedLifecycleMirrorAgent{
		interactiveQuestionMirrorAgent: newInteractiveQuestionMirrorAgent(mirrorTestSnapshot("thread-new", ConversationTurn{})),
		openStarted:                    make(chan struct{}),
		allowOpen:                      make(chan struct{}),
	}
	p := newMirrorQuestionPlatform()
	e := NewEngine("project", agent, []Platform{p}, "", LangEnglish)
	t.Cleanup(e.cancel)
	e.SetTrackCfg(TrackCfg{Enabled: true, DefaultEnabled: true, Notify: "never", SharedWrite: "observer_only"})
	e.SetMultiWorkspace(tmp, filepath.Join(tmp, "bindings.json"))
	sessionKey := "mirror:chat:user"
	e.workspaceBindings.Bind("project:project", "mirror:chat", "", worktree)
	ws := e.workspacePool.GetOrCreate(worktree)
	ws.mu.Lock()
	ws.agent = agent
	ws.sessions = NewSessionManager("")
	ws.sessions.GetOrCreateActive(sessionKey).SetAgentSessionID("thread-new", agent.Name())
	ws.mu.Unlock()

	type attachResult struct {
		result *SessionControlResult
		err    error
	}
	attached := make(chan attachResult, 1)
	go func() {
		result, err := e.SessionsAttach(sessionKey, "thread-new")
		attached <- attachResult{result: result, err: err}
	}()
	select {
	case <-agent.openStarted:
	case <-time.After(time.Second):
		t.Fatal("idempotent attach did not start the conversation observer")
	}
	select {
	case got := <-attached:
		t.Fatalf("attach returned before observer was ready: %#v", got)
	case <-time.After(50 * time.Millisecond):
	}
	close(agent.allowOpen)

	var got attachResult
	select {
	case got = <-attached:
	case <-time.After(time.Second):
		t.Fatal("attach did not return after observer became ready")
	}
	if got.err != nil || got.result == nil || got.result.Changed {
		t.Fatalf("idempotent attach result = %#v, err = %v", got.result, got.err)
	}
	binding := e.trackStore.binding("mirror:chat")
	if binding == nil || binding.ThreadID != "thread-new" {
		t.Fatalf("conversation mirror binding = %#v", binding)
	}

	// The task initializer starts the turn as soon as attach returns. Its first
	// blocking question must therefore already have an interactive subscriber.
	agent.observer.events <- Event{
		Type: EventPermissionRequest, ThreadID: "thread-new", TurnID: "turn-new", ItemID: "question-new",
		RequestID: "request-new", ToolName: "AskUserQuestion",
		Questions: []UserQuestion{{Question: "Choose an execution mode", Options: []UserQuestionOption{{Label: "Safe"}}}},
	}
	waitMirrorTest(t, "task initialization question card", func() bool {
		starts, _ := p.questionSnapshot()
		return len(starts) == 1
	})
}

func TestSessionsAttach_NewTaskWaitsForConversationObserverBeforeReturning(t *testing.T) {
	tmp := t.TempDir()
	worktree := filepath.Join(tmp, "worktree")
	if err := os.Mkdir(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	agent := &delayedLifecycleMirrorAgent{
		interactiveQuestionMirrorAgent: newInteractiveQuestionMirrorAgent(mirrorTestSnapshot("thread-new", ConversationTurn{})),
		openStarted:                    make(chan struct{}),
		allowOpen:                      make(chan struct{}),
		listed:                         []AgentSessionInfo{{ID: "thread-new", Summary: "new task"}},
	}
	p := newMirrorQuestionPlatform()
	e := NewEngine("project", agent, []Platform{p}, "", LangEnglish)
	t.Cleanup(e.cancel)
	e.SetTrackCfg(TrackCfg{Enabled: true, DefaultEnabled: true, Notify: "never", SharedWrite: "observer_only"})
	e.SetMultiWorkspace(tmp, filepath.Join(tmp, "bindings.json"))
	sessionKey := "mirror:chat:user"
	e.workspaceBindings.Bind("project:project", "mirror:chat", "", worktree)
	ws := e.workspacePool.GetOrCreate(worktree)
	ws.mu.Lock()
	ws.agent = agent
	ws.sessions = NewSessionManager("")
	ws.mu.Unlock()

	attached := make(chan error, 1)
	go func() {
		_, err := e.SessionsAttach(sessionKey, "thread-new")
		attached <- err
	}()
	select {
	case <-agent.openStarted:
	case <-time.After(time.Second):
		t.Fatal("new task attach did not start the conversation observer")
	}
	select {
	case err := <-attached:
		t.Fatalf("new task attach returned before observer was ready: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(agent.allowOpen)
	select {
	case err := <-attached:
		if err != nil {
			t.Fatalf("new task attach failed after observer became ready: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("new task attach did not return after observer became ready")
	}

	agent.observer.events <- Event{
		Type: EventPermissionRequest, ThreadID: "thread-new", TurnID: "turn-new", ItemID: "question-new",
		RequestID: "request-new", ToolName: "AskUserQuestion",
		Questions: []UserQuestion{{Question: "Choose an execution mode", Options: []UserQuestionOption{{Label: "Safe"}}}},
	}
	waitMirrorTest(t, "new task question card", func() bool {
		starts, _ := p.questionSnapshot()
		return len(starts) == 1
	})
}

func TestSessionsAttach_SerializesRouteValidationAndPersistenceWithUnbind(t *testing.T) {
	e, _, worktree, sessionKey, _ := setupBusyCloseout(t)
	ws := e.workspacePool.Get(worktree)
	ws.mu.Lock()
	active := ws.sessions.ActiveSession(sessionKey)
	active.UnlockWithoutUpdate()
	agent := &blockingListAgent{called: make(chan struct{}), release: make(chan struct{})}
	ws.agent = agent
	ws.mu.Unlock()

	attachDone := make(chan error, 1)
	go func() {
		_, err := e.SessionsAttach(sessionKey, "thread-new")
		attachDone <- err
	}()
	<-agent.called

	unbindDone := make(chan error, 1)
	go func() {
		_, err := e.WorkspaceUnbind(sessionKey, worktree, "thread-exact")
		unbindDone <- err
	}()
	select {
	case err := <-unbindDone:
		t.Fatalf("unbind passed lifecycle lock before attach persisted: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(agent.release)
	if err := <-attachDone; err != nil {
		t.Fatalf("attach failed: %v", err)
	}
	if err := <-unbindDone; err == nil {
		t.Fatal("stale guarded unbind succeeded after attach changed native session")
	}
	if e.workspaceBindings.LookupExact("project:project", "feishu:chat") == nil {
		t.Fatal("stale unbind removed the route")
	}
}

func TestSessionsAttach_ExactLookupAndStatusDoNotWaitForHistory(t *testing.T) {
	const threadID = "thread-new"
	root, worktree := t.TempDir(), t.TempDir()
	agent := &exactLifecycleMirrorAgent{
		blockingReconcileQuestionAgent: newBlockingReconcileQuestionAgent(mirrorTestSnapshot(threadID, ConversationTurn{})),
		resolveStarted:                 make(chan string, 1),
		allowResolve:                   make(chan struct{}),
	}
	p := newMirrorQuestionPlatform()
	e := NewEngine("project", agent, []Platform{p}, "", LangEnglish)
	t.Cleanup(e.cancel)
	e.SetTrackCfg(TrackCfg{Enabled: true, DefaultEnabled: true, Notify: "never", SharedWrite: "observer_only"})
	e.SetMultiWorkspace(root, filepath.Join(root, "bindings.json"))
	sessionKey := "mirror:chat:user"
	e.workspaceBindings.Bind("project:project", "mirror:chat", "", worktree)
	ws := e.workspacePool.GetOrCreate(worktree)
	ws.mu.Lock()
	ws.agent = agent
	ws.sessions = NewSessionManager(filepath.Join(root, "sessions.json"))
	ws.mu.Unlock()

	type callResult struct {
		result *SessionControlResult
		err    error
	}
	attached := make(chan callResult, 1)
	stated := make(chan callResult, 1)
	go func() {
		result, err := e.SessionsAttach(sessionKey, threadID)
		attached <- callResult{result, err}
	}()
	select {
	case got := <-agent.resolveStarted:
		if got != threadID {
			t.Fatalf("resolved thread %q, want %q", got, threadID)
		}
	case got := <-attached:
		t.Fatalf("attach returned before the exact lookup: %#v, %v", got.result, got.err)
	case <-time.After(time.Second):
		t.Fatal("attach did not start the exact lookup")
	}
	statusStarted := make(chan struct{})
	go func() {
		close(statusStarted)
		result, err := e.SessionsStatus(sessionKey)
		stated <- callResult{result, err}
	}()
	<-statusStarted
	select {
	case got := <-stated:
		t.Fatalf("status returned before the in-flight attach committed: %#v, %v", got.result, got.err)
	case <-time.After(20 * time.Millisecond):
	}
	close(agent.allowResolve)
	select {
	case <-agent.reconcileStarted:
	case <-time.After(time.Second):
		t.Fatal("mirror reconciliation did not start")
	}
	var internalID string
	select {
	case got := <-attached:
		if got.err != nil || got.result == nil || !got.result.Changed || got.result.AgentSessionID != threadID {
			t.Fatalf("attach returned %#v, %v", got.result, got.err)
		}
		internalID = got.result.InternalID
	case <-time.After(time.Second):
		t.Fatal("attach waited for mirror history")
	}
	select {
	case got := <-stated:
		if got.err != nil || got.result == nil || got.result.AgentSessionID != threadID || got.result.InternalID != internalID {
			t.Fatalf("concurrent status returned %#v, %v", got.result, got.err)
		}
	case <-time.After(time.Second):
		t.Fatal("status waited for mirror history")
	}
	onDisk := NewSessionManager(filepath.Join(root, "sessions.json")).ActiveSession(sessionKey)
	if onDisk == nil || onDisk.ID != internalID || onDisk.GetAgentSessionID() != threadID {
		t.Fatalf("session attachment was not persisted: %#v", onDisk)
	}
}

func TestSessionsAttach_AcquiresLifecycleLockBeforeResolvingRoute(t *testing.T) {
	e, _, worktree, sessionKey, _ := setupBusyCloseout(t)
	ws := e.workspacePool.Get(worktree)
	ws.mu.Lock()
	ws.sessions.ActiveSession(sessionKey).UnlockWithoutUpdate()
	agent := &blockingListAgent{called: make(chan struct{}), release: make(chan struct{})}
	ws.agent = agent
	ws.mu.Unlock()

	e.lifecycleControlMu.Lock()
	attachDone := make(chan error, 1)
	go func() {
		_, err := e.SessionsAttach(sessionKey, "thread-new")
		attachDone <- err
	}()
	// Give the attach goroutine an opportunity to reach lifecycleControlMu.
	time.Sleep(20 * time.Millisecond)
	changed, err := e.workspaceBindings.UnbindCAS("project:project", "feishu:chat", worktree)
	if err != nil || !changed {
		t.Fatalf("remove route while lifecycle lock is held: changed=%v err=%v", changed, err)
	}
	e.lifecycleControlMu.Unlock()

	select {
	case err := <-attachDone:
		var lifecycleErr *LifecycleError
		if !errors.As(err, &lifecycleErr) || lifecycleErr.Code != "not_found" {
			t.Fatalf("attach error=%v, want not_found after locked revalidation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("attach did not return after lifecycle lock release")
	}
	select {
	case <-agent.called:
		t.Fatal("attach listed native sessions using a route removed before locked validation")
	default:
	}
}

func TestLifecycleWorkspaceUnbind_BusyMismatchedCASConflictsAndRetainsRoute(t *testing.T) {
	e, server, worktree, sessionKey, live := setupBusyCloseout(t)
	w := postCloseout(t, server, map[string]string{"project": "project", "session": sessionKey, "worktree": worktree, "expected_agent_session_id": "another-thread"})
	if w.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var envelope map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope["schema_version"] != float64(1) || envelope["ok"] != false || envelope["result"] != nil {
		t.Fatalf("inconsistent error envelope: %s", w.Body.String())
	}
	errorValue, ok := envelope["error"].(map[string]any)
	if !ok || errorValue["code"] != "state_conflict" {
		t.Fatalf("missing nested lifecycle error: %s", w.Body.String())
	}
	if e.workspaceBindings.LookupExact("project:project", "feishu:chat") == nil {
		t.Fatal("mismatched closeout removed route")
	}
	if live.closeCalls != 0 {
		t.Fatal("mismatched closeout interrupted active process")
	}
}

var _ AgentSession = (*closeoutAgentSession)(nil)
var _ = context.Background
