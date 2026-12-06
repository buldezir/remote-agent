package codex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"remote-agent/internal/config"
	"remote-agent/internal/harness"
	"remote-agent/internal/harness/replaytest"
	"remote-agent/internal/model"
)

func TestMain(m *testing.M) {
	replaytest.Main()
	os.Exit(m.Run())
}

func TestReplayShellCommandWithApproval(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "codex-rec/ws")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	exe, env := replaytest.Command(t, "testdata/run.ndjson", root)
	h := New(config.Command{Command: exe, Env: env})
	diag := filepath.Join(t.TempDir(), "diag.ndjson")
	rt, err := h.Open(context.Background(), harness.OpenOptions{SessionID: "local", Cwd: cwd, Mode: "untrusted",
		Instructions: "Show images as Markdown.", DiagPath: diag, MCP: &harness.MCPServer{URL: "http://127.0.0.1:7421/v1/mcp", Token: "secret-token"}})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_, sent := replaytest.Diag(t, diag)
	if i := slices.IndexFunc(sent, func(f map[string]any) bool { return f["method"] == "thread/start" }); i < 0 ||
		sent[i]["params"].(map[string]any)["developerInstructions"] != "Show images as Markdown." {
		t.Errorf("thread/start lacks the instructions: %v", sent)
	} else if cfg := fmt.Sprint(sent[i]["params"].(map[string]any)["config"]); cfg !=
		"map[mcp_servers.rad:map[bearer_token_env_var:RAD_MCP_TOKEN tool_timeout_sec:3700 url:http://127.0.0.1:7421/v1/mcp]]" {
		t.Errorf("config = %s, want rad's MCP server, with its token in the environment", cfg)
	}
	const threadID = "01a11df1-fdad-7021-bc6b-dfdb9956398c"
	if rt.NativeID() != threadID {
		t.Errorf("NativeID() = %q", rt.NativeID())
	}

	turn := replaytest.RunTurn(t, rt, "Use a shell command to create hello.txt containing hi, then reply with one short sentence.",
		func(harness.ApprovalEvent) string { return "allow" })

	if ev, ok := turn.Events[0].(harness.NativeID); !ok || ev.ID != threadID {
		t.Errorf("first event = %#v, want NativeID", turn.Events[0])
	}

	const command = `printf 'hi\n' > hello.txt` // parsed from `/bin/zsh -lc "..."`
	if len(turn.Approvals) != 1 {
		t.Fatalf("approvals = %d, want 1", len(turn.Approvals))
	}
	ap := turn.Approvals[0].Approval
	if ap.ToolName != "shell" || ap.Title != command || ap.ToolItemID != "exec-b9f3b878-8469-4a2f-985c-c60d6302c2e9" {
		t.Errorf("approval = %+v", ap)
	}
	var opts []string
	for _, o := range ap.Options {
		opts = append(opts, o.ID)
	}
	// availableDecisions has no acceptForSession, so there is no session-wide option.
	if !slices.Equal(opts, []string{"allow", "deny"}) {
		t.Errorf("options = %v", opts)
	}

	tools := turn.ItemsOf(model.ItemToolCall)
	if len(tools) != 1 {
		t.Fatalf("tool calls = %+v", tools)
	}
	tool := tools[0]
	if tool.Status != model.ItemCompleted || tool.Tool.Name != "shell" || tool.Tool.Kind != model.ToolExecute || tool.Tool.Title != command {
		t.Errorf("tool = %s %+v", tool.Status, tool.Tool)
	}
	if tool.Tool.ExitCode == nil || *tool.Tool.ExitCode != 0 {
		t.Errorf("exit code = %v", tool.Tool.ExitCode)
	}
	var states []model.ItemStatus
	for _, ev := range turn.Events {
		if ie, ok := ev.(harness.ItemEvent); ok && ie.Item.ID == tool.ID {
			states = append(states, ie.Item.Status)
		}
	}
	if want := []model.ItemStatus{model.ItemInProgress, model.ItemPending, model.ItemCompleted}; !slices.Equal(states, want) {
		t.Errorf("tool states = %v, want %v", states, want)
	}

	var texts []string
	for _, m := range turn.ItemsOf(model.ItemAssistantMessage) {
		if m.Status != model.ItemCompleted {
			t.Errorf("message %q is %s", m.Text, m.Status)
		}
		texts = append(texts, m.Text)
	}
	if want := []string{"I’ll create the requested file now.", "Created `hello.txt` containing `hi`."}; !slices.Equal(texts, want) {
		t.Errorf("assistant messages = %q, want %q", texts, want)
	}
	// The user's own message is not echoed back as an item.
	if n := len(turn.ItemsOf(model.ItemUserMessage)); n != 0 {
		t.Errorf("user messages = %d", n)
	}

	end := turn.End
	if end.Status != model.TurnCompleted || end.Error != "" {
		t.Errorf("turn end = %+v", end)
	}
	// A fork after the turn goes through it.
	if end.ForkPoint != "01a11df1-ff10-75d3-baed-536d1128d96b" {
		t.Errorf("fork point = %q", end.ForkPoint)
	}
	if u := end.Usage; u == nil || u.InputTokens != 29281 || u.OutputTokens != 129 || u.CacheReadTokens != 25600 {
		t.Errorf("usage = %+v", end.Usage)
	}
	want := []harness.ContextUsage{{Used: 14687, Window: 258400}, {Used: 14723, Window: 258400}}
	if got, want := turn.ModelInfos(), []harness.ModelInfo{{ID: "gpt-5.6-sol", Effort: "medium"}}; !slices.Equal(got, want) {
		t.Errorf("model = %v, want %v", got, want)
	}
	if got := turn.Contexts(); !slices.Equal(got, want) {
		t.Errorf("context = %v, want %v", got, want)
	}

	replaytest.CloseClean(t, rt)
}

