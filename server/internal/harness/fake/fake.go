// Package fake is a scripted in-process harness for tests and UI development.
//
// Prompt keywords drive behavior:
//
//	"approve"  request approval before a tool call
//	"question" ask a multiple-choice question
//	"write <file>" write <file> in the cwd (used by git tests)
//	"fail"     end the turn with an error
//	"slow"     stream slowly (2s), so interrupts can be tested
//	"screenshot" run a tool that returns an image
//	"tools"    run a long run of mixed tool calls, as an agent at work does:
//	           commands, reads, a search, a fetch and edits, with thinking
//	           between them and a test that fails before it passes ("slow"
//	           makes each call take a second and a half)
//	"picture"  write picture-<turn>.png in the cwd and show it in the reply,
//	           as a Markdown image with its path, as agents are told to
//	"markdown" reply with Markdown: lists, a code block, a quote and a table
//	"background [duration]" leave a task running in the background (5s by
//	           default), then start a turn of its own to report on it
//	"logout"   fail the turn as an agent whose login expired does
//	"enter worktree [name]" move into a worktree of its own, as Claude's
//	           EnterWorktree does: .claude/worktrees/<name> (fake by default),
//	           on the branch worktree-<name>; "exit worktree" moves back
//	"limit"    fail the turn on its plan's 5-hour limit, which the next turn
//	           starts afresh
//	"limits <n>" set the 5-hour limit's use to n%
//	"delegate" start a session with rad's MCP tools (start_session), which
//	           reports back when its turn ends; "delegate and wait" waits
//	           for it with wait_for_session instead (delegate.go)
//
// Its plan's usage limits are an account's, which every turn reports, using
// a little more of them (limits.go).
//
// A prompt steered into a turn (Steer) cuts the reply short at its next
// word, as an agent reads one after its tool call, and the turn goes on to
// answer it: "Steered: <prompt>".
//
// As the system agent, it names sessions after their first words; its update
// and login commands are scripts (maintenance.go).
//
// "/compact" stands in for an agent's compaction: a notice, and less context
// in use.
//
// The reply counts the images attached to the prompt. A fork's first reply
// names the conversation and the point it was forked from, and so does the
// first reply of a session picked up from its terminal sessions (import.go).
package fake

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"remote-agent/internal/gitx"
	"remote-agent/internal/harness"
	"remote-agent/internal/model"
)

type Harness struct{}

func (Harness) SupportsCommands() bool { return true }

func (Harness) SupportsFork() bool { return true }

func (Harness) ID() string { return "fake" }

func (Harness) Probe(context.Context) model.HarnessInfo {
	return model.HarnessInfo{
		ID: "fake", Name: "Fake (scripted)", Protocol: "fake", Installed: true, AuthOK: true, Version: "1",
		Models:      []model.Choice{{ID: "echo", Name: "Echo"}},
		Efforts:     []model.Choice{harness.EffortChoice("low", ""), harness.EffortChoice("medium", ""), harness.EffortChoice("high", "")},
		Modes:       []model.Choice{{ID: "ask", Name: "Ask"}, {ID: "auto", Name: "Auto"}},
		DefaultMode: "ask",
		Commands:    []model.Command{harness.Compact},
		Caps:        model.HarnessCaps{Resume: true, Interrupt: true, SetMode: true, Steer: true},
	}
}

func (Harness) Open(ctx context.Context, o harness.OpenOptions) (harness.Runtime, error) {
	id := o.ResumeID
	if id == "" || o.Fork {
		id = "fake-" + o.SessionID
	}
	r := &runtime{opts: o, id: id, events: make(chan harness.Event, 256), mode: o.Mode, approvals: map[string]chan harness.Response{},
		done: make(chan struct{})}
	r.events <- harness.NativeID{ID: id}
	// Like Codex: only an id, which clients name from the harness's model list.
	effort := o.Effort
	if effort == "" {
		effort = "medium"
	}
	r.events <- harness.ModelInfo{ID: "echo", Effort: effort}
	return r, nil
}

type runtime struct {
	opts      harness.OpenOptions
	id        string
	events    chan harness.Event
	mu        sync.Mutex
	mode      string
	cancel    context.CancelFunc
	approvals map[string]chan harness.Response
	n         int
	closed    bool
	done      chan struct{} // closed with the runtime
	tasks     []model.BackgroundTask
	worktree  string   // the worktree it moved to; "" in the cwd
	steers    []string // prompts steered into the turn, not yet answered
	steerable bool     // a prompt's turn runs, which takes steered prompts
}

