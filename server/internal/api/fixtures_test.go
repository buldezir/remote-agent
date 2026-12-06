package api

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"remote-agent/internal/fsbrowse"
	"remote-agent/internal/gitx"
	"remote-agent/internal/model"
	"remote-agent/internal/orchestrator"
)

var update = flag.Bool("update", false, "rewrite protocol/fixtures")

// Golden frames shared with the Swift client tests (apple/RAKit). They are
// generated from the Go types so the two sides cannot drift silently.
func fixtures() map[string]any {
	t0 := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(5 * time.Second)
	exit, signalled := 0, 129
	sess := &model.Session{
		ID: "s1", ProjectID: "p1", Harness: "claude", Model: "sonnet", Effort: "high", Mode: "default",
		Workspace: model.Workspace{Kind: model.WorkspaceWorktree, Path: "/w/s1", Branch: "ra/fix-tests", BaseRef: "main", AgentPath: "/w/s1/.claude/worktrees/fix"},
		Status:    model.SessionAwaitingApproval, NativeID: "n1", Title: "Fix the tests", CustomTitle: true, Unread: true, CreatedAt: t0, UpdatedAt: t1,
		Context:   &model.ContextUsage{Used: 52000, Window: 200000},
		ModelInfo: &model.ModelInfo{ID: "claude-sonnet-5-5", Name: "Sonnet 5.5", Effort: "high"},
		Draft: &model.Draft{Text: "Then update the changelog", Images: []model.ImageRef{
			{ID: "3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f8091a2b.jpg", MimeType: "image/jpeg", Width: 800, Height: 600, Size: 65536}}},
		BackgroundTasks: []model.BackgroundTask{
			{ID: "b1", Kind: model.BackgroundCommand, Description: "Watch the release run"},
			{ID: "a1", Kind: model.BackgroundAgent, Description: "Explore the protocol"},
		},
		ForkedFrom: &model.ForkedFrom{SessionID: "s0", Turn: 3}, HandoffFrom: "Claude Code",
		PullRequest: &model.PullRequest{Forge: "github", Number: 42, Title: "Fix the flaky tests", URL: "https://github.com/acme/app/pull/42",
			State: model.PullRequestOpen, Head: "ra/fix-tests", Base: "main", Checks: model.ChecksFailing, Review: model.ReviewChangesRequested},
	}
	archived := &model.Session{ID: "s2", ProjectID: "p1", Harness: "codex", Workspace: model.Workspace{Kind: model.WorkspaceRoot, Path: "/Users/me/projects/app"},
		Status: model.SessionIdle, Title: "Flaky tests", Archived: true, CreatedAt: t0, UpdatedAt: t0}
	turn := &model.Turn{ID: "t1", SessionID: "s1", N: 1, Status: model.TurnCompleted, CheckpointBefore: "aaa", CheckpointAfter: "bbb",
		Usage: &model.Usage{InputTokens: 10, OutputTokens: 20, CacheReadTokens: 5, CostUSD: 0.0123}, ForkPoint: "msg-1", StartedAt: t0, EndedAt: &t1}
	item := func(id string, order int64, kind model.ItemKind, st model.ItemStatus) *model.Item {
		return &model.Item{ID: id, SessionID: "s1", TurnID: "t1", Order: order, Kind: kind, Status: st, CreatedAt: t0, UpdatedAt: t1}
	}
	user := item("i1", 1, model.ItemUserMessage, model.ItemCompleted)
	user.Text = "Fix the failing tests"
	user.Images = []model.ImageRef{{ID: "9f2c3a7d8e1b4c5a6f7e8d9c0b1a2f3e4d5c6b7a8f9e0d1c2b3a4f5e6d7c8b9a.png", MimeType: "image/png", Width: 1170, Height: 2532, Size: 482113}}
	reasoning := item("i2", 2, model.ItemReasoning, model.ItemCompleted)
	reasoning.Text = "Let me look at the test output."
	tool := item("i3", 3, model.ItemToolCall, model.ItemCompleted)
	tool.Tool = &model.ToolCall{Name: "Bash", Kind: model.ToolExecute, Title: "go test ./...", Input: json.RawMessage(`{"command":"go test ./..."}`), Output: "ok", ExitCode: &exit}
	tool.Images = []model.ImageRef{{ID: "0a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f9.webp", MimeType: "image/webp", Size: 20480}}
	assistant := item("i4", 4, model.ItemAssistantMessage, model.ItemInProgress)
	assistant.Text = "All **tests** pass now.\n\n```go\nfunc x() {}\n```\n\n![Screenshot](rad-image:5e6d7c8b9a0f1e2d3c4b5a69788796a5b4c3d2e1f0a9b8c7d6e5f4a3b2c1d0e9.png)"
	assistant.Images = []model.ImageRef{{ID: "5e6d7c8b9a0f1e2d3c4b5a69788796a5b4c3d2e1f0a9b8c7d6e5f4a3b2c1d0e9.png", MimeType: "image/png", Width: 2880, Height: 1800, Size: 1048576}}
	approval := item("i5", 5, model.ItemApproval, model.ItemPending)
	approval.Approval = &model.Approval{ToolItemID: "i3", ToolName: "Write", Title: "Write main.go", Input: json.RawMessage(`{"file_path":"main.go"}`),
		Options: []model.ApprovalOption{{ID: "allow", Label: "Allow", Kind: model.OptionAllowOnce}, {ID: "allow_session", Label: "Allow all edits this session", Kind: model.OptionAllowSession}, {ID: "deny", Label: "Deny", Kind: model.OptionDeny}}}
	question := item("i6", 6, model.ItemApproval, model.ItemResolved)
	question.Approval = &model.Approval{Title: "Claude has a question", Special: model.SpecialQuestion,
		Questions: []model.Question{
			{Question: "Which DB?", Header: "DB", Options: []model.QuestionOption{{Label: "SQLite", Description: "embedded"}, {Label: "Postgres"}}},
			{Question: "Which port?", Options: []model.QuestionOption{{Label: "7421"}, {Label: "7499"}}, OptionsOnly: true},
		},
		Options:  []model.ApprovalOption{{ID: "allow", Label: "Submit", Kind: model.OptionAllowOnce}, {ID: "deny", Label: "Skip", Kind: model.OptionDeny}},
		Decision: &model.Decision{OptionID: "allow", Answers: map[string]string{"Which DB?": "SQLite", "Which port?": "7421"}, At: t1}}
	planApproval := item("i7", 7, model.ItemApproval, model.ItemCancelled)
	planApproval.Approval = &model.Approval{Title: "Ready to code?", Special: model.SpecialPlan, PlanText: "1. Do it",
		Options: []model.ApprovalOption{{ID: "allow", Label: "Yes", Kind: model.OptionAllowOnce}, {ID: "deny", Label: "Keep planning", Kind: model.OptionDeny}}}
	plan := item("i8", 8, model.ItemPlan, model.ItemCompleted)
	plan.Plan = &model.Plan{Entries: []model.PlanEntry{{Content: "Run tests", Status: "completed"}, {Content: "Fix bug", Status: "in_progress"}}}
	notice := item("i9", 9, model.ItemNotice, model.ItemCompleted)
	notice.Text = "Reverted 2 file(s) to their state before turn 1."
	errItem := item("i10", 10, model.ItemError, model.ItemCompleted)
	errItem.Text = "Agent exited: signal: killed"
	sub := item("i11", 11, model.ItemAssistantMessage, model.ItemCompleted)
	sub.ParentItemID, sub.Text = "i3", "sub-agent text"
	fiveHourReset, weekReset := t0.Add(3*time.Hour), t0.Add(4*24*time.Hour)
	limitItem := item("i12", 12, model.ItemError, model.ItemCompleted)
	limitItem.Text = "Claude Code's 5-hour limit is reached; it resets at 15:00 UTC."
	limitItem.Limit = &model.UsageWindow{ID: "five_hour", Label: "5h", UsedPercent: 100, ResetsAt: &fiveHourReset, WindowMinutes: 300}
	report := item("i13", 13, model.ItemUserMessage, model.ItemCompleted)
	report.Text = "@[Fix the docs](session:s3) finished."
	report.Report = &model.Report{SessionID: "s3", Title: "Fix the docs", Status: model.TurnCompleted}
	limits := &model.UsageLimits{Harness: "claude", Windows: []model.UsageWindow{
		{ID: "five_hour", Label: "5h", UsedPercent: 100, ResetsAt: &fiveHourReset, WindowMinutes: 300},
		{ID: "weekly", Label: "week", UsedPercent: 61, ResetsAt: &weekReset, WindowMinutes: 10080},
	}, Limited: true, ResetsAt: &fiveHourReset, Plan: "Max", Overage: true, UpdatedAt: t1}

	stream := model.SessionStream("s1")
	var evs []model.Event
	seq := int64(0)
	add := func(e model.Event) {
		seq++
		e.Stream, e.Seq, e.TS = stream, seq, t1
		evs = append(evs, e)
	}
	add(model.Event{Type: model.EvSessionUpserted, Session: sess})
	add(model.Event{Type: model.EvTurnUpserted, Turn: turn})
	for _, it := range []*model.Item{user, reasoning, tool, assistant, approval, question, planApproval, plan, notice, errItem, sub, limitItem, report} {
		add(model.Event{Type: model.EvItemUpserted, Item: it})
	}
	add(model.Event{Type: "future.event", ID: "x"}) // clients must ignore unknown types

	proj := &model.Project{ID: "p1", Path: "/Users/me/projects/app", Name: "app", IsGitRepo: true, CreatedAt: t0}
	index := []model.Event{
		{Stream: model.IndexStream, Seq: 1, Type: model.EvProjectUpserted, Project: proj, TS: t0},
		{Stream: model.IndexStream, Seq: 2, Type: model.EvSessionUpserted, Session: sess, TS: t1},
		{Stream: model.IndexStream, Seq: 3, Type: model.EvProjectRemoved, ID: "p0", TS: t1},
		{Stream: model.IndexStream, Seq: 4, Type: model.EvLimitsUpserted, Limits: limits, TS: t1},
	}

	return map[string]any{
		"response_session_commands.json": response{ID: json.RawMessage("8"), Result: map[string]any{"commands": []model.Command{
			{Name: "compact", Description: "Summarize the conversation"},
			{Name: "skill:prototype", Description: "Prototype to answer a design question", Kind: "skill", Scope: "user"},
		}}},
		"notification_events_session.json": notification{"events", eventsParams{stream, evs}},
		"notification_events_index.json":   notification{"events", eventsParams{model.IndexStream, index}},
		"notification_synchronized.json":   notification{"synchronized", syncParams{stream, seq, true}},
		"notification_resync.json":         notification{"resync", streamParams{stream}},
		"response_error.json":              response{ID: json.RawMessage("7"), Error: &rpcError{Code: "conflict", Message: "approval is no longer pending"}},
		"response_subscribe.json":          response{ID: json.RawMessage("3"), Result: subscribeResult{Stream: stream, Seq: seq}},
		"response_harness_list.json": response{ID: json.RawMessage("4"), Result: map[string]any{"harnesses": []model.HarnessInfo{
			{ID: "claude", Name: "Claude Code", Protocol: "claude", Installed: true, Version: "2.1.295", AuthOK: true,
				Models: []model.Choice{{ID: "sonnet", Name: "Sonnet 5.5", Description: "Fast",
					Efforts: []model.Choice{{ID: "low", Name: "Low"}, {ID: "high", Name: "High"}}}},
				Efforts:     []model.Choice{{ID: "low", Name: "Low"}, {ID: "medium", Name: "Medium"}, {ID: "high", Name: "High"}},
				Modes:       []model.Choice{{ID: "default", Name: "Ask"}},
				DefaultMode: "default", Commands: []model.Command{{Name: "compact", Description: "Free up context by summarizing the conversation so far"}},
				Caps: model.HarnessCaps{Resume: true, Interrupt: true, SetMode: true, FreeModel: true, ModelSelect: true,
					Update: true, Login: true, OneShot: true, Steer: true, Import: true}},
			{ID: "codex", Name: "Codex", Protocol: "codex", Installed: true, Version: "0.161.0", Hint: "Not logged in: run `codex login` on this machine"},
		}}},
		"response_fs_list.json": response{ID: json.RawMessage("5"), Result: fsbrowse.Listing{Path: "/Users/me/projects", Parent: "/Users/me",
			Entries: []fsbrowse.Entry{{Name: "app", Path: "/Users/me/projects/app", IsGitRepo: true}, {Name: "notes", Path: "/Users/me/projects/notes"}}}},
		"response_diff.json": response{ID: json.RawMessage(`"d1"`), Result: orchestrator.Diff{From: "aaa", To: "bbb",
			Files: []gitx.FileStat{{Path: "main.go", Status: gitx.Modified, Additions: 3, Deletions: 1}, {Path: "new.go", OldPath: "old.go", Status: gitx.Renamed}, {Path: "logo.png", Status: gitx.Added, Binary: true}},
			Patch: "diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n@@ -1,2 +1,4 @@\n package main\n-func a() {}\n+func a() { b() }\n+func b() {}\n+\n", Truncated: false}},
		"response_session.json": response{ID: json.RawMessage("6"), Result: sess},
		"response_server_info.json": response{ID: json.RawMessage("1"), Result: serverInfoResult{
			serverInfo: serverInfo{ServerID: "srv1", Name: "studio", ProtocolVersion: model.ProtocolVersion, Version: "0.4.0"},
			Roots:      []string{"/Users/me/projects"}, DeviceID: "dev1", Terminal: true, Terminals: true, Drafts: true, Forks: true, ForkInWorktree: true, Commit: true, Search: true, Rename: true, Unarchive: true, Devices: true, ModelSwitch: true}},
		"response_server_settings.json": response{ID: json.RawMessage("8"), Result: model.ServerSettings{
			SystemAgent:  &model.AgentSpec{Harness: "claude", Model: "haiku", Effort: "low"},
			DefaultAgent: &model.AgentSpec{Harness: "codex", Model: "gpt-5.5", Effort: "high"}, TerminalTimeoutDays: 3}},
		"response_terminal_list.json": response{ID: json.RawMessage("18"), Result: model.TerminalList{TimeoutDays: 7, Terminals: []model.TerminalInfo{
			{SessionID: "s1", StartedAt: t0, LastInputAt: t1, ExpiresAt: t1.Add(7 * 24 * time.Hour)}}}},
		"response_device_list.json": response{ID: json.RawMessage("20"), Result: model.DeviceList{Devices: []model.Device{
			{ID: "dev1", Name: "Studio Mac", CreatedAt: t0, LastSeenAt: &t1, Current: true},
			{ID: "dev2", Name: "Work iPhone", CreatedAt: t1}}}},
		"response_pairing_link.json": response{ID: json.RawMessage("21"), Result: model.PairingLink{
			Link: "remoteagent://pair?code=k3Jd9xQ2mZ7pLw4v&name=studio&url=http%3A%2F%2F100.64.0.7%3A7421&url=http%3A%2F%2F192.168.1.20%3A7421&v=1",
			Name: "studio", Code: "k3Jd9xQ2mZ7pLw4v", URLs: []string{"http://100.64.0.7:7421", "http://192.168.1.20:7421"}, ExpiresAt: t0.Add(10 * time.Minute)}},
		"response_terminal_close_all.json": response{ID: json.RawMessage("19"), Result: map[string]int{"closed": 2}},
		"response_check_update.json": response{ID: json.RawMessage("9"), Result: model.UpdateInfo{
			Current: "0.11.0", Latest: "0.12.0", URL: "https://github.com/buldezir/remote-agent/releases/tag/v0.12.0",
			Available: true, Via: "app", Busy: []string{"Fix the tests"}}},
		"response_task.json": response{ID: json.RawMessage("10"), Result: model.Task{
			ID: "k1", Kind: model.TaskLogin, Harness: "claude", Status: model.TaskRunning,
			Output: "$ claude auth login\nIf the browser didn't open, visit: https://claude.com/cai/oauth/authorize?code=true\nPaste code here if prompted >",
			URL:    "https://claude.com/cai/oauth/authorize?code=true", Input: true, StartedAt: t0}},
		"response_task_list.json": response{ID: json.RawMessage("11"), Result: map[string]any{"tasks": []model.Task{
			{ID: "k2", Kind: model.TaskUpdateAgent, Harness: "codex", Status: model.TaskSucceeded, Output: "$ codex update\nCodex 0.163.0 → 0.164.0",
				Version: "0.164.0", StartedAt: t0, EndedAt: &t1},
			{ID: "k3", Kind: model.TaskUpdateServer, Status: model.TaskFailed, Output: "Downloading rad 0.12.0 (rad-linux-amd64.tar.gz)…",
				Error: "rad-linux-amd64.tar.gz doesn't match its checksum in SHA256SUMS", StartedAt: t0, EndedAt: &t1},
		}}},
		"response_commit_preview.json": response{ID: json.RawMessage("12"), Result: orchestrator.CommitPreview{
			Branch: "ra/fix-tests", Message: "Fix the flaky tests\n\nWait for the server before dialing.",
			Files:  []gitx.FileStat{{Path: "api_test.go", Status: gitx.Modified, Additions: 4, Deletions: 1}, {Path: "notes.md", Status: gitx.Added, Additions: 2}},
			Remote: "origin", Base: "main", Ahead: 1}},
		"response_commit_preview_default_branch.json": response{ID: json.RawMessage("16"), Result: orchestrator.CommitPreview{
			Branch: "main", Message: "Add notes", Files: []gitx.FileStat{{Path: "notes.md", Status: gitx.Added, Additions: 2}},
			Remote: "origin", NoPullRequest: "main is the repository's default branch: a pull request needs a branch of its own"}},
		"response_task_commit.json": response{ID: json.RawMessage("13"), Result: model.Task{
			ID: "k4", Kind: model.TaskCommit, SessionID: "s1", Status: model.TaskSucceeded,
			Steps: []model.TaskStep{
				{ID: "commit", Title: "Commit", Status: model.StepSkipped, Detail: "Nothing to commit"},
				{ID: "push", Title: "Push to origin", Status: model.StepSucceeded, Detail: "ra/fix-tests → origin"},
				{ID: "pull_request", Title: "Open a pull request", Status: model.StepSucceeded, Detail: "#12 Fix the flaky tests"},
			},
			Output: "$ git push --set-upstream origin ra/fix-tests\nbranch 'ra/fix-tests' set up to track 'origin/ra/fix-tests'.\n$ gh pr create --head ra/fix-tests --title 'Fix the flaky tests' --body-file - --base main\nhttps://github.com/me/app/pull/12",
			URL:    "https://github.com/me/app/pull/12", StartedAt: t0, EndedAt: &t1}},
		"response_session_importable.json": response{ID: json.RawMessage("14"), Result: map[string]any{"sessions": []model.ImportableSession{
			{ID: "5b0e7c1a-2f4d-4c8e-9a61-3d7f2b8e4c90", Title: "Fix the flaky login test", Messages: 12, UpdatedAt: t1, Active: true},
			{ID: "9e8d7c6b-5a49-4382-a1b0-c9d8e7f6a5b4", Title: "Add a changelog", Messages: 2, UpdatedAt: t0},
		}}},
		"response_session_search.json": response{ID: json.RawMessage("15"), Result: model.SearchResults{Results: []model.SearchResult{
			{Session: sess, ItemID: "i4", ItemKind: model.ItemAssistantMessage, Matches: 2, Snippet: []model.SnippetPart{
				{Text: "All "}, {Text: "tests", Match: true}, {Text: " pass now. func x() {}"}}},
			{Session: archived, Snippet: []model.SnippetPart{{Text: "Flaky "}, {Text: "tests", Match: true}}},
		}, More: true, Indexing: true}},
		"response_branches.json": response{ID: json.RawMessage("17"), Result: map[string]any{
			"branches": []string{"main", "ra/fix-tests", "feature/login"}, "current": "main",
			"worktrees": []model.WorktreeInfo{
				{Path: "/Users/me/.local/share/remote-agent/worktrees/p1/s1", Branch: "ra/fix-tests"},
				{Path: "/Users/me/projects/app/.claude/worktrees/spike"},
			}}},
		"terminal_attached.json": model.TerminalMessage{Type: "attached", ID: "5f0c2a9e1b7d3c48", Offset: 262130, Reset: true, Cols: 80, Rows: 24},
		"terminal_resize.json":   model.TerminalMessage{Type: "resize", Cols: 120, Rows: 40},
		"terminal_exit.json":     model.TerminalMessage{Type: "exit", ExitCode: &signalled},
		"terminal_error.json":    model.TerminalMessage{Type: "error", Code: "gone", Message: "the shell has ended"},
		"http_pair_response.json": pairResponse{serverInfo: serverInfo{ServerID: "srv1", Name: "studio", ProtocolVersion: model.ProtocolVersion, Version: "dev"},
			Token: "0123abcd", DeviceID: "dev1"},
	}
}

func TestFixtures(t *testing.T) {
	dir := filepath.Join("..", "..", "..", "protocol", "fixtures")
	for name, v := range fixtures() {
		got, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, '\n')
		path := filepath.Join(dir, name)
		if *update {
			os.MkdirAll(dir, 0o755)
			if err := os.WriteFile(path, got, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%s: %v (run go test ./internal/api -update)", name, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s is stale; run go test ./internal/api -update and update the Swift client if needed", name)
		}
		// Every event in a notification must decode back into model.Event.
		var n struct {
			Params struct {
				Events []model.Event `json:"events"`
			} `json:"params"`
		}
		if err := json.Unmarshal(want, &n); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