func TestReplayCompact(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "codex-rec/ws")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	exe, env := replaytest.Command(t, "testdata/compact.ndjson", root)
	diag := filepath.Join(t.TempDir(), "diag.ndjson")
	rt, err := New(config.Command{Command: exe, Env: env}).Open(context.Background(),
		harness.OpenOptions{SessionID: "local", Cwd: cwd, Mode: "auto", Effort: "low", DiagPath: diag})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	replaytest.RunTurn(t, rt, "Reply with just OK.", nil)

	turn := replaytest.RunTurn(t, rt, "/compact", nil)
	_, sent := replaytest.Diag(t, diag)
	if last := sent[len(sent)-1]; last["method"] != "thread/compact/start" ||
		last["params"].(map[string]any)["threadId"] != "01a1268e-bdd8-7131-bc09-d641db40ad9e" {
		t.Errorf("sent %v, want thread/compact/start", last)
	}
	if len(turn.Keys) != 1 || turn.Items[turn.Keys[0]].Kind != model.ItemNotice || turn.Items[turn.Keys[0]].Text != "Context compacted" {
		t.Errorf("items = %v, want the notice", turn.Items)
	}
	if c := turn.Contexts(); !slices.Equal(c, []harness.ContextUsage{{Used: 4695, Window: 258400}}) {
		t.Errorf("context = %v, want the size after compacting", c)
	}
	if turn.End.Status != model.TurnCompleted {
		t.Errorf("end = %+v", turn.End)
	}
	replaytest.CloseClean(t, rt)
}