// dir is the folder the fake works in.
func (r *runtime) dir() string { return cmp.Or(r.worktree, r.opts.Cwd) }

func (r *runtime) NativeID() string { return r.id }
func (r *runtime) Commands(context.Context) ([]model.Command, error) {
	commands := []model.Command{harness.Compact, {Name: "skill:prototype", Description: "Prototype to answer a design question", Kind: "skill", Scope: "user"},
		{Name: "skill:ask-guide", Description: "Ask which workflow fits the task", Kind: "skill", Scope: "user"}}
	// Enough matches to exercise scrolling and filtering in the composer.
	for i := 1; i <= 12; i++ {
		commands = append(commands, model.Command{Name: fmt.Sprintf("skill:example-%02d", i), Description: "Ask for an example to explore a design question", Kind: "skill", Scope: "project"})
	}
	return commands, nil
}

func (r *runtime) Events() <-chan harness.Event { return r.events }

func (r *runtime) emit(e harness.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.events <- e
	}
}

func (r *runtime) Prompt(ctx context.Context, in harness.Input) error {
	for _, img := range in.Images {
		if _, err := os.Stat(img.Path); err != nil {
			return fmt.Errorf("attached image: %w", err)
		}
	}
	r.mu.Lock()
	if r.cancel != nil {
		r.mu.Unlock()
		return fmt.Errorf("turn already running")
	}
	tctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.n++
	n := r.n
	r.mu.Unlock()
	if _, ok := in.Command(harness.Compact.Name); ok {
		go r.compact(tctx, n)
	} else {
		r.mu.Lock()
		r.steerable = true
		r.mu.Unlock()
		go r.turn(tctx, n, in.Text, len(in.Images))
	}
	return nil
}

func (r *runtime) compact(ctx context.Context, n int) {
	status := model.TurnCompleted
	select {
	case <-ctx.Done():
		status = model.TurnInterrupted
	case <-time.After(500 * time.Millisecond):
		r.emitItem(model.Item{ID: fmt.Sprintf("t%d-compact", n), Kind: model.ItemNotice, Status: model.ItemCompleted, Text: "Context compacted"})
		r.emit(harness.ContextUsage{Used: 5000})
	}
	r.mu.Lock()
	r.cancel = nil
	r.mu.Unlock()
	r.emit(harness.TurnEnded{Status: status})
}

