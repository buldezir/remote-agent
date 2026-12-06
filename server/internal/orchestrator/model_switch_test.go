package orchestrator

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"remote-agent/internal/harness"
	"remote-agent/internal/harness/fake"
	"remote-agent/internal/model"
)

func TestSetModelLive(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := e.create(CreateSessionParams{Prompt: "hi"})
	e.waitTurn(s.ID, 1)

	got, err := e.o.SetModel(bg, s.ID, "", "other", "low")
	if err != nil {
		t.Fatal(err)
	}
	if got.Harness != "fake" || got.Model != "other" || got.Effort != "low" {
		t.Fatalf("set = %s %s %s", got.Harness, got.Model, got.Effort)
	}
	e.waitFor("reported model", func() bool {
		info := e.session(s.ID).ModelInfo
		return info != nil && info.ID == "other" && info.Effort == "low"
	})

	again, err := e.o.SetModel(bg, s.ID, "fake", "other", "low")
	if err != nil || again.Model != "other" || again.Effort != "low" {
		t.Fatalf("unchanged: %+v %v", again, err)
	}
}

func TestSetModelReopensAfterTurn(t *testing.T) {
	t.Parallel()
	h := reopenHarness{opened: make(chan harness.OpenOptions, 4)}
	e := newEnvAt(t, t.TempDir(), false, h)
	s := e.create(CreateSessionParams{Harness: "fake", Prompt: "slow reply"})
	e.waitFor("running", func() bool { return e.session(s.ID).Status == model.SessionRunning })
	if o := <-h.opened; o.Model != "" {
		t.Fatalf("first open model %q", o.Model)
	}

	if _, err := e.o.SetModel(bg, s.ID, "fake", "other", "low"); err != nil {
		t.Fatal(err)
	}
	if got := e.session(s.ID); got.Model != "other" || got.Effort != "low" || got.Status != model.SessionRunning {
		t.Fatalf("during the turn: model %q effort %q status %s", got.Model, got.Effort, got.Status)
	}
	e.waitTurn(s.ID, 1)

	e.prompt(s.ID, "again", "")
	e.waitTurn(s.ID, 2)
	select {
	case o := <-h.opened:
		if o.Model != "other" || o.Effort != "low" || o.ResumeID != "fake-"+s.ID {
			t.Fatalf("reopened: %+v", o)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the next prompt did not start the agent again")
	}
}

func TestSetModelReopenConflictsWhileBackgroundWork(t *testing.T) {
	t.Parallel()
	h := reopenHarness{opened: make(chan harness.OpenOptions, 4)}
	e := newEnvAt(t, t.TempDir(), false, h)
	s := e.create(CreateSessionParams{Harness: "fake", Prompt: "background 30s"})
	e.waitTurn(s.ID, 1)
	if len(e.session(s.ID).BackgroundTasks) == 0 {
		t.Fatal("no background task")
	}
	if _, err := e.o.SetModel(bg, s.ID, "", "other", "high"); CodeOf(err) != CodeConflict {
		t.Fatalf("with a background task: %v", err)
	}
	if got := e.session(s.ID); got.Model != "" || got.Effort != "" {
		t.Fatalf("session changed: model %q effort %q", got.Model, got.Effort)
	}
}

func TestSwitchHarness(t *testing.T) {
	t.Parallel()
	e := newEnvAt(t, t.TempDir(), false, fake.Harness{}, plainAgent{})
	s := e.create(CreateSessionParams{Prompt: "hello"})
	e.waitTurn(s.ID, 1)
	if e.session(s.ID).NativeID == "" {
		t.Fatal("no native id")
	}

	e.prompt(s.ID, "slow reply", "")
	e.waitFor("running", func() bool { return e.session(s.ID).Status == model.SessionRunning })
	if _, err := e.o.SetModel(bg, s.ID, "plain", "", ""); CodeOf(err) != CodeConflict {
		t.Fatalf("during a turn: %v", err)
	}
	if e.session(s.ID).Harness != "fake" {
		t.Fatal("harness changed during a turn")
	}
	e.waitTurn(s.ID, 2)

	e.prompt(s.ID, "background 30s", "")
	e.waitTurn(s.ID, 3)
	if _, err := e.o.SetModel(bg, s.ID, "plain", "echo", "low"); CodeOf(err) != CodeConflict {
		t.Fatalf("with a background task: %v", err)
	}

	idle := e.create(CreateSessionParams{Prompt: "hello"})
	e.waitTurn(idle.ID, 1)
	got, err := e.o.SetModel(bg, idle.ID, "plain", "echo", "low")
	if err != nil {
		t.Fatal(err)
	}
	if got.Harness != "plain" || got.Model != "echo" || got.Effort != "low" || got.NativeID != "" || got.HandoffFrom != "Fake (scripted)" {
		t.Fatalf("switched: harness %s model %s effort %s native %q from %q", got.Harness, got.Model, got.Effort, got.NativeID, got.HandoffFrom)
	}
	notices := byKind(e.items(idle.ID), model.ItemNotice)
	if len(notices) != 1 || !strings.Contains(notices[0].Text, "Switched from Fake (scripted) to Plain") {
		t.Fatalf("notice: %+v", notices)
	}

	e.prompt(idle.ID, "go on", "")
	e.waitTurn(idle.ID, 2)
	reply := e.lastReply(idle.ID)
	if !strings.Contains(reply, "switched from Fake (scripted) to Plain") || !strings.Contains(reply, "hello") {
		t.Fatalf("handoff reply: %s", reply)
	}
	if from := e.session(idle.ID).HandoffFrom; from != "" {
		t.Fatalf("handoff still pending: %q", from)
	}

	fresh := e.create(CreateSessionParams{})
	switched, err := e.o.SetModel(bg, fresh.ID, "plain", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if switched.Harness != "plain" || switched.HandoffFrom != "" {
		t.Fatalf("empty session: %+v", switched)
	}
	if len(byKind(e.items(fresh.ID), model.ItemNotice)) != 0 {
		t.Fatal("empty session wrote a notice")
	}
	e.prompt(fresh.ID, "hi", "")
	e.waitTurn(fresh.ID, 1)
	if strings.Contains(e.lastReply(fresh.ID), "switched from") {
		t.Fatalf("empty session handed off: %s", e.lastReply(fresh.ID))
	}

	if _, err := e.o.SetModel(bg, fresh.ID, "missing", "", ""); CodeOf(err) != CodeInvalid {
		t.Fatalf("unknown harness: %v", err)
	}
	if err := e.o.Archive(bg, fresh.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.o.SetModel(bg, fresh.ID, "fake", "", ""); CodeOf(err) != CodeConflict {
		t.Fatalf("archived: %v", err)
	}
}

// gatedHarness is the fake whose runtimes send each SetModel's model on
// calls, and hold it until gate closes (when there is a gate).
type gatedHarness struct {
	fake.Harness
	calls chan string
	gate  chan struct{}
}

func (h gatedHarness) Open(ctx context.Context, o harness.OpenOptions) (harness.Runtime, error) {
	rt, err := h.Harness.Open(ctx, o)
	if err != nil {
		return nil, err
	}
	return gatedRuntime{rt, h}, nil
}

type gatedRuntime struct {
	harness.Runtime
	h gatedHarness
}

func (r gatedRuntime) SetModel(ctx context.Context, m, effort string) error {
	r.h.calls <- m
	if r.h.gate != nil {
		<-r.h.gate
	}
	return r.Runtime.SetModel(ctx, m, effort)
}

func noCall(t *testing.T, calls chan string, when string) {
	t.Helper()
	select {
	case m := <-calls:
		t.Fatalf("SetModel(%q) %s", m, when)
	case <-time.After(100 * time.Millisecond):
	}
}

// A turn finishes on the model it started with; the next one starts on the
// new one.
func TestSetModelWaitsForTheTurn(t *testing.T) {
	t.Parallel()
	h := gatedHarness{calls: make(chan string, 4)}
	e := newEnvAt(t, t.TempDir(), false, h)
	s := e.create(CreateSessionParams{Harness: "fake", Prompt: "slow reply"})
	e.waitFor("running", func() bool { return e.session(s.ID).Status == model.SessionRunning })
	if _, err := e.o.SetModel(bg, s.ID, "", "other", "low"); err != nil {
		t.Fatal(err)
	}
	noCall(t, h.calls, "during the turn")
	e.waitTurn(s.ID, 1)
	noCall(t, h.calls, "after the turn")

	e.prompt(s.ID, "again", "")
	select {
	case m := <-h.calls:
		if m != "other" {
			t.Fatalf("SetModel(%q)", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the next turn did not give the agent the model")
	}
	e.waitTurn(s.ID, 2)
	e.waitFor("reported model", func() bool {
		info := e.session(s.ID).ModelInfo
		return info != nil && info.ID == "other" && info.Effort == "low"
	})
}

// A model the agent takes only as it starts waits while the agent has work
// in the background, which starting it again would stop.
func TestSetModelReopenWaitsForBackgroundWork(t *testing.T) {
	t.Parallel()
	h := reopenHarness{opened: make(chan harness.OpenOptions, 4)}
	e := newEnvAt(t, t.TempDir(), false, h)
	s := e.create(CreateSessionParams{Harness: "fake", Prompt: "background 30s"})
	e.waitTurn(s.ID, 1)
	<-h.opened
	e.prompt(s.ID, "slow reply", "")
	e.waitFor("running", func() bool { return e.session(s.ID).Status == model.SessionRunning })
	if _, err := e.o.SetModel(bg, s.ID, "", "other", "low"); err != nil {
		t.Fatal(err)
	}
	e.waitTurn(s.ID, 2)
	e.prompt(s.ID, "again", "")
	e.waitTurn(s.ID, 3)
	select {
	case o := <-h.opened:
		t.Fatalf("started again with background work: %+v", o)
	default:
	}
	if len(e.session(s.ID).BackgroundTasks) == 0 {
		t.Fatal("the background task was stopped")
	}
}

// A session archived while the agent takes a new model before a turn
// doesn't start the turn.
func TestArchiveWhileTakingModel(t *testing.T) {
	t.Parallel()
	h := gatedHarness{calls: make(chan string, 4), gate: make(chan struct{})}
	e := newEnvAt(t, t.TempDir(), false, h)
	s := e.create(CreateSessionParams{Harness: "fake", Prompt: "slow reply"})
	e.waitFor("running", func() bool { return e.session(s.ID).Status == model.SessionRunning })
	if _, err := e.o.SetModel(bg, s.ID, "", "other", "low"); err != nil {
		t.Fatal(err)
	}
	e.waitTurn(s.ID, 1)

	done := make(chan error, 1)
	go func() {
		_, err := e.o.Prompt(bg, s.ID, "again", nil, "", false)
		done <- err
	}()
	<-h.calls
	if err := e.o.Archive(bg, s.ID, false); err != nil {
		t.Fatal(err)
	}
	close(h.gate)
	if err := <-done; CodeOf(err) != CodeConflict {
		t.Fatalf("prompt: %v", err)
	}
	if n := len(e.turns(s.ID)); n != 1 {
		t.Fatalf("%d turns", n)
	}
	msgs := byKind(e.items(s.ID), model.ItemUserMessage)
	if last := msgs[len(msgs)-1]; last.Status != model.ItemCancelled {
		t.Fatalf("prompt %s", last.Status)
	}
}

// Another agent starts in the session's folder, and forks of the session
// don't take the first agent's fork points for its.
func TestSwitchHarnessLeavesTheAgentsFolder(t *testing.T) {
	t.Parallel()
	e := newEnvAt(t, t.TempDir(), true, fake.Harness{}, plainAgent{})
	s := e.create(CreateSessionParams{Prompt: "enter worktree fix"})
	e.waitTurn(s.ID, 1)
	if e.session(s.ID).Workspace.AgentPath == "" {
		t.Fatal("no agent path")
	}
	if e.turns(s.ID)[0].ForkPoint == "" {
		t.Fatal("no fork point")
	}
	got, err := e.o.SetModel(bg, s.ID, "plain", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Workspace.AgentPath != "" || Workdir(got.Workspace) != e.dir {
		t.Fatalf("workspace %+v", got.Workspace)
	}
	if fp := e.turns(s.ID)[0].ForkPoint; fp != "" {
		t.Fatalf("fork point %q kept", fp)
	}
	notices := byKind(e.items(s.ID), model.ItemNotice)
	if len(notices) != 1 || !strings.Contains(notices[0].Text, filepath.Join(".claude", "worktrees", "fix")) {
		t.Fatalf("notice: %+v", notices)
	}
}

// A fork that switched agents gets the conversation once, as the switch's
// handoff, and never forks its source's conversation natively, even back on
// the source's agent.
func TestForkSwitchedBack(t *testing.T) {
	t.Parallel()
	h := reopenHarness{opened: make(chan harness.OpenOptions, 8)}
	e := newEnvAt(t, t.TempDir(), false, h, plainAgent{})
	src := e.create(CreateSessionParams{Prompt: "hello"})
	e.waitTurn(src.ID, 1)
	f := e.fork(ForkParams{SessionID: src.ID, Turn: 1})
	if _, err := e.o.SetModel(bg, f.ID, "plain", "", ""); err != nil {
		t.Fatal(err)
	}
	e.prompt(f.ID, "go on", "")
	e.waitTurn(f.ID, 2)
	if _, err := e.o.SetModel(bg, f.ID, "fake", "", ""); err != nil {
		t.Fatal(err)
	}
	for len(h.opened) > 0 {
		<-h.opened
	}
	e.prompt(f.ID, "and again", "")
	e.waitTurn(f.ID, 3)
	o := <-h.opened
	if o.Fork || o.ResumeID != "" {
		t.Fatalf("opened %+v", o)
	}
	// The fake echoes the prompt, whose transcript holds the previous echo.
	reply := e.lastReply(f.ID)
	if !strings.HasPrefix(reply, "Echo: [Note from the user's tooling: this session switched from Plain") || strings.Contains(reply, "fork of an earlier") {
		t.Fatalf("reply: %s", reply)
	}
}