// TestReplayFork replays a fork's first turn: Codex copied the thread it
// was given into a new one, through the given turn, and goes on from there.
func TestReplayFork(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "codex-fork/ws")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	exe, env := replaytest.Command(t, "testdata/fork.ndjson", root)
	diag := filepath.Join(t.TempDir(), "diag.ndjson")
	rt, err := New(config.Command{Command: exe, Env: env}).Open(context.Background(), harness.OpenOptions{SessionID: "local", Cwd: cwd,
		Mode: "auto", Model: "gpt-6-luna", Effort: "low", ResumeID: "01a18f38-e752-7043-a080-f16a53d65767", Fork: true,
		ForkAt: "01a18f38-e784-7600-93cd-5055c9f7b559", DiagPath: diag})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_, sent := replaytest.Diag(t, diag)
	i := slices.IndexFunc(sent, func(f map[string]any) bool { return f["method"] == "thread/fork" })
	if i < 0 {
		t.Fatalf("sent %v, want thread/fork", sent)
	}
	params := sent[i]["params"].(map[string]any)
	if params["threadId"] != "01a18f38-e752-7043-a080-f16a53d65767" || params["lastTurnId"] != "01a18f38-e784-7600-93cd-5055c9f7b559" ||
		params["cwd"] != cwd || params["model"] != "gpt-6-luna" {
		t.Errorf("thread/fork params = %v", params)
	}
	if rt.NativeID() != "01a18f39-1b91-74d1-9c80-56fe029f7d2a" {
		t.Errorf("NativeID() = %q, want the new thread's", rt.NativeID())
	}

	turn := replaytest.RunTurn(t, rt, "Without using any tools: list every request I have made to you in this conversation, in one short sentence.", nil)
	msgs := turn.ItemsOf(model.ItemAssistantMessage)
	if len(msgs) != 1 || msgs[0].Text != "You asked me to create `note.txt` containing `alpha`, then to list every request in this conversation without using tools." {
		t.Errorf("reply = %+v", msgs)
	}
	if turn.End.Status != model.TurnCompleted || turn.End.ForkPoint != "01a18f39-1bc6-7383-827b-2e95baa725d9" {
		t.Errorf("end = %+v", turn.End)
	}
	replaytest.CloseClean(t, rt)
}

func TestSplitAnswer(t *testing.T) {
	labels := []string{"Red", "Red, dark", "Blue"}
	for a, want := range map[string][]string{
		"Blue":                  {"Blue"},
		"Blue, Red":             {"Blue", "Red"},
		"Red, dark":             {"Red, dark"},
		"Red, dark, Blue":       {"Red, dark", "Blue"},
		"Blue, teal, not green": {"Blue", "teal, not green"},
		"teal, not green":       {"teal, not green"},
	} {
		if got := splitAnswer(a, labels); !slices.Equal(got, want) {
			t.Errorf("splitAnswer(%q) = %q, want %q", a, got, want)
		}
	}
}