func (r *runtime) turn(ctx context.Context, n int, text string, images int) {
	end := func(st model.TurnStatus, errMsg string) {
		r.mu.Lock()
		r.cancel, r.steers, r.steerable = nil, nil, false
		r.mu.Unlock()
		// Only the first turn reports the window, like Claude before its first result.
		var window int64
		if n == 1 {
			window = 200000
		}
		r.emit(harness.ContextUsage{Used: int64(30000 * n), Window: window})
		r.emit(harness.TurnEnded{Status: st, Error: errMsg, Usage: &model.Usage{InputTokens: int64(len(text)), OutputTokens: 42},
			ForkPoint: fmt.Sprintf("%s#%d", r.id, n)})
	}
	delay := 30 * time.Millisecond
	if strings.Contains(text, "slow") {
		delay = 200 * time.Millisecond
	}
	key := func(s string) string { return fmt.Sprintf("t%d-%s", n, s) }

	r.emit(harness.ItemEvent{Item: model.Item{ID: key("think"), Kind: model.ItemReasoning, Status: model.ItemCompleted, Text: "Considering: " + text}})

	limits, hit := useLimits(text)
	r.emit(harness.UsageLimits{Limits: limits})
	if hit != nil {
		r.mu.Lock()
		r.cancel, r.steers, r.steerable = nil, nil, false
		r.mu.Unlock()
		r.emit(harness.TurnEnded{Status: model.TurnFailed, Error: "You've hit your 5-hour limit", Limit: hit})
		return
	}

	if _, after, ok := strings.Cut(text, "enter worktree"); ok {
		name := "fake"
		if f := strings.Fields(after); len(f) > 0 && f[0] != "and" {
			name = f[0]
		}
		r.enterWorktree(ctx, key("enter"), name)
	}
	if strings.Contains(text, "exit worktree") {
		r.worktree = ""
		r.emitItem(model.Item{ID: key("exit"), Kind: model.ItemToolCall, Status: model.ItemCompleted,
			Tool: &model.ToolCall{Name: "ExitWorktree", Kind: model.ToolOther, Title: "ExitWorktree", Output: "Session is now back in " + r.opts.Cwd}})
		r.emit(harness.WorkdirChanged{Dir: r.opts.Cwd})
	}

	if strings.Contains(text, "approve") || strings.Contains(text, "write ") {
		file := "fake.txt"
		if _, after, ok := strings.Cut(text, "write "); ok && len(strings.Fields(after)) > 0 {
			file = strings.Fields(after)[0]
		}
		input, _ := json.Marshal(map[string]string{"file_path": file, "content": "hello from fake\n"})
		tool := model.Item{ID: key("tool"), Kind: model.ItemToolCall, Status: model.ItemPending,
			Tool: &model.ToolCall{Name: "Write", Kind: model.ToolEdit, Title: "Write " + file, Input: input, Paths: []string{file}}}
		r.emitItem(tool)
		if r.currentMode() != "auto" {
			resp, ok := r.ask(ctx, key("approval"), model.Approval{
				ToolItemID: tool.ID, ToolName: "Write", Title: "Write " + file, Input: input,
				Options: []model.ApprovalOption{
					{ID: "allow", Label: "Allow", Kind: model.OptionAllowOnce},
					{ID: "always", Label: "Allow for session", Kind: model.OptionAllowSession},
					{ID: "deny", Label: "Deny", Kind: model.OptionDeny},
				},
			})
			if !ok {
				tool.Status = model.ItemFailed
				r.emitItem(tool)
				end(model.TurnInterrupted, "")
				return
			}
			if resp.OptionID == "deny" {
				tool.Status = model.ItemFailed
				tool.Tool.Output = "denied: " + resp.Message
				r.emitItem(tool)
				r.emit(harness.ItemEvent{Item: model.Item{ID: key("msg"), Kind: model.ItemAssistantMessage, Status: model.ItemCompleted, Text: "OK, I won't."}})
				end(model.TurnCompleted, "")
				return
			}
		}
		tool.Status = model.ItemInProgress
		r.emitItem(tool)
		err := os.WriteFile(filepath.Join(r.dir(), file), []byte("hello from fake\n"), 0o644)
		tool.Status, tool.Tool.Output = model.ItemCompleted, "wrote "+file
		if err != nil {
			tool.Status, tool.Tool.Output = model.ItemFailed, err.Error()
		}
		r.emitItem(tool)
	}

	if strings.Contains(text, "question") {
		resp, ok := r.ask(ctx, key("q"), model.Approval{
			Title: "Pick a color", Special: model.SpecialQuestion,
			Questions: []model.Question{{Question: "Which color?", Header: "Color", Options: []model.QuestionOption{{Label: "Red"}, {Label: "Blue"}}}},
			Options:   []model.ApprovalOption{{ID: "submit", Label: "Submit", Kind: model.OptionAllowOnce}, {ID: "deny", Label: "Skip", Kind: model.OptionDeny}},
		})
		if !ok {
			end(model.TurnInterrupted, "")
			return
		}
		text += fmt.Sprintf(" (answer: %v)", resp.Answers)
	}

	if strings.Contains(text, "screenshot") {
		tool := model.Item{ID: key("shot"), Kind: model.ItemToolCall, Status: model.ItemCompleted,
			Tool: &model.ToolCall{Name: "screenshot", Kind: model.ToolOther, Title: "Take a screenshot", Output: "Captured the screen"}}
		if r.opts.Images != nil {
			if ref, err := r.opts.Images.PutBase64(base64.StdEncoding.EncodeToString(screenshot(n))); err == nil {
				tool.Images = []model.ImageRef{ref}
			}
		}
		r.emitItem(tool)
	}

	if strings.Contains(text, "delegate") {
		r.delegate(ctx, key, strings.Contains(text, "and wait"))
	}

	if strings.Contains(text, "tools") && !r.toolRun(ctx, key, delay) {
		end(model.TurnInterrupted, "")
		return
	}

	if _, after, ok := strings.Cut(text, "background"); ok {
		d := 5 * time.Second
		if f := strings.Fields(after); len(f) > 0 {
			if v, err := time.ParseDuration(f[0]); err == nil {
				d = v
			}
		}
		r.background(model.BackgroundTask{ID: key("job"), Kind: model.BackgroundCommand, Description: "Wait for the fake job"}, d)
	}

	if strings.Contains(text, "fail") {
		end(model.TurnFailed, "fake failure requested")
		return
	}
	if strings.Contains(text, "logout") {
		end(model.TurnFailed, "Invalid API key · Please run /login")
		return
	}

	reply := "Echo: " + text
	if images > 0 {
		reply = fmt.Sprintf("Echo (%d image(s)): %s", images, text)
	}
	if r.opts.Fork && n == 1 {
		reply = fmt.Sprintf("Forked %s at %s. %s", r.opts.ResumeID, r.opts.ForkAt, reply)
	} else if strings.HasPrefix(r.opts.ResumeID, "terminal-") && n == 1 {
		reply = fmt.Sprintf("Picked up %s. %s", r.opts.ResumeID, reply)
	}
	// Each reply streams word by word. A prompt steered in meanwhile cuts it
	// short and gets a reply of its own, after it; the turn ends once none
	// is left to answer.
	replies := []string{reply}
	for k := 0; ; k++ {
		if k == len(replies) {
			r.mu.Lock()
			steers := r.steers
			r.steers = nil
			if len(steers) == 0 {
				r.cancel, r.steerable = nil, false // from here, Steer finds no turn
			}
			r.mu.Unlock()
			if len(steers) == 0 {
				break
			}
			replies = append(replies, "Steered: "+strings.Join(steers, " / "))
		}
		msg := model.Item{ID: key("msg"), Kind: model.ItemAssistantMessage, Status: model.ItemInProgress}
		if k > 0 {
			msg.ID = key(fmt.Sprintf("msg%d", k))
		}
		for i, w := range strings.Fields(replies[k]) {
			select {
			case <-ctx.Done():
				msg.Status = model.ItemCompleted
				r.emit(harness.ItemEvent{Item: msg})
				end(model.TurnInterrupted, "")
				return
			case <-time.After(delay):
			}
			if i > 0 {
				msg.Text += " "
			}
			msg.Text += w
			r.emit(harness.ItemEvent{Item: msg})
			if r.steered() {
				break
			}
		}
		if k == 0 && strings.Contains(text, "markdown") {
			msg.Text += "\n\n" + sampleMarkdown
		}
		if k == 0 && strings.Contains(text, "picture") {
			path := filepath.Join(r.dir(), fmt.Sprintf("picture-%d.png", n))
			if err := os.WriteFile(path, screenshot(n), 0o644); err == nil {
				msg.Text += "\n\n![Picture](" + path + ")"
			}
		}
		msg.Status = model.ItemCompleted
		r.emit(harness.ItemEvent{Item: msg})
	}
	end(model.TurnCompleted, "")
}

