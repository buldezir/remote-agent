package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"remote-agent/internal/config"
	"remote-agent/internal/events"
	"remote-agent/internal/gitx"
	"remote-agent/internal/harness"
	"remote-agent/internal/harness/claude"
	"remote-agent/internal/harness/fake"
	"remote-agent/internal/harness/replaytest"
	"remote-agent/internal/images"
	"remote-agent/internal/model"
	"remote-agent/internal/store"
)

func TestMain(m *testing.M) {
	replaytest.Main() // when re-executed as a recorded agent CLI
	// Isolate git from the developer's config (global ignores, signing, hooks).
	os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	os.Setenv("GIT_AUTHOR_NAME", "test")
	os.Setenv("GIT_AUTHOR_EMAIL", "test@example.com")
	os.Setenv("GIT_COMMITTER_NAME", "test")
	os.Setenv("GIT_COMMITTER_EMAIL", "test@example.com")
	os.Exit(m.Run())
}

var bg = context.Background()

type env struct {
	t    *testing.T
	st   *store.Store
	o    *Orchestrator
	proj *model.Project
	dir  string // project dir
	log  *logBuffer
	imgs *images.Store
}

// logBuffer collects the orchestrator's log; actors write it concurrently.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// newEnv sets up a store, an orchestrator with the fake harness, and a project.
// With git, the project is a repo with one commit containing a.txt.
func newEnv(t *testing.T, git bool) *env {
	t.Helper()
	return newEnvAt(t, t.TempDir(), git, fake.Harness{})
}

func newEnvAt(t *testing.T, dir string, git bool, hs ...harness.Harness) *env {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "rad.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	hub := events.NewHub()
	st.OnCommit(hub.Publish)
	logs := &logBuffer{}
	imgs := images.New(t.TempDir())
	o := New(st, harness.NewRegistry(hs...), Options{
		WorktreesDir: t.TempDir(),
		Images:       imgs,
		Log:          slog.New(slog.NewTextHandler(logs, nil)),
	})
	t.Cleanup(o.Shutdown)

	if git {
		run(t, dir, "git", "init", "-q", "-b", "main")
		os.WriteFile(filepath.Join(dir, "a.txt"), []byte("original\n"), 0o644)
		run(t, dir, "git", "add", "-A")
		run(t, dir, "git", "commit", "-q", "-m", "init")
	}
	proj, err := o.AddProject(bg, dir)
	if err != nil {
		t.Fatal(err)
	}
	if proj.IsGitRepo != git {
		t.Fatalf("IsGitRepo = %v", proj.IsGitRepo)
	}
	return &env{t: t, st: st, o: o, proj: proj, dir: dir, log: logs, imgs: imgs}
}