// A prompt steered into a turn goes to Codex with turn/steer, for the turn
// that runs: Codex reads it before its next model call, during a command or
// while it writes its reply, and the turn goes on.
func TestReplaySteer(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "codex-rec/ws")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	exe, env := replaytest.Command(t, "testdata/steer.ndjson", root)
	h := New(config.Command{Command: exe, Env: env})
	diag := filepath.Join(t.TempDir(), "diag.ndjson")
	rt, err := h.Open(context.Background(), harness.OpenOptions{SessionID: "local", Cwd: cwd, Mode: "full", Effort: "low", DiagPath: diag})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := rt.(harness.Steerer).Steer(context.Background(), harness.Input{Text: "early"}); !errors.Is(err, harness.ErrNoTurn) {
		t.Fatalf("steer without a turn: %v", err)
	}
	isTool := func(ev harness.Event) bool {
		it, ok := ev.(harness.ItemEvent)
		return ok && it.Item.Kind == model.ItemToolCall
	}
	isText := func(ev harness.Event) bool {
		it, ok := ev.(harness.ItemEvent)
		return ok && it.Item.Kind == model.ItemAssistantMessage && it.Item.Status == model.ItemInProgress && it.Item.Text != ""
	}
	last := func(turn *replaytest.Turn) string {
		msgs := turn.ItemsOf(model.ItemAssistantMessage)
		return msgs[len(msgs)-1].Text
	}

	tool := replaytest.SteerTurn(t, rt, "Run the shell command `sleep 6 && echo first` with your shell tool. Then reply with just the word: done.",
		isTool, "Also end your reply with the word: banana.", false)
	if tool.End.Status != model.TurnCompleted || last(tool) != "done banana" {
		t.Errorf("steered during a command: %+v, last reply %q", tool.End, last(tool))
	}
	reply := replaytest.SteerTurn(t, rt, "Without using any tools, write a 100-word story about a lighthouse.",
		isText, "Now reply with just the word: banana.", false)
	if reply.End.Status != model.TurnCompleted || last(reply) != "banana" {
		t.Errorf("steered during the reply: %+v, last reply %q", reply.End, last(reply))
	}
	stopped := replaytest.SteerTurn(t, rt, "Without using any tools, write a 400-word story about a lighthouse.",
		isText, "Now reply with just the word: banana.", true)
	if stopped.End.Status != model.TurnInterrupted {
		t.Errorf("stopped after steering: %+v", stopped.End)
	}
	replaytest.CloseClean(t, rt)

	_, sent := replaytest.Diag(t, diag)
	var steers []any
	for _, f := range sent {
		if f["method"] == "turn/steer" {
			steers = append(steers, f["params"])
		}
	}
	want := map[string]any{"threadId": "01a18f92-16c3-78c2-9f0d-9111b9f171d3", "expectedTurnId": "01a18f92-183a-7e90-ba95-04dcf867ef55",
		"input": []any{map[string]any{"type": "text", "text": "Also end your reply with the word: banana."}}}
	if len(steers) != 3 || !reflect.DeepEqual(steers[0], want) {
		t.Errorf("turn/steer params = %v", steers)
	}
}

// Codex takes the approval policy with each turn, so a turn that started
// asking still asks after the mode changed to Full access. The adapter
// answers for it: the request waiting as the mode changes, and those after.
func TestReplayFullAccessMidTurn(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		switchAt   bool // change to Full access at the approval
	}{{"switched", "untrusted", true}, {"already full", "full", false}} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cwd := filepath.Join(root, "codex-rec/ws")
			if err := os.MkdirAll(cwd, 0o755); err != nil {
				t.Fatal(err)
			}
			exe, env := replaytest.Command(t, "testdata/run.ndjson", root)
			diag := filepath.Join(t.TempDir(), "diag.ndjson")
			rt, err := New(config.Command{Command: exe, Env: env}).Open(context.Background(),
				harness.OpenOptions{SessionID: "local", Cwd: cwd, Mode: tc.mode, DiagPath: diag})
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := rt.Prompt(ctx, harness.Input{Text: "Create hello.txt."}); err != nil {
				t.Fatal(err)
			}
			var asked []string
			var resolved []harness.ApprovalResolved
		loop:
			for {
				select {
				case ev := <-rt.Events():
					switch ev := ev.(type) {
					case harness.ApprovalEvent:
						asked = append(asked, ev.ID)
						if !tc.switchAt {
							t.Fatalf("asked in Full access: %+v", ev.Approval)
						}
						if err := rt.SetMode(ctx, "full"); err != nil {
							t.Fatal(err)
						}
					case harness.ApprovalResolved:
						resolved = append(resolved, ev)
					case harness.TurnEnded:
						if ev.Status != model.TurnCompleted {
							t.Errorf("turn = %+v", ev)
						}
						break loop
					}
				case <-ctx.Done():
					t.Fatal("timed out")
				}
			}
			if tc.switchAt && len(asked) != 1 {
				t.Fatalf("asked %d times, want once", len(asked))
			}
			var want []harness.ApprovalResolved
			for _, id := range asked {
				want = append(want, harness.ApprovalResolved{ID: id, OptionID: "allow"})
			}
			if !slices.Equal(resolved, want) {
				t.Errorf("resolved = %v, want %v", resolved, want)
			}
			if err := rt.Respond(ctx, "req-1", harness.Response{OptionID: "deny"}); err == nil {
				t.Error("answered a request twice")
			}
			replaytest.CloseClean(t, rt)
			_, sent := replaytest.Diag(t, diag)
			var replies []string
			for _, f := range sent {
				if f["method"] == nil && f["result"] != nil {
					replies = append(replies, fmt.Sprint(f["result"]))
				}
			}
			if !slices.Contains(replies, "map[decision:accept]") {
				t.Errorf("replies = %v, want the command accepted", replies)
			}
		})
	}
}