// toolRun works through a run of tool calls, each in progress for a moment
// before it completes, as an agent fixing a test would. It reports false
// when the turn was interrupted.
func (r *runtime) toolRun(ctx context.Context, key func(string) string, delay time.Duration) bool {
	step := 250 * time.Millisecond
	if delay > 30*time.Millisecond {
		step = 1500 * time.Millisecond
	}
	code := func(n int) *int { return &n }
	input := func(v map[string]string) json.RawMessage {
		b, _ := json.Marshal(v)
		return b
	}
	calls := []model.Item{
		{Tool: &model.ToolCall{Name: "Bash", Kind: model.ToolExecute, Title: "git status --short", Input: input(map[string]string{"command": "git status --short"}),
			Output: " M main.go\n", ExitCode: code(0)}},
		{Tool: &model.ToolCall{Name: "Read", Kind: model.ToolRead, Title: "Read README.md", Paths: []string{"README.md"},
			Input: input(map[string]string{"file_path": "README.md"}), Output: "# Example\n\nA small server.\n"}},
		{Tool: &model.ToolCall{Name: "Grep", Kind: model.ToolSearch, Title: "Grep TODO", Input: input(map[string]string{"pattern": "TODO"}),
			Output: "main.go:12: // TODO: handle the error\n"}},
		{Tool: &model.ToolCall{Name: "WebFetch", Kind: model.ToolFetch, Title: "Fetch https://pkg.go.dev/errors",
			Input: input(map[string]string{"url": "https://pkg.go.dev/errors"}), Output: "Package errors implements functions to manipulate errors.\n"}},
		{Kind: model.ItemReasoning, Text: "The TODO is in main.go: the error from Load is dropped. Read it, then wrap the error and test it."},
		{Tool: &model.ToolCall{Name: "Read", Kind: model.ToolRead, Title: "Read main.go", Paths: []string{"main.go"},
			Input: input(map[string]string{"file_path": "main.go"}), Output: "package main\n\nfunc main() {\n\tLoad() // TODO: handle the error\n}\n"}},
		{Tool: &model.ToolCall{Name: "Edit", Kind: model.ToolEdit, Title: "Edit main.go", Paths: []string{"main.go"},
			Input: input(map[string]string{"file_path": "main.go", "old_string": "\tLoad() // TODO: handle the error", "new_string": "\tif err := Load(); err != nil {\n\t\tlog.Fatal(err)\n\t}"})}},
		{Tool: &model.ToolCall{Name: "Write", Kind: model.ToolEdit, Title: "Write main_test.go", Paths: []string{"main_test.go"},
			Input: input(map[string]string{"file_path": "main_test.go", "content": "package main\n\nfunc TestLoad(t *testing.T) {\n\tif err := Load(); err != nil {\n\t\tt.Fatal(err)\n\t}\n}\n"})}},
		{Status: model.ItemFailed, Tool: &model.ToolCall{Name: "Bash", Kind: model.ToolExecute, Title: "go test ./...", Input: input(map[string]string{"command": "go test ./..."}),
			Output: "# example\n./main_test.go:3:20: undefined: testing\nFAIL\texample [build failed]\n", ExitCode: code(1)}},
		{Tool: &model.ToolCall{Name: "Edit", Kind: model.ToolEdit, Title: "Edit main_test.go", Paths: []string{"main_test.go"},
			Input: input(map[string]string{"file_path": "main_test.go", "old_string": "package main\n", "new_string": "package main\n\nimport \"testing\"\n"})}},
		{Tool: &model.ToolCall{Name: "Bash", Kind: model.ToolExecute, Title: "go test ./...", Input: input(map[string]string{"command": "go test ./..."}),
			Output: "ok  \texample\t0.012s\n", ExitCode: code(0)}},
	}
	for i, it := range calls {
		it.ID = key(fmt.Sprintf("run%d", i))
		done := cmp.Or(it.Status, model.ItemCompleted)
		if it.Kind == "" {
			it.Kind = model.ItemToolCall
		}
		it.Status = model.ItemInProgress
		output := ""
		if it.Tool != nil {
			output, it.Tool.Output = it.Tool.Output, ""
		}
		r.emitItem(it)
		select {
		case <-ctx.Done():
			it.Status = model.ItemFailed
			r.emitItem(it)
			return false
		case <-time.After(step):
		}
		it.Status = done
		if it.Tool != nil {
			it.Tool.Output = output
		}
		r.emitItem(it)
	}
	return true
}