func run(t *testing.T, dir string, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (e *env) create(p CreateSessionParams) *model.Session {
	e.t.Helper()
	if p.ProjectID == "" {
		p.ProjectID = e.proj.ID
	}
	if p.Harness == "" {
		p.Harness = "fake"
	}
	s, err := e.o.CreateSession(bg, p)
	if err != nil {
		e.t.Fatalf("create session: %v", err)
	}
	return s
}

func (e *env) prompt(sessionID, text, cmd string) *model.Item {
	e.t.Helper()
	it, err := e.o.Prompt(bg, sessionID, text, nil, cmd, false)
	if err != nil {
		e.t.Fatalf("prompt %q: %v", text, err)
	}
	return it
}

// waitFor polls cond until it holds.
func (e *env) waitFor(what string, cond func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (e *env) session(id string) *model.Session {
	e.t.Helper()
	s, err := e.st.Session(bg, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) turns(id string) []*model.Turn {
	e.t.Helper()
	ts, err := e.st.Turns(bg, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return ts
}

func (e *env) items(id string) []*model.Item {
	e.t.Helper()
	its, err := e.st.Items(bg, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return its
}

// waitTurn waits until turn n has ended and the session has settled.
func (e *env) waitTurn(sessionID string, n int) *model.Turn {
	e.t.Helper()
	var turn *model.Turn
	e.waitFor("turn to end", func() bool {
		ts := e.turns(sessionID)
		if len(ts) < n || ts[n-1].Status == model.TurnRunning {
			return false
		}
		turn = ts[n-1]
		return e.session(sessionID).Status == model.SessionIdle
	})
	return turn
}

func (e *env) pendingApproval(sessionID string) *model.Item {
	e.t.Helper()
	var ap *model.Item
	e.waitFor("pending approval", func() bool {
		for _, it := range e.items(sessionID) {
			if it.Kind == model.ItemApproval && it.Status == model.ItemPending {
				ap = it
				return true
			}
		}
		return false
	})
	return ap
}

func byKind(items []*model.Item, kind model.ItemKind) []*model.Item {
	var out []*model.Item
	for _, it := range items {
		if it.Kind == kind {
			out = append(out, it)
		}
	}
	return out
}

func kinds(items []*model.Item) string {
	var out []string
	for _, it := range items {
		out = append(out, string(it.Kind))
	}
	return strings.Join(out, ",")
}

// checkOrder verifies item orders are unique and that items of later turns
// never sort before items of earlier turns.
func checkOrder(t *testing.T, items []*model.Item, turns []*model.Turn) {
	t.Helper()
	turnN := map[string]int{}
	for _, tr := range turns {
		turnN[tr.ID] = tr.N
	}
	last := 0
	for i, it := range items {
		if i > 0 && it.Order <= items[i-1].Order {
			t.Errorf("item %d (%s %q) has order %d after %d", i, it.Kind, it.Text, it.Order, items[i-1].Order)
		}
		if n := turnN[it.TurnID]; it.TurnID != "" {
			if n < last {
				t.Errorf("%s %q (turn %d) sorts after turn %d items", it.Kind, it.Text, n, last)
			}
			last = max(last, n)
		}
	}
}

func TestPromptPersistsTranscript(t *testing.T) {
	t.Parallel()
	e := newEnv(t, true)
	s := e.create(CreateSessionParams{CommandID: "c1", Prompt: "hello there\nsecond line"})
	if s.Title != "hello there" || s.Mode != "ask" || s.Workspace.Kind != model.WorkspaceRoot ||
		s.Workspace.Path != e.dir || s.Workspace.Branch != "main" {
		t.Errorf("session = %+v", s)
	}

	turn := e.waitTurn(s.ID, 1)
	if turn.Status != model.TurnCompleted || turn.N != 1 || turn.EndedAt == nil || turn.Usage == nil || turn.Usage.OutputTokens != 42 {
		t.Errorf("turn = %+v", turn)
	}
	if turn.CheckpointBefore == "" || turn.CheckpointAfter == "" {
		t.Errorf("git project turn has no checkpoints: %+v", turn)
	}

	sess := e.session(s.ID)
	if sess.NativeID != "fake-"+s.ID || sess.Error != "" {
		t.Errorf("session = %+v", sess)
	}
	items := e.items(s.ID)
	if got := kinds(items); got != "user_message,reasoning,assistant_message" {
		t.Fatalf("items = %s", got)
	}
	for _, it := range items {
		if it.Status != model.ItemCompleted || it.TurnID != turn.ID || it.SessionID != s.ID {
			t.Errorf("item %+v", it)
		}
	}
	if items[0].Text != "hello there\nsecond line" || items[2].Text != "Echo: hello there second line" {
		t.Errorf("texts = %q, %q", items[0].Text, items[2].Text)
	}
	checkOrder(t, items, e.turns(s.ID))
	if sess.ItemCount != int64(len(items)) {
		t.Errorf("item count = %d, want %d", sess.ItemCount, len(items))
	}

	// The session also shows up in the index stream.
	evs, _, err := e.st.Changes(bg, model.IndexStream, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range evs {
		if ev.Session != nil && ev.Session.ID == s.ID && ev.Session.Status == model.SessionIdle {
			found = true
		}
	}
	if !found {
		t.Error("index has no idle session")
	}

	if c := sess.Context; c == nil || *c != (model.ContextUsage{Used: 30000, Window: 200000}) {
		t.Errorf("context = %+v", c)
	}

	// A second prompt reuses the runtime and starts turn 2. The branch was
	// switched in between, and the session picks that up.
	run(t, e.dir, "git", "checkout", "-q", "-b", "feature")
	e.prompt(s.ID, "again", "c2")
	if t2 := e.waitTurn(s.ID, 2); t2.Status != model.TurnCompleted || t2.CheckpointBefore == "" {
		t.Errorf("turn 2 = %+v", t2)
	}
	checkOrder(t, e.items(s.ID), e.turns(s.ID))
	sess = e.session(s.ID)
	if sess.Workspace.Branch != "feature" {
		t.Errorf("branch = %q", sess.Workspace.Branch)
	}
	// Turn 2 reports no window; the known one is kept.
	if c := sess.Context; c == nil || *c != (model.ContextUsage{Used: 60000, Window: 200000}) {
		t.Errorf("context = %+v", c)
	}
	if m := sess.ModelInfo; m == nil || *m != (model.ModelInfo{ID: "echo", Effort: "medium"}) {
		t.Errorf("model info = %+v", m)
	}

	// The log describes each prompt and turn, but holds no prompt text (nor
	// the title made from it).
	logs := e.log.String()
	for _, want := range []string{"msg=prompt ", "chars=23 lines=2 queued=false", `msg="turn started"`, `msg="turn ended"`,
		"turn=2 status=completed", "model=echo effort=medium", "branch=feature"} {
		if !strings.Contains(logs, want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}
	}
	for _, text := range []string{"hello", "second line", "again"} {
		if strings.Contains(logs, text) {
			t.Errorf("log contains prompt text %q:\n%s", text, logs)
		}
	}
}

func TestImages(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	var b bytes.Buffer
	png.Encode(&b, image.NewGray(image.Rect(0, 0, 8, 6)))
	ref, err := e.imgs.Put(b.Bytes())
	if err != nil {
		t.Fatal(err)
	}

	// A prompt of only an image, made with the session.
	s := e.create(CreateSessionParams{CommandID: "c1", Images: []string{ref.ID}})
	e.waitTurn(s.ID, 1)
	items := e.items(s.ID)
	if got := kinds(items); got != "user_message,reasoning,assistant_message" {
		t.Fatalf("items = %s", got)
	}
	if len(items[0].Images) != 1 || items[0].Images[0] != ref || items[0].Text != "" {
		t.Errorf("user message = %+v", items[0])
	}
	if items[2].Text != "Echo (1 image(s)):" {
		t.Errorf("reply = %q (the fake counts the images it got)", items[2].Text)
	}
	if !strings.Contains(e.log.String(), "images=1") {
		t.Errorf("log does not count the images:\n%s", e.log.String())
	}

	// A tool that returns an image.
	e.prompt(s.ID, "take a screenshot", "")
	e.waitTurn(s.ID, 2)
	var shot *model.Item
	for _, it := range e.items(s.ID) {
		if it.Kind == model.ItemToolCall {
			shot = it
		}
	}
	if shot == nil || len(shot.Images) != 1 || shot.Images[0].Width != 640 || shot.Images[0].MimeType != "image/png" {
		t.Fatalf("screenshot item = %+v", shot)
	}
	if _, _, err := e.imgs.Get(shot.Images[0].ID); err != nil {
		t.Errorf("screenshot not stored: %v", err)
	}

	// A reply that shows an image file as a Markdown image: rad keeps the
	// file and points the link at its copy.
	e.prompt(s.ID, "show me a picture", "")
	e.waitTurn(s.ID, 3)
	items = e.items(s.ID)
	reply := items[len(items)-1]
	if reply.Kind != model.ItemAssistantMessage || len(reply.Images) != 1 || reply.Images[0].Width != 640 {
		t.Fatalf("reply = %+v", reply)
	}
	if want := "![Picture](rad-image:" + reply.Images[0].ID + ")"; !strings.HasSuffix(reply.Text, want) {
		t.Errorf("reply text = %q, want it to end with %q", reply.Text, want)
	}
	if _, _, err := e.imgs.Get(reply.Images[0].ID); err != nil {
		t.Errorf("picture not stored: %v", err)
	}

	if _, err := e.o.Prompt(bg, s.ID, "look", []string{"nope.png"}, "", false); CodeOf(err) != CodeInvalid {
		t.Errorf("unknown image: err = %v", err)
	}
}

func TestCompact(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := e.create(CreateSessionParams{CommandID: "c1", Prompt: "hi"})
	e.waitTurn(s.ID, 1)
	if c := e.session(s.ID).Context; c == nil || c.Used != 30000 || c.Window != 200000 {
		t.Fatalf("context = %+v", c)
	}

	// The command is a prompt like any other; the harness runs it.
	e.prompt(s.ID, "/compact", "")
	if turn := e.waitTurn(s.ID, 2); turn.Status != model.TurnCompleted {
		t.Fatalf("turn = %+v", turn)
	}
	items := e.items(s.ID)
	if got := kinds(items[len(items)-2:]); got != "user_message,notice" || items[len(items)-2].Text != "/compact" {
		t.Errorf("items = %s, %q", got, items[len(items)-2].Text)
	}
	if c := e.session(s.ID).Context; c == nil || c.Used != 5000 || c.Window != 200000 {
		t.Errorf("context after compacting = %+v, want less used in the same window", c)
	}
}

func TestCreateWithEffort(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := e.create(CreateSessionParams{CommandID: "c1", Effort: "high", Prompt: "hi"})
	e.waitTurn(s.ID, 1)
	// The fake harness reports back the effort it was opened with.
	sess := e.session(s.ID)
	if sess.Effort != "high" || sess.ModelInfo == nil || sess.ModelInfo.Effort != "high" {
		t.Errorf("effort = %q, model info = %+v", sess.Effort, sess.ModelInfo)
	}
}

func TestInvalidRequests(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	cases := []struct {
		p    CreateSessionParams
		code string
	}{
		{CreateSessionParams{ProjectID: "nope", Harness: "fake"}, CodeNotFound},
		{CreateSessionParams{ProjectID: e.proj.ID, Harness: "nope"}, CodeInvalid},
		{CreateSessionParams{ProjectID: e.proj.ID, Harness: "fake", Workspace: WorkspaceParams{Kind: model.WorkspaceWorktree}}, CodeInvalid},
	}
	for _, c := range cases {
		if _, err := e.o.CreateSession(bg, c.p); CodeOf(err) != c.code {
			t.Errorf("create %+v: %v, want %s", c.p, err, c.code)
		}
	}
	s := e.create(CreateSessionParams{})
	if s.Title != "New session" {
		t.Errorf("title = %q", s.Title)
	}
	if _, err := e.o.Prompt(bg, s.ID, "  \n", nil, "", false); CodeOf(err) != CodeInvalid {
		t.Errorf("empty prompt: %v", err)
	}
	if _, err := e.o.Prompt(bg, "missing", "hi", nil, "", false); CodeOf(err) != CodeNotFound {
		t.Errorf("unknown session: %v", err)
	}
	if _, err := e.o.TurnDiff(bg, "missing", nil); CodeOf(err) != CodeNotFound {
		t.Errorf("unknown turn: %v", err)
	}
	if _, err := e.o.SessionDiff(bg, s.ID, nil); CodeOf(err) != CodeInvalid {
		t.Errorf("diff in non-git project: %v", err)
	}
	if err := e.o.RemoveProject(bg, e.proj.ID); CodeOf(err) != CodeConflict {
		t.Errorf("remove project with sessions: %v", err)
	}
}

func TestApprovalAllow(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := e.create(CreateSessionParams{Mode: "ask", Prompt: "please write foo.txt now"})

	ap := e.pendingApproval(s.ID)
	if got := e.session(s.ID).Status; got != model.SessionAwaitingApproval {
		t.Errorf("status = %s", got)
	}
	if ap.Approval.Title != "Write foo.txt" || ap.Approval.ToolName != "Write" || len(ap.Approval.Options) != 3 {
		t.Errorf("approval = %+v", ap.Approval)
	}
	tools := byKind(e.items(s.ID), model.ItemToolCall)
	if len(tools) != 1 || ap.Approval.ToolItemID != tools[0].ID || tools[0].Status != model.ItemPending {
		t.Fatalf("approval does not point at the pending tool call: %+v / %+v", ap.Approval, tools)
	}

	if err := e.o.Respond(bg, s.ID, ap.ID, harness.Response{OptionID: "bogus"}, "r0"); CodeOf(err) != CodeInvalid {
		t.Errorf("unknown option: %v", err)
	}
	if err := e.o.Respond(bg, s.ID, ap.ID, harness.Response{OptionID: "allow"}, "r1"); err != nil {
		t.Fatal(err)
	}
	turn := e.waitTurn(s.ID, 1)
	if turn.Status != model.TurnCompleted {
		t.Errorf("turn = %+v", turn)
	}
	if b, err := os.ReadFile(filepath.Join(e.dir, "foo.txt")); err != nil || string(b) != "hello from fake\n" {
		t.Errorf("foo.txt = %q, %v", b, err)
	}

	items := e.items(s.ID)
	var approval, tool *model.Item
	for _, it := range items {
		switch it.Kind {
		case model.ItemApproval:
			approval = it
		case model.ItemToolCall:
			tool = it
		}
	}
	if approval.Status != model.ItemResolved || approval.Approval.Decision == nil || approval.Approval.Decision.OptionID != "allow" {
		t.Errorf("approval = %+v %+v", approval, approval.Approval)
	}
	if tool.Status != model.ItemCompleted || tool.Tool.Output != "wrote foo.txt" {
		t.Errorf("tool = %+v %+v", tool, tool.Tool)
	}
	checkOrder(t, items, e.turns(s.ID))

	// Retrying the same command is a no-op; a new answer is a conflict.
	if err := e.o.Respond(bg, s.ID, ap.ID, harness.Response{OptionID: "allow"}, "r1"); err != nil {
		t.Errorf("retry: %v", err)
	}
	if err := e.o.Respond(bg, s.ID, ap.ID, harness.Response{OptionID: "deny"}, "r2"); CodeOf(err) != CodeConflict {
		t.Errorf("late answer: %v", err)
	}
}

func TestApprovalDeny(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := e.create(CreateSessionParams{Prompt: "write bar.txt"})
	ap := e.pendingApproval(s.ID)
	if err := e.o.Respond(bg, s.ID, ap.ID, harness.Response{OptionID: "deny", Message: "not now"}, ""); err != nil {
		t.Fatal(err)
	}
	if turn := e.waitTurn(s.ID, 1); turn.Status != model.TurnCompleted {
		t.Errorf("turn = %+v", turn)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "bar.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("bar.txt exists after deny: %v", err)
	}
	items := e.items(s.ID)
	tool := byKind(items, model.ItemToolCall)[0]
	if tool.Status != model.ItemFailed || tool.Tool.Output != "denied: not now" {
		t.Errorf("tool = %s %q", tool.Status, tool.Tool.Output)
	}
	approval := byKind(items, model.ItemApproval)[0]
	if d := approval.Approval.Decision; approval.Status != model.ItemResolved || d == nil || d.OptionID != "deny" || d.Message != "not now" {
		t.Errorf("approval = %s %+v", approval.Status, d)
	}
	if msgs := byKind(items, model.ItemAssistantMessage); len(msgs) != 1 || msgs[0].Text != "OK, I won't." {
		t.Errorf("messages = %+v", msgs)
	}
}

func TestIdempotentCommands(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	p := CreateSessionParams{CommandID: "create-1", Prompt: "hi"}
	s1 := e.create(p)
	s2 := e.create(p)
	if s1.ID != s2.ID {
		t.Fatalf("retried create made a new session: %s vs %s", s1.ID, s2.ID)
	}
	e.waitTurn(s1.ID, 1)
	if ss, _ := e.st.Sessions(bg); len(ss) != 1 {
		t.Errorf("sessions = %d", len(ss))
	}

	// Concurrent retries of one prompt apply it once.
	var wg sync.WaitGroup
	ids := make([]string, 5)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			it, err := e.o.Prompt(bg, s1.ID, "second", nil, "prompt-2", false)
			if err != nil {
				t.Error(err)
				return
			}
			ids[i] = it.ID
		}()
	}
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("retries returned different items: %v", ids)
		}
	}
	e.waitTurn(s1.ID, 2)
	users := byKind(e.items(s1.ID), model.ItemUserMessage)
	if len(users) != 2 || users[0].Text != "hi" || users[1].Text != "second" {
		t.Errorf("user messages = %+v", users)
	}
	if n := len(e.turns(s1.ID)); n != 2 {
		t.Errorf("turns = %d", n)
	}
}

func TestQueuedPrompt(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := e.create(CreateSessionParams{Prompt: "slow first"})
	q := e.prompt(s.ID, "second", "")
	if q.Status != model.ItemQueued || q.TurnID != "" {
		t.Errorf("queued item = %+v", q)
	}
	e.waitTurn(s.ID, 2)
	turns := e.turns(s.ID)
	if len(turns) != 2 || turns[0].Status != model.TurnCompleted || turns[1].Status != model.TurnCompleted {
		t.Fatalf("turns = %+v", turns)
	}
	items := e.items(s.ID)
	if got := kinds(items); got != "user_message,reasoning,assistant_message,user_message,reasoning,assistant_message" {
		t.Errorf("items = %s", got)
	}
	for _, it := range items {
		if it.ID == q.ID && (it.Status != model.ItemCompleted || it.TurnID != turns[1].ID) {
			t.Errorf("queued prompt after its turn = %+v", it)
		}
	}
	checkOrder(t, items, turns)
}

func TestInterrupt(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := e.create(CreateSessionParams{Prompt: "slow reply with quite a few words in it"})
	e.waitFor("streaming", func() bool {
		msgs := byKind(e.items(s.ID), model.ItemAssistantMessage)
		return len(msgs) == 1 && msgs[0].Text != ""
	})
	queued := e.prompt(s.ID, "never runs", "")
	if err := e.o.Interrupt(bg, s.ID, false); err != nil {
		t.Fatal(err)
	}
	turn := e.waitTurn(s.ID, 1)
	if turn.Status != model.TurnInterrupted {
		t.Errorf("turn = %s", turn.Status)
	}
	items := e.items(s.ID)
	for _, it := range items {
		switch {
		case it.ID == queued.ID:
			if it.Status != model.ItemCancelled {
				t.Errorf("queued prompt = %s", it.Status)
			}
		case it.Status != model.ItemCompleted:
			t.Errorf("%s item left %s", it.Kind, it.Status)
		}
	}
	if msg := byKind(items, model.ItemAssistantMessage)[0]; strings.HasSuffix(msg.Text, "it") {
		t.Errorf("message was not cut short: %q", msg.Text)
	}
	if n := len(e.turns(s.ID)); n != 1 {
		t.Errorf("cancelled prompt started a turn (%d turns)", n)
	}

	// Interrupting an idle session is a no-op; the runtime keeps working.
	if err := e.o.Interrupt(bg, s.ID, false); err != nil {
		t.Error(err)
	}
	e.prompt(s.ID, "after", "")
	if turn := e.waitTurn(s.ID, 2); turn.Status != model.TurnCompleted {
		t.Errorf("turn 2 = %s", turn.Status)
	}
}

func TestSendNow(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := e.create(CreateSessionParams{Prompt: "slow reply with quite a few words in it"})
	e.waitFor("streaming", func() bool { return len(byKind(e.items(s.ID), model.ItemAssistantMessage)) == 1 })
	first := e.prompt(s.ID, "first", "")
	second := e.prompt(s.ID, "second", "")
	if err := e.o.SendNow(bg, s.ID, second.ID); err != nil {
		t.Fatal(err)
	}
	if turn := e.waitTurn(s.ID, 1); turn.Status != model.TurnInterrupted {
		t.Errorf("turn 1 = %s", turn.Status)
	}
	// The prompt sent now goes first; the other stays queued behind it.
	e.waitTurn(s.ID, 3)
	turns := e.turns(s.ID)
	items := e.items(s.ID)
	for _, it := range items {
		if it.ID == second.ID && it.TurnID != turns[1].ID || it.ID == first.ID && it.TurnID != turns[2].ID {
			t.Errorf("%q ran in the wrong turn: %+v", it.Text, it)
		}
	}
	if turns[1].Status != model.TurnCompleted || turns[2].Status != model.TurnCompleted {
		t.Errorf("turns = %+v", turns)
	}
	checkOrder(t, items, turns)
	if !strings.Contains(e.log.String(), `msg="send now"`) {
		t.Errorf("log:\n%s", e.log.String())
	}

	// A prompt that has left the queue is sent already: nothing happens.
	if err := e.o.SendNow(bg, s.ID, first.ID); err != nil {
		t.Error(err)
	}
	if n := len(e.turns(s.ID)); n != 3 {
		t.Errorf("turns = %d", n)
	}
}

func TestCancelQueued(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := e.create(CreateSessionParams{Prompt: "slow reply with quite a few words in it"})
	e.waitFor("streaming", func() bool { return len(byKind(e.items(s.ID), model.ItemAssistantMessage)) == 1 })
	first := e.prompt(s.ID, "first", "")
	second := e.prompt(s.ID, "second", "")
	if err := e.o.CancelQueued(bg, s.ID, first.ID); err != nil {
		t.Fatal(err)
	}
	// The turn goes on; the cancelled prompt stays in the transcript, unsent,
	// and the other starts when the turn ends.
	if turn := e.waitTurn(s.ID, 1); turn.Status != model.TurnCompleted {
		t.Errorf("turn 1 = %s", turn.Status)
	}
	e.waitTurn(s.ID, 2)
	turns := e.turns(s.ID)
	for _, it := range e.items(s.ID) {
		switch it.ID {
		case first.ID:
			if it.Status != model.ItemCancelled || it.TurnID != "" {
				t.Errorf("cancelled prompt = %+v", it)
			}
		case second.ID:
			if it.TurnID != turns[1].ID {
				t.Errorf("%q ran in the wrong turn: %+v", it.Text, it)
			}
		}
	}
	if !strings.Contains(e.log.String(), `msg="queued prompt cancelled"`) {
		t.Errorf("log:\n%s", e.log.String())
	}

	// A prompt that has left the queue is left as it is.
	if err := e.o.CancelQueued(bg, s.ID, second.ID); err != nil {
		t.Error(err)
	}
	for _, it := range e.items(s.ID) {
		if it.ID == second.ID && it.Status != model.ItemCompleted {
			t.Errorf("sent prompt = %+v", it)
		}
	}
	if n := len(e.turns(s.ID)); n != 2 {
		t.Errorf("turns = %d", n)
	}
}

func TestSteer(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := e.create(CreateSessionParams{Prompt: "slow reply with quite a few words in it"})
	e.waitFor("streaming", func() bool { return len(byKind(e.items(s.ID), model.ItemAssistantMessage)) == 1 })
	first := e.prompt(s.ID, "first", "")
	second := e.prompt(s.ID, "steer me", "")
	if err := e.o.Steer(bg, s.ID, second.ID); err != nil {
		t.Fatal(err)
	}
	// The turn goes on with the steered prompt, which shows where the agent
	// got it; the other prompt waits for the next turn.
	if turn := e.waitTurn(s.ID, 1); turn.Status != model.TurnCompleted {
		t.Errorf("turn 1 = %s", turn.Status)
	}
	e.waitTurn(s.ID, 2)
	turns := e.turns(s.ID)
	items := e.items(s.ID)
	var turn1 []string
	for _, it := range items {
		if it.TurnID == turns[0].ID && it.Kind != model.ItemReasoning {
			turn1 = append(turn1, string(it.Kind)+": "+it.Text)
		}
		if it.ID == first.ID && it.TurnID != turns[1].ID {
			t.Errorf("%q ran in the wrong turn: %+v", it.Text, it)
		}
	}
	if len(turn1) != 4 || turn1[0] != "user_message: slow reply with quite a few words in it" || !strings.HasPrefix(turn1[1], "assistant_message: Echo:") ||
		turn1[2] != "user_message: steer me" || turn1[3] != "assistant_message: Steered: steer me" {
		t.Errorf("turn 1 = %q", turn1)
	}
	checkOrder(t, items, turns)
	if !strings.Contains(e.log.String(), `msg=steered`) {
		t.Errorf("log:\n%s", e.log.String())
	}

	// A prompt that has left the queue is left as it is.
	if err := e.o.Steer(bg, s.ID, second.ID); err != nil {
		t.Error(err)
	}
	if n := len(e.turns(s.ID)); n != 2 {
		t.Errorf("turns = %d", n)
	}
}

func TestPromptSteers(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	// With nothing running, a prompt that would steer starts a turn.
	s := e.create(CreateSessionParams{})
	it, err := e.o.Prompt(bg, s.ID, "slow reply with quite a few words in it", nil, "", true)
	if err != nil || it.Status != model.ItemCompleted {
		t.Fatalf("prompt = %+v, %v", it, err)
	}
	e.waitFor("streaming", func() bool { return len(byKind(e.items(s.ID), model.ItemAssistantMessage)) == 1 })
	joined, err := e.o.Prompt(bg, s.ID, "join in", nil, "c2", true)
	if err != nil {
		t.Fatal(err)
	}
	turn := e.turns(s.ID)[0]
	if joined.Status != model.ItemCompleted || joined.TurnID != turn.ID {
		t.Errorf("steered prompt = %+v", joined)
	}
	// A slash command waits for the turn to end.
	compact, err := e.o.Prompt(bg, s.ID, "/compact", nil, "", true)
	if err != nil || compact.Status != model.ItemQueued {
		t.Errorf("slash command = %+v, %v", compact, err)
	}
	if turn := e.waitTurn(s.ID, 1); turn.Status != model.TurnCompleted {
		t.Errorf("turn 1 = %s", turn.Status)
	}
	if got := lastReply(e, s.ID, 1); got != "Steered: join in" {
		t.Errorf("turn 1's reply = %q", got)
	}
	e.waitTurn(s.ID, 2)
}

// lastReply is the last agent message of turn n.
func lastReply(e *env, sessionID string, n int) string {
	e.t.Helper()
	id := e.turns(sessionID)[n-1].ID
	reply := ""
	for _, it := range byKind(e.items(sessionID), model.ItemAssistantMessage) {
		if it.TurnID == id {
			reply = it.Text
		}
	}
	return reply
}

// noSteer is the fake agent under another name, which can't steer.
type noSteer struct{ plainAgent }

func (noSteer) ID() string { return "nosteer" }
func (h noSteer) Open(ctx context.Context, o harness.OpenOptions) (harness.Runtime, error) {
	rt, err := h.plainAgent.Open(ctx, o)
	return struct{ harness.Runtime }{rt}, err
}

// endingTurn is the fake agent whose turn ends as Steer gets to it.
type endingTurn struct{ fake.Harness }

func (h endingTurn) Open(ctx context.Context, o harness.OpenOptions) (harness.Runtime, error) {
	rt, err := h.Harness.Open(ctx, o)
	return endingTurnRuntime{rt}, err
}

type endingTurnRuntime struct{ harness.Runtime }

func (endingTurnRuntime) Steer(context.Context, harness.Input) error { return harness.ErrNoTurn }

func TestSteerWithoutATurnToTake(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		h      harness.Harness
		text   string
		code   string // the error, if any; the prompt waits in the queue either way
		steers bool   // the agent takes another prompt
	}{
		{"agent can't steer", noSteer{}, "later", CodeInvalid, false},
		{"turn ended", endingTurn{}, "later", "", false},
		{"slash command", fake.Harness{}, "/compact", CodeInvalid, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnvAt(t, t.TempDir(), false, tc.h)
			s := e.create(CreateSessionParams{Harness: tc.h.ID(), Prompt: "slow reply with quite a few words in it"})
			e.waitFor("streaming", func() bool { return len(byKind(e.items(s.ID), model.ItemAssistantMessage)) == 1 })
			q := e.prompt(s.ID, tc.text, "")
			if err := e.o.Steer(bg, s.ID, q.ID); tc.code == "" && err != nil || tc.code != "" && CodeOf(err) != tc.code {
				t.Errorf("steer: %v, want %q", err, tc.code)
			}
			// It still waits, and starts the next turn. So does a prompt
			// that would steer, where the agent can't take it.
			if it, err := e.o.Prompt(bg, s.ID, "steered", nil, "", true); err != nil || (it.Status == model.ItemQueued) == tc.steers {
				t.Errorf("prompt that steers = %+v, %v", it, err)
			}
			if turn := e.waitTurn(s.ID, 1); turn.Status != model.TurnCompleted {
				t.Errorf("turn 1 = %s", turn.Status)
			}
			e.waitTurn(s.ID, 2)
			for _, it := range e.items(s.ID) {
				if it.ID == q.ID && it.TurnID != e.turns(s.ID)[1].ID {
					t.Errorf("queued prompt = %+v", it)
				}
			}
		})
	}
}