// The picker's modes: Yolo, Plan and Auto, Yolo first.
func TestModes(t *testing.T) {
	h := New(config.Command{Command: "/nonexistent/codex"})
	info := h.Probe(context.Background())
	var ids []string
	for _, m := range info.Modes {
		ids = append(ids, m.ID)
		if _, ok := presets[m.ID]; !ok {
			t.Errorf("mode %s has no preset", m.ID)
		}
	}
	if !slices.Equal(ids, []string{"full", "plan", "auto"}) || info.DefaultMode != "full" || info.AgentDefaultMode() != "auto" {
		t.Errorf("modes = %v, default %s, agents' %s", ids, info.DefaultMode, info.AgentDefaultMode())
	}

	r := &runtime{model: "gpt-6.1-sol", effort: "high"}
	plan := map[string]any{"mode": "plan", "settings": map[string]any{"model": "gpt-6.1-sol", "reasoning_effort": "high"}}
	off := map[string]any{"mode": "default", "settings": map[string]any{"model": "gpt-6.1-sol", "reasoning_effort": "high"}}
	for _, tc := range []struct {
		mode     string
		planned  bool
		approval string
		reviewer string
		collab   any
	}{
		{"plan", false, "on-request", "user", plan},
		{"auto", true, "on-request", "auto_review", off}, // the turn after a plan's leaves it
		{"auto", false, "on-request", "auto_review", nil},
		{"full", true, "never", "user", off},
		{"full", false, "never", "user", nil},
	} {
		p := r.modeParams(presets[tc.mode], tc.planned, r.model, r.effort)
		if p["approvalPolicy"] != tc.approval || p["approvalsReviewer"] != tc.reviewer || !reflect.DeepEqual(p["collaborationMode"], tc.collab) {
			t.Errorf("%s (after plan: %v): %v", tc.mode, tc.planned, p)
		}
	}
}

// Plan mode needs Codex's experimental fields, and the thread starts read-only.
func TestReplayPlanMode(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "codex-rec/ws")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	exe, env := replaytest.Command(t, "testdata/run.ndjson", root)
	diag := filepath.Join(t.TempDir(), "diag.ndjson")
	rt, err := New(config.Command{Command: exe, Env: env}).Open(context.Background(),
		harness.OpenOptions{SessionID: "local", Cwd: cwd, Mode: "plan", DiagPath: diag})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	replaytest.RunTurn(t, rt, "Plan hello.txt.", func(harness.ApprovalEvent) string { return "allow" })
	replaytest.CloseClean(t, rt)
	_, sent := replaytest.Diag(t, diag)
	params := func(method string) map[string]any {
		for _, f := range sent {
			if f["method"] == method {
				return f["params"].(map[string]any)
			}
		}
		t.Fatalf("no %s in %v", method, sent)
		return nil
	}
	if got := fmt.Sprint(params("initialize")["capabilities"]); got != "map[experimentalApi:true]" {
		t.Errorf("capabilities = %s", got)
	}
	if p := params("thread/start"); p["sandbox"] != "read-only" || p["approvalsReviewer"] != "user" {
		t.Errorf("thread/start = %v", p)
	}
	// The model is the one thread/start answered with.
	if got := fmt.Sprint(params("turn/start")["collaborationMode"]); got != "map[mode:plan settings:map[model:gpt-5.6-sol]]" {
		t.Errorf("collaborationMode = %s", got)
	}
}