// steered reports whether a prompt was steered into the turn.
func (r *runtime) steered() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.steers) > 0
}

// Steer adds the prompt to the running turn, which answers it once the
// reply it streams gets to its next word.
func (r *runtime) Steer(_ context.Context, in harness.Input) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.steerable {
		return harness.ErrNoTurn
	}
	r.steers = append(r.steers, in.Text)
	return nil
}

// enterWorktree makes a worktree in the cwd's repo and moves into it, as
// Claude's EnterWorktree does.
func (r *runtime) enterWorktree(ctx context.Context, id, name string) {
	path, branch := filepath.Join(r.opts.Cwd, ".claude", "worktrees", name), "worktree-"+name
	tool := model.Item{ID: id, Kind: model.ItemToolCall, Status: model.ItemCompleted,
		Tool: &model.ToolCall{Name: "EnterWorktree", Kind: model.ToolOther, Title: "EnterWorktree",
			Output: "Created worktree at " + path + " on branch " + branch}}
	if err := gitx.AddWorktree(ctx, r.opts.Cwd, path, branch, ""); err != nil {
		tool.Status, tool.Tool.Output = model.ItemFailed, err.Error()
		r.emitItem(tool)
		return
	}
	r.emitItem(tool)
	r.worktree = path
	r.emit(harness.WorkdirChanged{Dir: path})
}

// sampleMarkdown is the reply to "markdown": the blocks the apps draw.
const sampleMarkdown = `## A heading

A paragraph with ` + "`inline code`" + `, **bold** and a [link](https://example.com).

1. First item
2. Second item
   - A nested bullet
   - Another one
3. Third item

- [x] A task done
- [ ] A task to do

` + "```swift" + `
let answer = 42
print("The answer is \(answer)")
` + "```" + `

> A quote.

| Name | Value |
| --- | --- |
| one | 1 |
| two | 2 |`