// slowInterrupt is the fake harness with an Interrupt that returns only when
// released, as an agent's reply to it can come after the turn has ended.
type slowInterrupt struct {
	fake.Harness
	release chan struct{}
}

func (h slowInterrupt) Open(ctx context.Context, o harness.OpenOptions) (harness.Runtime, error) {
	rt, err := h.Harness.Open(ctx, o)
	if err != nil {
		return nil, err
	}
	return slowInterruptRuntime{rt, h.release}, nil
}

type slowInterruptRuntime struct {
	harness.Runtime
	release chan struct{}
}

func (r slowInterruptRuntime) Interrupt(ctx context.Context) error {
	err := r.Runtime.Interrupt(ctx)
	<-r.release
	return err
}

func TestSendNowWaitsForInterrupt(t *testing.T) {
	t.Parallel()
	h := slowInterrupt{release: make(chan struct{})}
	e := newEnvAt(t, t.TempDir(), false, h)
	s := e.create(CreateSessionParams{Prompt: "slow reply with quite a few words in it"})
	e.waitFor("streaming", func() bool { return len(byKind(e.items(s.ID), model.ItemAssistantMessage)) == 1 })
	next := e.prompt(s.ID, "next", "")
	done := make(chan error)
	go func() { done <- e.o.SendNow(bg, s.ID, next.ID) }()
	e.waitFor("turn 1 to end", func() bool { return e.turns(s.ID)[0].Status == model.TurnInterrupted })

	// Until the interrupt returns, a turn started now could be the one it
	// stops: the queue waits, and a new prompt joins it.
	after := e.prompt(s.ID, "after", "")
	if after.Status != model.ItemQueued {
		t.Errorf("prompt while interrupting = %s", after.Status)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(e.turns(s.ID)); n != 1 {
		t.Fatalf("a turn started during the interrupt (%d turns)", n)
	}
	close(h.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	e.waitTurn(s.ID, 3)
	turns := e.turns(s.ID)
	for _, it := range e.items(s.ID) {
		if it.ID == next.ID && it.TurnID != turns[1].ID || it.ID == after.ID && it.TurnID != turns[2].ID {
			t.Errorf("%q ran in the wrong turn: %+v", it.Text, it)
		}
	}
	if turns[1].Status != model.TurnCompleted || turns[2].Status != model.TurnCompleted {
		t.Errorf("turns = %+v", turns)
	}
}

func TestForceInterruptRestartsRuntime(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := e.create(CreateSessionParams{Prompt: "slow reply with many words"})
	e.waitFor("streaming", func() bool { return len(byKind(e.items(s.ID), model.ItemAssistantMessage)) == 1 })
	if err := e.o.Interrupt(bg, s.ID, true); err != nil {
		t.Fatal(err)
	}
	if turn := e.waitTurn(s.ID, 1); turn.Status != model.TurnInterrupted {
		t.Errorf("turn = %s", turn.Status)
	}
	// The next prompt reopens the runtime, resuming the native session.
	e.prompt(s.ID, "hello again", "")
	if turn := e.waitTurn(s.ID, 2); turn.Status != model.TurnCompleted {
		t.Errorf("turn 2 = %s", turn.Status)
	}
	if sess := e.session(s.ID); sess.NativeID != "fake-"+s.ID || sess.Status != model.SessionIdle {
		t.Errorf("session = %+v", sess)
	}
	checkOrder(t, e.items(s.ID), e.turns(s.ID))
}

func TestBackgroundTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := e.create(CreateSessionParams{Prompt: "background 1s"})
	e.waitTurn(s.ID, 1)
	want := []model.BackgroundTask{{ID: "t1-job", Kind: model.BackgroundCommand, Description: "Wait for the fake job"}}
	if got := e.session(s.ID).BackgroundTasks; !slices.Equal(got, want) {
		t.Fatalf("background tasks = %v, want %v", got, want)
	}
	// Stopping the idle agent would stop its task too.
	a, err := e.o.actor(bg, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.reapIfIdle(0)
	a.mu.Lock()
	alive := a.rt != nil
	a.mu.Unlock()
	if !alive {
		t.Fatal("the agent was stopped as idle while its task ran")
	}

	// When it ends, the agent reports in a turn of its own, after a notice.
	if turn := e.waitTurn(s.ID, 2); turn.Status != model.TurnCompleted {
		t.Errorf("turn 2 = %+v", turn)
	}
	items := e.items(s.ID)
	turn2 := e.turns(s.ID)[1]
	var own []*model.Item
	for _, it := range items {
		if it.TurnID == turn2.ID {
			own = append(own, it)
		}
	}
	if kinds(own) != "notice,assistant_message" {
		t.Fatalf("turn 2 items = %s", kinds(own))
	}
	if own[0].Text != "Background task finished: Wait for the fake job" || own[1].Text != "The fake job finished." {
		t.Errorf("turn 2 = %q, %q", own[0].Text, own[1].Text)
	}
	checkOrder(t, items, e.turns(s.ID))
	if sess := e.session(s.ID); len(sess.BackgroundTasks) != 0 || sess.Status != model.SessionIdle {
		t.Errorf("session = %s, background %v", sess.Status, sess.BackgroundTasks)
	}
	a.reapIfIdle(0)
	a.mu.Lock()
	alive = a.rt != nil
	a.mu.Unlock()
	if alive {
		t.Error("the idle agent was kept after its task ended")
	}

	// Tasks end with the agent's process.
	s2 := e.create(CreateSessionParams{Prompt: "background 1m"})
	e.waitTurn(s2.ID, 1)
	if len(e.session(s2.ID).BackgroundTasks) != 1 {
		t.Fatalf("background tasks = %v", e.session(s2.ID).BackgroundTasks)
	}
	if err := e.o.Archive(bg, s2.ID, false); err != nil {
		t.Fatal(err)
	}
	if got := e.session(s2.ID).BackgroundTasks; len(got) != 0 {
		t.Errorf("background tasks after archiving = %v", got)
	}
}

// Stopping an idle agent isn't news from its session: it keeps its updatedAt,
// by which the clients order the sessions and show their ages.
func TestIdleStopKeepsUpdatedAt(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := e.create(CreateSessionParams{Prompt: "hello"})
	e.waitTurn(s.ID, 1)
	before := e.session(s.ID).UpdatedAt
	time.Sleep(20 * time.Millisecond)
	a, err := e.o.actor(bg, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.reapIfIdle(0)
	a.mu.Lock()
	alive := a.rt != nil
	a.mu.Unlock()
	if alive {
		t.Fatal("the idle agent wasn't stopped")
	}
	if after := e.session(s.ID); !after.UpdatedAt.Equal(before) || after.Status != model.SessionIdle {
		t.Errorf("after stopping the idle agent: updatedAt %v (was %v), status %s", after.UpdatedAt, before, after.Status)
	}
}

func TestFailedTurn(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := e.create(CreateSessionParams{Prompt: "please fail"})
	turn := e.waitTurn(s.ID, 1)
	if turn.Status != model.TurnFailed || turn.Error != "fake failure requested" {
		t.Errorf("turn = %+v", turn)
	}
	errs := byKind(e.items(s.ID), model.ItemError)
	if len(errs) != 1 || errs[0].Text != "fake failure requested" || errs[0].TurnID != turn.ID {
		t.Errorf("error items = %+v", errs)
	}
	if sess := e.session(s.ID); sess.Status != model.SessionIdle {
		t.Errorf("status = %s", sess.Status)
	}
}

func TestBranchSwitchedBetweenTurns(t *testing.T) {
	t.Parallel()
	e := newEnv(t, true)
	root := e.create(CreateSessionParams{Prompt: "hi"})
	e.waitTurn(root.ID, 1)
	root2 := e.create(CreateSessionParams{Draft: true, Prompt: "later"}) // no turn, no actor
	wt := e.create(CreateSessionParams{Prompt: "hi", Workspace: WorkspaceParams{Kind: model.WorkspaceWorktree, Branch: "ra/mine"}})
	e.waitTurn(wt.ID, 1)
	old := e.create(CreateSessionParams{Prompt: "hi"})
	e.waitTurn(old.ID, 1)
	if err := e.o.Archive(bg, old.ID, false); err != nil {
		t.Fatal(err)
	}
	heads := map[string]*head{}
	branches := func() string {
		var bs []string
		for _, id := range []string{root.ID, root2.ID, wt.ID, old.ID} {
			bs = append(bs, e.session(id).Workspace.Branch)
		}
		return strings.Join(bs, " ")
	}

	e.o.pollBranches(bg, heads)
	if got := branches(); got != "main main ra/mine main" {
		t.Fatalf("branches = %s", got)
	}
	before := e.session(root.ID)

	// The project's root switches for both of its sessions, the worktree for
	// its own; the archived session keeps the branch it had.
	run(t, e.dir, "git", "checkout", "-q", "-b", "feature")
	run(t, wt.Workspace.Path, "git", "checkout", "-q", "-b", "ra/other")
	e.o.pollBranches(bg, heads)
	if got := branches(); got != "feature feature ra/other main" {
		t.Errorf("branches = %s", got)
	}
	// The switch isn't news from the session: it keeps its place in the lists.
	if s := e.session(root.ID); !s.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("updatedAt %v → %v", before.UpdatedAt, s.UpdatedAt)
	}
	_, seq, err := e.st.Changes(bg, model.IndexStream, 0)
	if err != nil {
		t.Fatal(err)
	}
	e.o.pollBranches(bg, heads)
	if _, again, _ := e.st.Changes(bg, model.IndexStream, 0); again != seq {
		t.Errorf("a poll with nothing switched wrote %d changes", again-seq)
	}

	run(t, e.dir, "git", "checkout", "-q", "--detach")
	e.o.pollBranches(bg, heads)
	if got := branches(); got != "  ra/other main" {
		t.Errorf("detached: branches = %q", got)
	}

	// A workspace that's gone is left alone, and forgotten.
	if err := e.o.Delete(bg, wt.ID, true); err != nil {
		t.Fatal(err)
	}
	e.o.pollBranches(bg, heads)
	if _, ok := heads[wt.Workspace.Path]; ok || len(heads) != 1 {
		t.Errorf("heads = %v", heads)
	}
}

func TestAgentMovesToItsOwnWorktree(t *testing.T) {
	t.Parallel()
	e := newEnv(t, true)
	// The user's own file in the project, which the agent's worktree doesn't have.
	os.WriteFile(filepath.Join(e.dir, "mine.txt"), []byte("mine\n"), 0o644)
	s := e.create(CreateSessionParams{Mode: "auto", Prompt: "write before.txt"})
	e.waitTurn(s.ID, 1)
	diff := func(d *Diff, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return fileStats(d.Files)
	}

	// The agent makes a worktree of its own and works there: the session's
	// branch, changes and terminal are the worktree's.
	e.prompt(s.ID, "enter worktree fix", "")
	e.waitTurn(s.ID, 2)
	wt := filepath.Join(e.dir, ".claude", "worktrees", "fix")
	sess := e.session(s.ID)
	if ws := sess.Workspace; ws.AgentPath != wt || ws.Branch != "worktree-fix" || ws.Path != e.dir {
		t.Errorf("workspace = %+v", ws)
	}
	e.prompt(s.ID, "write note.txt", "")
	turn := e.waitTurn(s.ID, 3)
	sess = e.session(s.ID)
	if _, err := os.Stat(filepath.Join(wt, "note.txt")); err != nil {
		t.Error(err)
	}
	if got := diff(e.o.TurnDiff(bg, turn.ID, nil)); got != "added note.txt" {
		t.Errorf("turn diff = %s, want the worktree's file alone", got)
	}
	if got := diff(e.o.SessionDiff(bg, s.ID, nil)); got != "added note.txt" {
		t.Errorf("session diff = %s, want the changes since the move", got)
	}
	if dir := Workdir(sess.Workspace); dir != wt {
		t.Errorf("terminal dir = %s", dir)
	}

	// A branch switched in the worktree shows; one in the project's root doesn't.
	heads := map[string]*head{}
	run(t, wt, "git", "checkout", "-q", "-b", "other")
	run(t, e.dir, "git", "checkout", "-q", "-b", "elsewhere")
	e.o.pollBranches(bg, heads)
	if b := e.session(s.ID).Workspace.Branch; b != "other" {
		t.Errorf("branch = %s", b)
	}

	// Back in the workspace, it's all the workspace's again, where the
	// worktree it kept is a new folder.
	e.prompt(s.ID, "exit worktree", "")
	e.waitTurn(s.ID, 4)
	if ws := e.session(s.ID).Workspace; ws.AgentPath != "" || ws.Branch != "elsewhere" {
		t.Errorf("workspace = %+v", ws)
	}
	if got := diff(e.o.SessionDiff(bg, s.ID, nil)); got != "added .claude/worktrees/fix, added before.txt" {
		t.Errorf("session diff = %s, want the workspace's", got)
	}

	// A worktree that's gone sends everything back to the workspace.
	e.prompt(s.ID, "enter worktree gone", "")
	e.waitTurn(s.ID, 5)
	ws := e.session(s.ID).Workspace
	if ws.AgentPath == "" || ws.Branch != "worktree-gone" {
		t.Fatalf("workspace = %+v", ws)
	}
	run(t, e.dir, "git", "worktree", "remove", "--force", ws.AgentPath)
	if dir := Workdir(ws); dir != e.dir {
		t.Errorf("dir = %s, want the workspace", dir)
	}
	e.o.pollBranches(bg, heads)
	if b := e.session(s.ID).Workspace.Branch; b != "elsewhere" {
		t.Errorf("branch = %s, want the workspace's", b)
	}
}

// A mode that doesn't ask answers the approval that waits as it changes, as
// Codex's adapter does when it changes to Full access mid-turn.
func TestSetModeAllowsPendingApproval(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := e.create(CreateSessionParams{Mode: "ask", Prompt: "please write foo.txt now"})
	ap := e.pendingApproval(s.ID)
	if err := e.o.SetMode(bg, s.ID, "auto"); err != nil {
		t.Fatal(err)
	}
	if turn := e.waitTurn(s.ID, 1); turn.Status != model.TurnCompleted {
		t.Errorf("turn = %+v", turn)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "foo.txt")); err != nil {
		t.Error(err)
	}
	var got *model.Item
	for _, it := range e.items(s.ID) {
		if it.ID == ap.ID {
			got = it
		}
	}
	if got == nil || got.Status != model.ItemResolved || got.Approval.Decision == nil || got.Approval.Decision.OptionID != "allow" {
		t.Errorf("approval = %+v", got)
	}
	if err := e.o.Respond(bg, s.ID, ap.ID, harness.Response{OptionID: "deny"}, "late"); CodeOf(err) != CodeConflict {
		t.Errorf("answering it after: %v", err)
	}
}

func TestSetModeAndArchive(t *testing.T) {
	t.Parallel()
	e := newEnv(t, true)
	s := e.create(CreateSessionParams{Prompt: "hi", Workspace: WorkspaceParams{Kind: model.WorkspaceWorktree}})
	e.waitTurn(s.ID, 1)
	if err := e.o.SetMode(bg, s.ID, "auto"); err != nil {
		t.Fatal(err)
	}
	if m := e.session(s.ID).Mode; m != "auto" {
		t.Errorf("mode = %s", m)
	}
	// In auto mode the fake writes without asking.
	e.prompt(s.ID, "write auto.txt", "")
	e.waitTurn(s.ID, 2)
	if len(byKind(e.items(s.ID), model.ItemApproval)) != 0 {
		t.Error("auto mode asked for approval")
	}
	if _, err := os.Stat(filepath.Join(s.Workspace.Path, "auto.txt")); err != nil {
		t.Error(err)
	}

	if err := e.o.Archive(bg, s.ID, true); err != nil {
		t.Fatal(err)
	}
	sess := e.session(s.ID)
	if !sess.Archived || sess.Status != model.SessionStopped {
		t.Errorf("session = %+v", sess)
	}
	if _, err := os.Stat(s.Workspace.Path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("worktree still exists: %v", err)
	}
	if refs := run(t, e.dir, "git", "for-each-ref", "refs/ra/cp/"+s.ID+"/"); refs != "" {
		t.Errorf("checkpoint refs left: %s", refs)
	}
	if _, err := e.o.Prompt(bg, s.ID, "more", nil, "", false); CodeOf(err) != CodeConflict {
		t.Errorf("prompt archived session: %v", err)
	}
	if err := e.o.RemoveProject(bg, e.proj.ID); err != nil {
		t.Errorf("remove project: %v", err)
	}
}

func TestUnread(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := e.create(CreateSessionParams{Mode: "ask", Prompt: "hi"})
	e.waitTurn(s.ID, 1)
	before := e.session(s.ID)
	if !before.Unread {
		t.Fatal("a finished turn left the session read")
	}

	// Reading it keeps its place in the lists, and reading it again sends nothing.
	if err := e.o.MarkRead(bg, s.ID); err != nil {
		t.Fatal(err)
	}
	after := e.session(s.ID)
	if after.Unread || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("read: unread %v, updatedAt %v, was %v", after.Unread, after.UpdatedAt, before.UpdatedAt)
	}
	_, seq, err := e.st.Changes(bg, model.IndexStream, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.o.MarkRead(bg, s.ID); err != nil {
		t.Fatal(err)
	}
	if _, again, _ := e.st.Changes(bg, model.IndexStream, 0); again != seq {
		t.Errorf("reading a read session moved the index from %d to %d", seq, again)
	}

	// A question is news too.
	e.prompt(s.ID, "write foo.txt", "")
	ap := e.pendingApproval(s.ID)
	if !e.session(s.ID).Unread {
		t.Error("a question left the session read")
	}
	if err := e.o.MarkRead(bg, s.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.o.Respond(bg, s.ID, ap.ID, harness.Response{OptionID: "allow"}, "r1"); err != nil {
		t.Fatal(err)
	}
	e.waitTurn(s.ID, 2)
	if !e.session(s.ID).Unread {
		t.Error("the turn after the answer left the session read")
	}

	// Archiving reads it.
	if err := e.o.Archive(bg, s.ID, false); err != nil {
		t.Fatal(err)
	}
	if e.session(s.ID).Unread {
		t.Error("archived session is unread")
	}
	if err := e.o.MarkRead(bg, "nope"); CodeOf(err) != CodeNotFound {
		t.Errorf("unknown session: %v", err)
	}
}

func TestDraft(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	var b bytes.Buffer
	png.Encode(&b, image.NewGray(image.Rect(0, 0, 8, 6)))
	ref, err := e.imgs.Put(b.Bytes())
	if err != nil {
		t.Fatal(err)
	}

	// Saved with the session: named from it, and nothing runs.
	s := e.create(CreateSessionParams{CommandID: "c1", Prompt: "tidy the notes\nand more", Images: []string{ref.ID}, Draft: true})
	if s.Title != "tidy the notes" || s.Draft == nil || s.Draft.Text != "tidy the notes\nand more" || len(s.Draft.Images) != 1 || s.Draft.Images[0] != ref {
		t.Fatalf("created %q with draft %+v", s.Title, s.Draft)
	}
	if got := e.session(s.ID); got.Draft == nil || got.Status != model.SessionIdle || got.Unread {
		t.Fatalf("stored session = %+v", got)
	}
	if n := len(e.items(s.ID)); n != 0 || len(e.turns(s.ID)) != 0 {
		t.Fatalf("a draft made %d items", n)
	}
	if _, err := e.o.CreateSession(bg, CreateSessionParams{ProjectID: e.proj.ID, Harness: "fake", Prompt: "x", Images: []string{"nope.png"}, Draft: true}); CodeOf(err) != CodeInvalid {
		t.Errorf("draft with an unknown image: %v", err)
	}

	// Sending it runs it, as the user message; the draft goes with it.
	it, err := e.o.SendDraft(bg, s.ID, "send-1")
	if err != nil {
		t.Fatal(err)
	}
	if it.Kind != model.ItemUserMessage || it.Text != "tidy the notes\nand more" || len(it.Images) != 1 {
		t.Fatalf("sent %+v", it)
	}
	e.waitTurn(s.ID, 1)
	items := e.items(s.ID)
	if got := kinds(items); got != "user_message,reasoning,assistant_message" {
		t.Fatalf("items = %s", got)
	}
	if !strings.HasPrefix(items[2].Text, "Echo (1 image(s)): tidy the notes") {
		t.Errorf("reply = %q", items[2].Text)
	}
	if got := e.session(s.ID); got.Draft != nil || got.Title != "tidy the notes" {
		t.Errorf("after sending: %q, draft %+v", got.Title, got.Draft)
	}
	// A retry gets the same message; another send has nothing to send.
	if again, err := e.o.SendDraft(bg, s.ID, "send-1"); err != nil || again.ID != it.ID {
		t.Errorf("retried send: %v, %v", again, err)
	}
	if _, err := e.o.SendDraft(bg, s.ID, "send-2"); CodeOf(err) != CodeConflict {
		t.Errorf("send without a draft: %v", err)
	}
	if n := len(e.turns(s.ID)); n != 1 {
		t.Errorf("turns = %d", n)
	}

	// Saved in an empty session, the draft names it; removed, the session
	// is new again.
	empty := e.create(CreateSessionParams{})
	saved, err := e.o.SaveDraft(bg, empty.ID, "plan the release", nil)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Title != "plan the release" || saved.Draft == nil || saved.Draft.Text != "plan the release" {
		t.Fatalf("saved %+v", saved)
	}
	if got := e.session(empty.ID); got.Title != "plan the release" || got.Draft == nil {
		t.Fatalf("stored %+v", got)
	}
	if removed, err := e.o.SaveDraft(bg, empty.ID, "  ", nil); err != nil || removed.Draft != nil || removed.Title != "New session" {
		t.Fatalf("removed: %+v, %v", removed, err)
	}
	_, seq, err := e.st.Changes(bg, model.IndexStream, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.o.SaveDraft(bg, empty.ID, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, again, _ := e.st.Changes(bg, model.IndexStream, 0); again != seq {
		t.Errorf("removing no draft moved the index from %d to %d", seq, again)
	}
	if _, err := e.o.SaveDraft(bg, empty.ID, "x", []string{"nope.png"}); CodeOf(err) != CodeInvalid {
		t.Errorf("unknown image: %v", err)
	}

	// After a turn, a draft waits beside the prompts, and keeps the title.
	if _, err := e.o.SaveDraft(bg, s.ID, "later", nil); err != nil {
		t.Fatal(err)
	}
	e.prompt(s.ID, "now", "")
	e.waitTurn(s.ID, 2)
	if got := e.session(s.ID); got.Draft == nil || got.Draft.Text != "later" || got.Title != "tidy the notes" {
		t.Errorf("draft beside a prompt: %q, %+v", got.Title, got.Draft)
	}
	if removed, err := e.o.SaveDraft(bg, s.ID, "", nil); err != nil || removed.Title != "tidy the notes" {
		t.Errorf("removed after turns: %+v, %v", removed, err)
	}

	// Not in an archived session.
	if _, err := e.o.SaveDraft(bg, s.ID, "more", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.o.Archive(bg, s.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.o.SaveDraft(bg, s.ID, "x", nil); CodeOf(err) != CodeConflict {
		t.Errorf("save in an archived session: %v", err)
	}
	if _, err := e.o.SendDraft(bg, s.ID, "send-3"); CodeOf(err) != CodeConflict {
		t.Errorf("send in an archived session: %v", err)
	}
	if _, err := e.o.SaveDraft(bg, "nope", "x", nil); CodeOf(err) != CodeNotFound {
		t.Errorf("unknown session: %v", err)
	}
}

func TestDelete(t *testing.T) {
	t.Parallel()
	e := newEnv(t, true)
	kept := e.create(CreateSessionParams{Prompt: "hi"})
	e.waitTurn(kept.ID, 1)
	s := e.create(CreateSessionParams{Prompt: "write a.txt", Mode: "auto", Workspace: WorkspaceParams{Kind: model.WorkspaceWorktree}})
	e.waitTurn(s.ID, 1)
	// Deleting stops a turn that is running, and writes nothing after.
	e.prompt(s.ID, "slow", "")
	e.waitFor("turn 2 to start", func() bool { return len(e.turns(s.ID)) == 2 })
	_, indexSeq, _ := e.st.Changes(bg, model.IndexStream, 0)
	_, streamSeq, _ := e.st.Changes(bg, model.SessionStream(s.ID), 0)

	if err := e.o.Delete(bg, s.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.Session(bg, s.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("session still stored: %v", err)
	}
	if ts := e.turns(s.ID); len(ts) != 0 {
		t.Errorf("turns left: %d", len(ts))
	}
	if _, err := os.Stat(s.Workspace.Path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("worktree still exists: %v", err)
	}
	if refs := run(t, e.dir, "git", "for-each-ref", "refs/ra/cp/"+s.ID+"/"); refs != "" {
		t.Errorf("checkpoint refs left: %s", refs)
	}
	time.Sleep(300 * time.Millisecond) // past the item flush interval
	// The stream keeps counting, and holds only the removal.
	evs, last, err := e.st.Changes(bg, model.SessionStream(s.ID), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].Type != model.EvSessionRemoved || evs[0].ID != s.ID || last <= streamSeq || evs[0].Seq != last {
		t.Errorf("session stream after %d: last %d, %+v", streamSeq, last, evs)
	}
	evs, _, _ = e.st.Changes(bg, model.IndexStream, indexSeq)
	// The usage limits the fake reports as the turn starts are the account's,
	// and may land after indexSeq.
	evs = slices.DeleteFunc(evs, func(ev model.Event) bool { return ev.Type == model.EvLimitsUpserted })
	if len(evs) != 1 || evs[0].Type != model.EvSessionRemoved || evs[0].ID != s.ID {
		t.Errorf("index events = %+v", evs)
	}
	if _, err := e.o.Prompt(bg, s.ID, "more", nil, "", false); CodeOf(err) != CodeNotFound {
		t.Errorf("prompt deleted session: %v", err)
	}
	if err := e.o.Delete(bg, s.ID, false); CodeOf(err) != CodeNotFound {
		t.Errorf("delete twice: %v", err)
	}
	if sessions, _ := e.st.Sessions(bg); len(sessions) != 1 || sessions[0].ID != kept.ID {
		t.Errorf("sessions = %+v", sessions)
	}
	e.prompt(kept.ID, "again", "")
	e.waitTurn(kept.ID, 2)
}

func TestRecoverAfterCrash(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	now := time.Now().UTC()
	sess := &model.Session{ID: store.NewID(), ProjectID: e.proj.ID, Harness: "fake", Mode: "ask",
		Workspace: model.Workspace{Kind: model.WorkspaceRoot, Path: e.dir}, Status: model.SessionAwaitingApproval,
		NativeID: "fake-crashed", Title: "crashed", CreatedAt: now}
	turn := &model.Turn{ID: store.NewID(), SessionID: sess.ID, N: 1, Status: model.TurnRunning, StartedAt: now}
	mk := func(order int64, kind model.ItemKind, st model.ItemStatus) *model.Item {
		return &model.Item{ID: store.NewID(), SessionID: sess.ID, TurnID: turn.ID, Order: order, Kind: kind, Status: st}
	}
	user, msg := mk(1, model.ItemUserMessage, model.ItemCompleted), mk(2, model.ItemAssistantMessage, model.ItemInProgress)
	tool, ap := mk(3, model.ItemToolCall, model.ItemPending), mk(4, model.ItemApproval, model.ItemPending)
	queued := mk(5, model.ItemUserMessage, model.ItemQueued)
	queued.TurnID = ""
	tool.Tool = &model.ToolCall{Name: "Write", Kind: model.ToolEdit}
	ap.Approval = &model.Approval{ToolItemID: tool.ID, Title: "Write x", Options: []model.ApprovalOption{{ID: "allow", Label: "Allow", Kind: model.OptionAllowOnce}}}
	// An idle session must not get a restart notice; its background tasks
	// ended with the agent.
	idle := &model.Session{ID: store.NewID(), ProjectID: e.proj.ID, Harness: "fake", Status: model.SessionIdle, CreatedAt: now,
		BackgroundTasks: []model.BackgroundTask{{ID: "b1", Kind: model.BackgroundCommand, Description: "Watch the build"}}}
	_, err := e.st.Write(bg, func(w *store.W) error {
		for _, s := range []*model.Session{sess, idle} {
			if err := w.PutSession(s); err != nil {
				return err
			}
		}
		if err := w.PutTurn(turn); err != nil {
			return err
		}
		for _, it := range []*model.Item{user, msg, tool, ap, queued} {
			if err := w.PutItem(it); err != nil {
				return err
			}
		}
		return w.SetItemCount(sess.ID, 5)
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := e.o.Recover(bg); err != nil {
		t.Fatal(err)
	}

	got := e.session(sess.ID)
	if got.Status != model.SessionIdle || got.ItemCount != 6 || !got.Unread {
		t.Errorf("session = %s, %d items, unread %v", got.Status, got.ItemCount, got.Unread)
	}
	if tr := e.turns(sess.ID)[0]; tr.Status != model.TurnInterrupted || tr.EndedAt == nil {
		t.Errorf("turn = %+v", tr)
	}
	want := map[string]model.ItemStatus{
		user.ID: model.ItemCompleted, msg.ID: model.ItemCompleted, tool.ID: model.ItemFailed, // never ran
		ap.ID: model.ItemExpired, queued.ID: model.ItemCancelled,
	}
	items := e.items(sess.ID)
	if len(items) != 6 {
		t.Fatalf("items = %s", kinds(items))
	}
	for _, it := range items[:5] {
		if it.Status != want[it.ID] {
			t.Errorf("%s item is %s, want %s", it.Kind, it.Status, want[it.ID])
		}
	}
	if n := items[5]; n.Kind != model.ItemNotice || n.Order != 6 || !strings.Contains(n.Text, "Server restarted") {
		t.Errorf("notice = %+v", n)
	}
	if got := e.session(idle.ID); got.Status != model.SessionIdle || len(e.items(idle.ID)) != 0 || len(got.BackgroundTasks) != 0 || got.Unread {
		t.Errorf("idle session = %s, %d items, background %v, unread %v", got.Status, len(e.items(idle.ID)), got.BackgroundTasks, got.Unread)
	}

	// The session works again: the next turn is 2, resuming the native session.
	e.prompt(sess.ID, "are you there", "")
	if tr := e.waitTurn(sess.ID, 2); tr.Status != model.TurnCompleted {
		t.Errorf("turn 2 = %+v", tr)
	}
	if got := e.session(sess.ID); got.NativeID != "fake-crashed" {
		t.Errorf("native id = %s", got.NativeID)
	}
	// Recovering again is harmless.
	if err := e.o.Recover(bg); err != nil {
		t.Fatal(err)
	}
	if n := len(byKind(e.items(sess.ID), model.ItemNotice)); n != 1 {
		t.Errorf("notices = %d", n)
	}
}

func fileStats(files []gitx.FileStat) string {
	var out []string
	for _, f := range files {
		out = append(out, string(f.Status)+" "+f.Path)
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

func TestWorktreeDiffAndRevert(t *testing.T) {
	t.Parallel()
	e := newEnv(t, true)
	s := e.create(CreateSessionParams{Mode: "auto", Prompt: "write new.txt", Workspace: WorkspaceParams{Kind: model.WorkspaceWorktree}})
	ws := s.Workspace.Path
	if s.Workspace.Kind != model.WorkspaceWorktree || !strings.HasPrefix(s.Workspace.Branch, "ra/write-new-txt-") || ws == e.dir {
		t.Fatalf("workspace = %+v", s.Workspace)
	}
	if b := gitx.CurrentBranch(bg, ws); b != s.Workspace.Branch {
		t.Errorf("worktree branch = %s", b)
	}
	t1 := e.waitTurn(s.ID, 1)
	e.prompt(s.ID, "write a.txt", "")
	t2 := e.waitTurn(s.ID, 2)

	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(ws, name))
		if err != nil {
			return "<missing>"
		}
		return string(b)
	}
	if read("new.txt") != "hello from fake\n" || read("a.txt") != "hello from fake\n" {
		t.Fatalf("turns did not write files: %q %q", read("new.txt"), read("a.txt"))
	}
	if _, err := os.Stat(filepath.Join(e.dir, "new.txt")); err == nil {
		t.Error("worktree session wrote into the main checkout")
	}

	d1, err := e.o.TurnDiff(bg, t1.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := fileStats(d1.Files); got != "added new.txt" || d1.From != t1.CheckpointBefore || d1.To != t1.CheckpointAfter ||
		!strings.Contains(d1.Patch, "+hello from fake") || d1.Truncated {
		t.Errorf("turn 1 diff = %s %+v", got, d1)
	}
	d2, err := e.o.TurnDiff(bg, t2.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := fileStats(d2.Files); got != "modified a.txt" || d2.Files[0].Additions != 1 || d2.Files[0].Deletions != 1 {
		t.Errorf("turn 2 diff = %+v", d2.Files)
	}
	sd, err := e.o.SessionDiff(bg, s.ID, []string{"a.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if got := fileStats(sd.Files); got != "added new.txt, modified a.txt" || sd.From != t1.CheckpointBefore {
		t.Errorf("session diff = %s from %s", got, sd.From)
	}
	if strings.Contains(sd.Patch, "new.txt") || !strings.Contains(sd.Patch, "-original") {
		t.Errorf("path-filtered patch = %q", sd.Patch)
	}

	if _, err := e.o.Revert(bg, s.ID, 9); CodeOf(err) != CodeNotFound {
		t.Errorf("revert unknown turn: %v", err)
	}
	files, err := e.o.Revert(bg, s.ID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if got := fileStats(files); got != "modified a.txt" || read("a.txt") != "original\n" || read("new.txt") != "hello from fake\n" {
		t.Errorf("revert to turn 2 = %s; a=%q new=%q", got, read("a.txt"), read("new.txt"))
	}
	files, err = e.o.Revert(bg, s.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := fileStats(files); got != "added new.txt" || read("new.txt") != "<missing>" || read("a.txt") != "original\n" {
		t.Errorf("revert to turn 1 = %s; a=%q new=%q", got, read("a.txt"), read("new.txt"))
	}
	notices := byKind(e.items(s.ID), model.ItemNotice)
	if len(notices) != 2 || notices[1].Text != "Reverted 1 file(s) to their state before turn 1." {
		t.Errorf("notices = %+v", notices)
	}
	// The main checkout and its index are untouched.
	if b, _ := os.ReadFile(filepath.Join(e.dir, "a.txt")); string(b) != "original\n" {
		t.Errorf("main a.txt = %q", b)
	}
	if st := run(t, e.dir, "git", "status", "--porcelain"); st != "" {
		t.Errorf("main checkout dirty: %s", st)
	}

	// The agent is told about the revert on the next prompt.
	e.prompt(s.ID, "continue", "")
	e.waitTurn(s.ID, 3)
	msgs := byKind(e.items(s.ID), model.ItemAssistantMessage)
	if last := msgs[len(msgs)-1].Text; !strings.Contains(last, "reverted to their state before turn 1") || !strings.HasSuffix(last, "continue") {
		t.Errorf("turn 3 reply = %q", last)
	}
}

func TestRevertRejectedForRootWorkspace(t *testing.T) {
	t.Parallel()
	e := newEnv(t, true)
	s := e.create(CreateSessionParams{Mode: "auto", Prompt: "write new.txt"})
	e.waitTurn(s.ID, 1)
	if _, err := e.o.Revert(bg, s.ID, 1); CodeOf(err) != CodeInvalid {
		t.Errorf("revert root workspace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "new.txt")); err != nil {
		t.Errorf("file was reverted in the user's checkout: %v", err)
	}
	// Diffs still work for root sessions.
	d, err := e.o.SessionDiff(bg, s.ID, nil)
	if err != nil || fileStats(d.Files) != "added new.txt" {
		t.Errorf("session diff = %+v, %v", d, err)
	}
}

// installed skips probing (which would run the test binary with --version).
type installed struct{ harness.Harness }

func (h installed) Probe(context.Context) model.HarnessInfo {
	return model.HarnessInfo{ID: h.ID(), Name: h.ID(), Installed: true, AuthOK: true, DefaultMode: "default"}
}

// TestClaudeTranscript drives the orchestrator with a recorded Claude Code
// session (see internal/harness/claude/testdata).
func TestClaudeTranscript(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ws := filepath.Join(root, "claude-rec/ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	exe, env := replaytest.Command(t, "../harness/claude/testdata/write.ndjson", root)
	e := newEnvAt(t, ws, false, installed{claude.New(config.Command{Command: exe, Env: env})})

	s := e.create(CreateSessionParams{Harness: "claude", Prompt: "Create a file hello.txt containing the word hi. Then reply with one short sentence."})
	ap := e.pendingApproval(s.ID)
	if ap.Approval.Title != "Write hello.txt" {
		t.Errorf("approval = %+v", ap.Approval)
	}
	if err := e.o.Respond(bg, s.ID, ap.ID, harness.Response{OptionID: "allow"}, "r1"); err != nil {
		t.Fatal(err)
	}
	turn := e.waitTurn(s.ID, 1)
	if turn.Status != model.TurnCompleted || turn.Usage == nil || turn.Usage.CostUSD <= 0 {
		t.Errorf("turn = %+v", turn)
	}

	items := e.items(s.ID)
	if got := kinds(items); got != "user_message,tool_call,approval,assistant_message" {
		t.Fatalf("items = %s", got)
	}
	tool, approval, msg := items[1], items[2], items[3]
	if tool.Status != model.ItemCompleted || tool.Tool.Title != "Write hello.txt" || !strings.HasPrefix(tool.Tool.Output, "File created") {
		t.Errorf("tool = %s %+v", tool.Status, tool.Tool)
	}
	if approval.Status != model.ItemResolved || approval.Approval.ToolItemID != tool.ID {
		t.Errorf("approval = %s %+v", approval.Status, approval.Approval)
	}
	if msg.Status != model.ItemCompleted || msg.Text != "Created `hello.txt` containing \"hi\" in the working directory." {
		t.Errorf("message = %s %q", msg.Status, msg.Text)
	}
	checkOrder(t, items, e.turns(s.ID))
	if sess := e.session(s.ID); sess.NativeID != "470b4231-674a-4c66-adc6-09afc9506634" || sess.Mode != "default" || sess.Status != model.SessionIdle {
		t.Errorf("session = %+v", sess)
	}
}

func TestClaudeBackgroundTask(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ws := filepath.Join(root, "claude-rec/ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	exe, env := replaytest.Command(t, "../harness/claude/testdata/background.ndjson", root)
	e := newEnvAt(t, ws, false, installed{claude.New(config.Command{Command: exe, Env: env})})

	s := e.create(CreateSessionParams{Harness: "claude", Prompt: "Run the shell command `sleep 5 && echo done` with the Bash tool's " +
		"run_in_background option, then reply with just: started. When it finishes, reply with just: finished."})
	if turn := e.waitTurn(s.ID, 2); turn.Status != model.TurnCompleted {
		t.Errorf("turn 2 = %+v", turn)
	}
	items := e.items(s.ID)
	if got := kinds(items); got != "user_message,tool_call,assistant_message,notice,assistant_message" {
		t.Fatalf("items = %s", got)
	}
	turns := e.turns(s.ID)
	if items[3].TurnID != turns[1].ID || items[3].Text != "Background task finished: Sleep 5 seconds then echo done" || items[4].Text != "finished" {
		t.Errorf("turn 2 = %q, %q", items[3].Text, items[4].Text)
	}
	checkOrder(t, items, turns)
	if sess := e.session(s.ID); len(sess.BackgroundTasks) != 0 {
		t.Errorf("background tasks = %v", sess.BackgroundTasks)
	}
}

func TestClaudeBackgroundAgent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ws := filepath.Join(root, "claude-rec/ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	exe, env := replaytest.Command(t, "../harness/claude/testdata/background-agent.ndjson", root)
	e := newEnvAt(t, ws, false, installed{claude.New(config.Command{Command: exe, Env: env})})

	s := e.create(CreateSessionParams{Harness: "claude", Prompt: "Do exactly this, in order. 1) Use the Agent tool with " +
		"run_in_background set to true and subagent_type general-purpose, giving it this task: 'Run the shell command `sleep 10 && ls` " +
		"with the Bash tool, then report the output.' 2) Run the shell command `sleep 6` yourself with the Bash tool (not in the " +
		"background). 3) Reply with just: started. Later, when the agent reports back, reply with just the file names it listed."})
	e.waitTurn(s.ID, 2)
	items, turns := e.items(s.ID), e.turns(s.ID)
	if got := kinds(items); got != "user_message,tool_call,tool_call,tool_call,assistant_message,assistant_message,notice,assistant_message" {
		t.Fatalf("items = %s", got)
	}
	// The subagent's command outlived turn 1, and finished in its place.
	sub := items[3]
	if sub.Tool.Title != "sleep 10 && ls" || sub.Status != model.ItemCompleted || sub.Tool.Output != "alpha.txt" ||
		sub.TurnID != turns[0].ID || sub.ParentItemID != items[1].ID {
		t.Errorf("subagent's command = %q %s %q, turn %q, parent %q", sub.Tool.Title, sub.Status, sub.Tool.Output, sub.TurnID, sub.ParentItemID)
	}
	if items[6].Text != "Background task finished: List files after short sleep" || items[7].Text != "alpha.txt" {
		t.Errorf("turn 2 = %q, %q", items[6].Text, items[7].Text)
	}
	checkOrder(t, items, turns)
}

func TestUnarchive(t *testing.T) {
	e := newEnv(t, true)
	s := e.create(CreateSessionParams{Mode: "auto", Prompt: "write kept.txt", Workspace: WorkspaceParams{Kind: model.WorkspaceWorktree}})
	e.waitTurn(s.ID, 1)
	run(t, s.Workspace.Path, "git", "add", "-A")
	run(t, s.Workspace.Path, "git", "commit", "-q", "-m", "kept")

	// Not archived: nothing to do.
	if got, err := e.o.Unarchive(bg, s.ID); err != nil || got.Archived {
		t.Fatalf("unarchive an active session: %+v, %v", got, err)
	}
	if err := e.o.Archive(bg, s.ID, true); err != nil {
		t.Fatal(err)
	}
	got, err := e.o.Unarchive(bg, s.ID)
	if err != nil || got.Archived || e.session(s.ID).Archived {
		t.Fatalf("unarchived: %+v, %v", got, err)
	}
	// Its worktree is back on its branch, with what was committed there.
	if b := gitx.CurrentBranch(bg, s.Workspace.Path); b != s.Workspace.Branch {
		t.Fatalf("worktree on %q, want %q", b, s.Workspace.Branch)
	}
	if _, err := os.Stat(filepath.Join(s.Workspace.Path, "kept.txt")); err != nil {
		t.Fatal(err)
	}
	// It takes prompts again, and the agent picks up its conversation.
	e.prompt(s.ID, "write more.txt", "")
	if turn := e.waitTurn(s.ID, 2); turn.Status != model.TurnCompleted {
		t.Fatalf("turn 2: %+v", turn)
	}
	if _, err := os.Stat(filepath.Join(s.Workspace.Path, "more.txt")); err != nil {
		t.Fatal(err)
	}

	// Without its branch, it stays archived.
	if err := e.o.Archive(bg, s.ID, true); err != nil {
		t.Fatal(err)
	}
	run(t, e.dir, "git", "branch", "-D", s.Workspace.Branch)
	if _, err := e.o.Unarchive(bg, s.ID); CodeOf(err) != CodeConflict || !e.session(s.ID).Archived {
		t.Fatalf("unarchive without the branch: %v", err)
	}

	// Nor without its project.
	other := e.create(CreateSessionParams{Prompt: "hi"})
	e.waitTurn(other.ID, 1)
	if err := e.o.Archive(bg, other.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := e.o.RemoveProject(bg, e.proj.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.o.Unarchive(bg, other.ID); CodeOf(err) != CodeConflict {
		t.Fatalf("unarchive without the project: %v", err)
	}
	if _, err := e.o.Unarchive(bg, "missing"); CodeOf(err) != CodeNotFound {
		t.Fatalf("unarchive a missing session: %v", err)
	}
}

// reopenHarness is the fake with a mode it takes only as it starts, as
// Cursor's Yolo, a flag of its command; it sends the options each runtime
// opens with.
type reopenHarness struct {
	fake.Harness
	opened chan harness.OpenOptions
}

func (h reopenHarness) Probe(ctx context.Context) model.HarnessInfo {
	info := h.Harness.Probe(ctx)
	info.Modes = append(info.Modes, model.Choice{ID: "yolo", Name: "Yolo"})
	return info
}

func (h reopenHarness) Open(ctx context.Context, o harness.OpenOptions) (harness.Runtime, error) {
	h.opened <- o
	rt, err := h.Harness.Open(ctx, o)
	if err != nil {
		return nil, err
	}
	return reopenRuntime{rt, o.Mode == "yolo"}, nil
}

type reopenRuntime struct {
	harness.Runtime
	yolo bool
}

func (r reopenRuntime) SetMode(ctx context.Context, mode string) error {
	if (mode == "yolo") != r.yolo {
		return harness.ErrReopen
	}
	return r.Runtime.SetMode(ctx, mode)
}

func (reopenRuntime) SetModel(context.Context, string, string) error {
	return harness.ErrReopen
}

// A mode the agent takes only as it starts stops it, and the next prompt
// resumes the session in it; not during a turn, which stopping would end.
func TestSetModeReopens(t *testing.T) {
	t.Parallel()
	h := reopenHarness{opened: make(chan harness.OpenOptions, 4)}
	e := newEnvAt(t, t.TempDir(), false, h)
	s := e.create(CreateSessionParams{Mode: "ask", Prompt: "hi"})
	e.waitTurn(s.ID, 1)
	if o := <-h.opened; o.Mode != "ask" {
		t.Errorf("first open: mode %q", o.Mode)
	}

	if err := e.o.SetMode(bg, s.ID, "yolo"); err != nil {
		t.Fatal(err)
	}
	if sess := e.session(s.ID); sess.Mode != "yolo" || sess.Status != model.SessionIdle {
		t.Errorf("session = %s, %s", sess.Mode, sess.Status)
	}
	e.prompt(s.ID, "again", "")
	if turn := e.waitTurn(s.ID, 2); turn.Status != model.TurnCompleted {
		t.Errorf("turn 2 = %s", turn.Status)
	}
	if o := <-h.opened; o.Mode != "yolo" || o.ResumeID != "fake-"+s.ID {
		t.Errorf("reopened: mode %q, resume %q", o.Mode, o.ResumeID)
	}

	e.prompt(s.ID, "slow reply with many words", "")
	e.waitFor("streaming", func() bool { return len(byKind(e.items(s.ID), model.ItemAssistantMessage)) == 3 })
	if err := e.o.SetMode(bg, s.ID, "ask"); CodeOf(err) != CodeConflict {
		t.Errorf("during a turn: %v", err)
	}
	if turn := e.waitTurn(s.ID, 3); turn.Status != model.TurnCompleted {
		t.Errorf("turn 3 = %s", turn.Status)
	}
	if m := e.session(s.ID).Mode; m != "yolo" {
		t.Errorf("mode = %s", m)
	}
	select {
	case o := <-h.opened:
		t.Errorf("opened again: %+v", o)
	default:
	}
}