// background runs t for d, then, once no turn runs, starts a turn of its own
// to report on it, as Claude does.
func (r *runtime) background(t model.BackgroundTask, d time.Duration) {
	r.mu.Lock()
	r.tasks = append(r.tasks, t)
	tasks := slices.Clone(r.tasks)
	r.mu.Unlock()
	r.emit(harness.BackgroundTasks{Tasks: tasks})
	go func() {
		select {
		case <-r.done:
			return
		case <-time.After(d):
		}
		var n int
		for {
			r.mu.Lock()
			r.tasks = slices.DeleteFunc(r.tasks, func(x model.BackgroundTask) bool { return x.ID == t.ID })
			if r.cancel == nil {
				r.cancel = func() {} // the report is too short to interrupt
				r.n++
				n = r.n
			}
			tasks := slices.Clone(r.tasks)
			r.mu.Unlock()
			if n > 0 {
				r.emit(harness.BackgroundTasks{Tasks: tasks})
				break
			}
			select {
			case <-r.done:
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
		r.emit(harness.TurnStarted{Notice: "Background task finished: " + t.Description})
		r.emit(harness.ItemEvent{Item: model.Item{ID: fmt.Sprintf("t%d-msg", n), Kind: model.ItemAssistantMessage, Status: model.ItemCompleted,
			Text: "The fake job finished."}})
		r.mu.Lock()
		r.cancel = nil
		r.mu.Unlock()
		r.emit(harness.TurnEnded{Status: model.TurnCompleted})
	}()
}

// screenshot draws a 640×400 PNG that differs per turn.
func screenshot(n int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 640, 400))
	for y := 0; y < 400; y++ {
		for x := 0; x < 640; x++ {
			c := color.RGBA{uint8(x * 255 / 640), uint8(y * 255 / 400), uint8(n * 60), 255}
			if (x/40+y/40+n)%2 == 0 {
				c.R, c.G, c.B = c.R/2, c.G/2, c.B/2
			}
			img.Set(x, y, c)
		}
	}
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}

// emitItem sends a snapshot of it, since the turn keeps updating its ToolCall.
func (r *runtime) emitItem(it model.Item) {
	if it.Tool != nil {
		t := *it.Tool
		it.Tool = &t
	}
	r.emit(harness.ItemEvent{Item: it})
}

func (r *runtime) currentMode() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.mode
}

func (r *runtime) ask(ctx context.Context, id string, a model.Approval) (harness.Response, bool) {
	ch := make(chan harness.Response, 1)
	r.mu.Lock()
	// Together, so that SetMode answers only approvals the orchestrator has.
	r.approvals[id] = ch
	if !r.closed {
		r.events <- harness.ApprovalEvent{ID: id, Approval: a}
	}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.approvals, id)
		r.mu.Unlock()
	}()
	select {
	case resp := <-ch:
		return resp, true
	case <-ctx.Done():
		r.emit(harness.ApprovalCancelled{ID: id})
		return harness.Response{}, false
	}
}

func (r *runtime) Interrupt(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancel != nil {
		r.cancel()
	}
	return nil
}

func (r *runtime) Respond(_ context.Context, id string, resp harness.Response) error {
	r.mu.Lock()
	ch, ok := r.approvals[id]
	delete(r.approvals, id)
	r.mu.Unlock()
	if !ok {
		return fmt.Errorf("no pending approval %q", id)
	}
	ch <- resp
	return nil
}

func (r *runtime) SetModel(_ context.Context, model, effort string) error {
	if model == "" {
		model = "echo"
	}
	if effort == "" {
		effort = "medium"
	}
	r.mu.Lock()
	r.opts.Model, r.opts.Effort = model, effort
	r.mu.Unlock()
	r.emit(harness.ModelInfo{ID: model, Effort: effort})
	return nil
}

func (r *runtime) SetMode(_ context.Context, mode string) error {
	r.mu.Lock()
	r.mode = mode
	if mode == "auto" {
		// Like Codex in Full access: Auto allows the writes waiting for an
		// answer, as it would have without asking. Questions still wait.
		for id, ch := range r.approvals {
			if strings.HasSuffix(id, "-approval") {
				delete(r.approvals, id)
				ch <- harness.Response{OptionID: "allow"}
				if !r.closed {
					r.events <- harness.ApprovalResolved{ID: id, OptionID: "allow"}
				}
			}
		}
	}
	r.mu.Unlock()
	r.emit(harness.ModeChanged{Mode: mode})
	return nil
}

func (r *runtime) Close() error {
	r.Interrupt(context.Background())
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.closed = true
		close(r.done)
		r.events <- harness.Exited{}
		close(r.events)
	}
	return nil
}
