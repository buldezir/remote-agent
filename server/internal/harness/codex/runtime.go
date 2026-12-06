package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"remote-agent/internal/harness"
	"remote-agent/internal/harness/jsonrpc"
	"remote-agent/internal/harness/proc"
	"remote-agent/internal/model"
)

type serverRequest struct {
	id       json.RawMessage
	method   string
	params   json.RawMessage
	question map[string]userInput // question text -> the question (requestUserInput)
	shown    bool                 // the ApprovalEvent went out (r.mu)
}

type userInput struct {
	id     string
	labels []string
}

type runtime struct {
	p        *proc.Proc
	conn     *jsonrpc.Conn
	cwd      string
	threadID string
	images   harness.ImageStore

	events  chan harness.Event
	emitMu  sync.Mutex
	closed  bool
	closing atomic.Bool

	mu           sync.Mutex
	mode         string
	planned      bool // the last turn was in plan mode
	model        string
	effort       string
	turnID       string
	inTurn       bool
	interrupting bool
	compacting   bool                      // the turn is a compaction's, which takes no prompts
	requests     map[string]*serverRequest // approval id -> request
	nextReq      int
	skillCatalog []skill
	skillsLoaded bool

	// Read-loop state.
	items      map[string]*model.Item
	plan       *model.Item
	usageTotal *usage
	usageBase  *usage
	lastError  string
	overLimit  bool               // the turn's error says a usage limit is spent
	limits     *model.UsageLimits // the account's, as Codex last said (r.mu)
}

type usage struct {
	InputTokens       int64 `json:"inputTokens"`
	CachedInputTokens int64 `json:"cachedInputTokens"`
	CacheWriteTokens  int64 `json:"cacheWriteInputTokens"`
	OutputTokens      int64 `json:"outputTokens"`
}

func (r *runtime) NativeID() string             { return r.threadID }
func (r *runtime) Events() <-chan harness.Event { return r.events }

func (r *runtime) emit(e harness.Event) {
	r.emitMu.Lock()
	defer r.emitMu.Unlock()
	if !r.closed {
		r.events <- e
	}
}

func (r *runtime) waitExit() {
	<-r.p.Done()
	<-r.conn.Done()
	var err error
	if !r.closing.Load() {
		if err = r.p.Err(); err == nil {
			err = fmt.Errorf("codex app-server exited unexpectedly")
		}
	}
	r.emit(harness.Exited{Err: err})
	r.emitMu.Lock()
	r.closed = true
	close(r.events)
	r.emitMu.Unlock()
}

func (r *runtime) Close() error {
	r.closing.Store(true)
	r.p.Stop(3 * time.Second)
	return nil
}

func (r *runtime) Prompt(ctx context.Context, in harness.Input) error {
	if _, ok := in.Command(harness.Compact.Name); ok {
		return r.compact(ctx)
	}
	input := r.input(ctx, in)
	r.mu.Lock()
	if r.inTurn {
		r.mu.Unlock()
		return fmt.Errorf("a turn is already running")
	}
	r.inTurn, r.interrupting = true, false
	pr := presets[r.mode]
	planned := r.planned
	model, effort := r.model, r.effort
	r.mu.Unlock()
	params := r.modeParams(pr, planned, model, effort)
	params["threadId"], params["input"] = r.threadID, input
	// The model and effort of this turn, so a change since the thread
	// started applies without resuming it.
	if model != "" {
		params["model"] = model
	}
	if effort != "" {
		params["effort"] = effort
	}
	var res struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if err := r.conn.Call(ctx, "turn/start", params, &res); err != nil {
		r.mu.Lock()
		r.inTurn = false
		r.mu.Unlock()
		return err
	}
	r.mu.Lock()
	r.turnID = res.Turn.ID
	r.planned = pr.plan
	r.mu.Unlock()
	return nil
}

// modeParams are turn/start's parameters for a mode, after a turn in plan
// mode or not.
func (r *runtime) modeParams(pr preset, planned bool, model, effort string) map[string]any {
	params := map[string]any{"approvalPolicy": pr.approval, "sandboxPolicy": pr.policy, "approvalsReviewer": pr.reviewer}
	if pr.plan || planned {
		// Plan stays on until a turn turns it off, so the turn after a plan's
		// says "default". Codex brings the mode's own instructions.
		settings := map[string]any{"model": model}
		if effort != "" {
			settings["reasoning_effort"] = effort
		}
		mode := "default"
		if pr.plan {
			mode = "plan"
		}
		params["collaborationMode"] = map[string]any{"mode": mode, "settings": settings}
	}
	return params
}

// Steer adds the prompt to the running turn with turn/steer: Codex reads it
// before its next model call, and goes on in the same turn.
func (r *runtime) Steer(ctx context.Context, in harness.Input) error {
	input := r.input(ctx, in)
	r.mu.Lock()
	turnID := r.turnID
	running := r.inTurn && !r.interrupting && !r.compacting && turnID != ""
	r.mu.Unlock()
	if !running {
		return harness.ErrNoTurn
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err := r.conn.Call(ctx, "turn/steer", map[string]any{"threadId": r.threadID, "expectedTurnId": turnID, "input": input}, nil)
	if err != nil {
		// Codex refuses a turn that ended meanwhile, or that ends.
		r.mu.Lock()
		ended := !r.inTurn || r.turnID != turnID
		r.mu.Unlock()
		if ended {
			return harness.ErrNoTurn
		}
	}
	return err
}

// input is the prompt as Codex's user input: a skill it invokes, its
// images, and its text.
func (r *runtime) input(ctx context.Context, in harness.Input) []map[string]any {
	var input []map[string]any
	text := in.Text
	r.mu.Lock()
	catalog, loaded := r.skillCatalog, r.skillsLoaded
	r.mu.Unlock()
	if !loaded && invokes(text) {
		// Nothing has listed the skills since Codex started, as with a draft
		// sent after a restart: look them up, briefly. A failure isn't kept,
		// so the next such prompt tries again.
		lookup, cancel := context.WithTimeout(ctx, 3*time.Second)
		catalog, _ = r.skills(lookup, false)
		cancel()
	}
	var selected map[string]any
	text, selected = skillInput(text, catalog)
	if selected != nil {
		input = append(input, selected)
	}
	for _, img := range in.Images {
		input = append(input, map[string]any{"type": "localImage", "path": img.Path})
	}
	if in.Text != "" || len(input) == 0 {
		input = append(input, map[string]any{"type": "text", "text": text})
	}
	return input
}

// compact asks Codex to summarize the thread. It runs as a turn of its own,
// with a contextCompaction item, and ends with turn/completed like any
// other. Codex takes no instructions for the summary.
func (r *runtime) compact(ctx context.Context) error {
	r.mu.Lock()
	if r.inTurn {
		r.mu.Unlock()
		return fmt.Errorf("a turn is already running")
	}
	r.inTurn, r.interrupting, r.compacting = true, false, true
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if err := r.conn.Call(ctx, "thread/compact/start", map[string]any{"threadId": r.threadID}, nil); err != nil {
		r.mu.Lock()
		r.inTurn, r.compacting = false, false
		r.mu.Unlock()
		return err
	}
	return nil
}

func (r *runtime) Interrupt(ctx context.Context) error {
	r.mu.Lock()
	turnID, inTurn := r.turnID, r.inTurn
	r.interrupting = inTurn
	r.mu.Unlock()
	if !inTurn || turnID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return r.conn.Call(ctx, "turn/interrupt", map[string]any{"threadId": r.threadID, "turnId": turnID}, nil)
}

// SetModel sends the model and effort with the next turn/start. A default
// can't go that way: leaving them out keeps the thread's, and Plan's
// collaborationMode needs a model's name. Codex resolves those as the
// thread resumes.
func (r *runtime) SetModel(_ context.Context, model, effort string) error {
	if model == "" || effort == "" {
		return harness.ErrReopen
	}
	r.mu.Lock()
	r.model, r.effort = model, effort
	r.mu.Unlock()
	r.emit(harness.ModelInfo{ID: model, Effort: effort})
	return nil
}

func (r *runtime) SetMode(ctx context.Context, mode string) error {
	if _, ok := presets[mode]; !ok {
		return fmt.Errorf("unknown mode %q", mode)
	}
	r.mu.Lock()
	r.mode = mode
	var allowed []string
	if neverAsks(mode) {
		for id, req := range r.requests {
			if req.shown && allowedUnasked(req.method) {
				allowed = append(allowed, id)
			}
		}
	}
	r.mu.Unlock()
	// Codex takes the policy with each turn, so the running turn keeps its
	// own and still asks. A mode that never asks answers those requests here,
	// both those waiting now and those to come (onRequest).
	slices.Sort(allowed)
	for _, id := range allowed {
		r.allow(ctx, id)
	}
	r.emit(harness.ModeChanged{Mode: mode})
	return nil
}

// neverAsks reports whether a mode allows everything without asking.
func neverAsks(mode string) bool { return presets[mode].approval == "never" }

// allowedUnasked reports whether a request is a permission that a mode that
// never asks grants: commands, file changes and sandbox permissions, not
// the agent's questions.
func allowedUnasked(method string) bool {
	switch method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/permissions/requestApproval":
		return true
	}
	return false
}

func (r *runtime) Respond(ctx context.Context, approvalID string, resp harness.Response) error {
	r.mu.Lock()
	req := r.requests[approvalID]
	delete(r.requests, approvalID)
	r.mu.Unlock()
	if req == nil {
		return fmt.Errorf("no pending approval %s", approvalID)
	}
	return r.answer(req, resp)
}

// answer replies to one of Codex's requests with the option chosen.
func (r *runtime) answer(req *serverRequest, resp harness.Response) error {
	switch req.method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		decision := map[string]string{"allow": "accept", "allow_session": "acceptForSession", "deny": "decline"}[resp.OptionID]
		return r.conn.Reply(req.id, map[string]any{"decision": decision})
	case "item/permissions/requestApproval":
		var p struct {
			Permissions json.RawMessage `json:"permissions"`
		}
		json.Unmarshal(req.params, &p)
		switch resp.OptionID {
		case "deny":
			return r.conn.Reply(req.id, map[string]any{"permissions": map[string]any{}, "scope": "turn"})
		case "allow_session":
			return r.conn.Reply(req.id, map[string]any{"permissions": p.Permissions, "scope": "session"})
		default:
			return r.conn.Reply(req.id, map[string]any{"permissions": p.Permissions, "scope": "turn"})
		}
	case "item/tool/requestUserInput":
		answers := map[string]any{}
		if resp.OptionID != "deny" {
			for q, a := range resp.Answers {
				if in, ok := req.question[q]; ok {
					answers[in.id] = map[string]any{"answers": splitAnswer(a, in.labels)}
				}
			}
		}
		return r.conn.Reply(req.id, map[string]any{"answers": answers})
	}
	return r.conn.ReplyError(req.id, -32601, "unsupported")
}

// splitAnswer takes apart an answer the clients joined with ", ": the
// labels chosen, then the user's own words, which keep their commas.
func splitAnswer(a string, labels []string) []string {
	var out []string
	for a != "" {
		label := ""
		for _, l := range labels {
			if (a == l || strings.HasPrefix(a, l+", ")) && len(l) > len(label) {
				label = l
			}
		}
		if label == "" {
			return append(out, a)
		}
		out = append(out, label)
		a = strings.TrimPrefix(a[len(label):], ", ")
	}
	return out
}

// Notifications (read loop).

type threadItem struct {
	Type             string          `json:"type"`
	ID               string          `json:"id"`
	Text             string          `json:"text"`
	Summary          []string        `json:"summary"`
	Content          json.RawMessage `json:"content"`
	Command          string          `json:"command"`
	CommandActions   []commandAction `json:"commandActions"`
	AggregatedOutput *string         `json:"aggregatedOutput"`
	ExitCode         *int            `json:"exitCode"`
	Status           string          `json:"status"`
	Changes          []struct {
		Path string          `json:"path"`
		Kind json.RawMessage `json:"kind"`
		Diff string          `json:"diff"`
	} `json:"changes"`
	Server    string          `json:"server"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Result    json.RawMessage `json:"result"`
	Error     json.RawMessage `json:"error"`
	Query     string          `json:"query"`
	Path      string          `json:"path"`
	Review    string          `json:"review"`
	// dynamicToolCall output
	ContentItems []struct {
		Type     string `json:"type"` // inputText | inputImage
		Text     string `json:"text"`
		ImageURL string `json:"imageUrl"`
	} `json:"contentItems"`
	// imageGeneration
	RevisedPrompt string `json:"revisedPrompt"`
	SavedPath     string `json:"savedPath"`
}

type commandAction struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Path    string `json:"path"`
	Query   string `json:"query"`
}

func (r *runtime) onNotify(method string, raw json.RawMessage) {
	switch method {
	case "item/started", "item/completed":
		var p struct {
			Item threadItem `json:"item"`
		}
		if json.Unmarshal(raw, &p) == nil {
			r.onItem(p.Item, method == "item/completed")
		}
	case "item/agentMessage/delta", "item/reasoning/summaryTextDelta", "item/reasoning/textDelta", "item/commandExecution/outputDelta":
		var p struct {
			ItemID string `json:"itemId"`
			Delta  string `json:"delta"`
		}
		if json.Unmarshal(raw, &p) != nil {
			return
		}
		it := r.items[p.ItemID]
		if it == nil {
			return
		}
		if it.Tool != nil {
			it.Tool.Output += p.Delta
		} else {
			it.Text += p.Delta
			if it.Kind == "" {
				it.Kind, it.Status = model.ItemAssistantMessage, model.ItemInProgress
				if method != "item/agentMessage/delta" {
					it.Kind = model.ItemReasoning
				}
			}
		}
		r.emit(harness.ItemEvent{Item: cloneItem(it)})
	case "turn/plan/updated":
		var p struct {
			Explanation string `json:"explanation"`
			Plan        []struct {
				Step   string `json:"step"`
				Status string `json:"status"`
			} `json:"plan"`
		}
		if json.Unmarshal(raw, &p) != nil {
			return
		}
		if r.plan == nil {
			r.plan = &model.Item{ID: fmt.Sprintf("plan:%d", time.Now().UnixNano()), Kind: model.ItemPlan, Status: model.ItemCompleted}
		}
		pl := &model.Plan{Text: p.Explanation}
		for _, s := range p.Plan {
			st := map[string]string{"inProgress": "in_progress"}[s.Status]
			if st == "" {
				st = s.Status
			}
			pl.Entries = append(pl.Entries, model.PlanEntry{Content: s.Step, Status: st})
		}
		r.plan.Plan = pl
		r.emit(harness.ItemEvent{Item: cloneItem(r.plan)})
	case "turn/started":
		r.usageBase = r.usageTotal
		// A compaction's turn is only known from here, for Interrupt.
		var p struct {
			Turn struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		if json.Unmarshal(raw, &p) == nil && p.Turn.ID != "" {
			r.mu.Lock()
			if r.inTurn && r.turnID == "" {
				r.turnID = p.Turn.ID
			}
			r.mu.Unlock()
		}
	case "thread/tokenUsage/updated":
		var p struct {
			TokenUsage struct {
				Total usage `json:"total"`
				Last  struct {
					TotalTokens int64 `json:"totalTokens"`
				} `json:"last"`
				ModelContextWindow *int64 `json:"modelContextWindow"`
			} `json:"tokenUsage"`
		}
		if json.Unmarshal(raw, &p) == nil {
			r.usageTotal = &p.TokenUsage.Total
			if used := p.TokenUsage.Last.TotalTokens; used > 0 {
				ev := harness.ContextUsage{Used: used}
				if w := p.TokenUsage.ModelContextWindow; w != nil {
					ev.Window = *w
				}
				r.emit(ev)
			}
		}
	case "error":
		var p struct {
			Error     turnError `json:"error"`
			WillRetry bool      `json:"willRetry"`
		}
		if json.Unmarshal(raw, &p) == nil && !p.WillRetry {
			r.lastError = p.Error.Message
			r.overLimit = r.overLimit || limitError(p.Error.CodexErrorInfo)
		}
	case "account/rateLimits/updated":
		r.onRateLimits(raw)
	case "turn/completed":
		var p struct {
			Turn struct {
				Status string     `json:"status"`
				Error  *turnError `json:"error"`
			} `json:"turn"`
		}
		json.Unmarshal(raw, &p)
		r.endTurn(p.Turn.Status, p.Turn.Error)
	}
}

// turnError is Codex's TurnError: its message, and what kind it is.
type turnError struct {
	Message        string          `json:"message"`
	CodexErrorInfo json.RawMessage `json:"codexErrorInfo"`
}

func (r *runtime) endTurn(status string, turnErr *turnError) {
	r.mu.Lock()
	interrupted := r.interrupting
	turnID := r.turnID
	r.inTurn, r.interrupting, r.compacting, r.turnID = false, false, false, ""
	var cancelled []string
	for id := range r.requests {
		cancelled = append(cancelled, id)
	}
	r.requests = map[string]*serverRequest{}
	r.mu.Unlock()
	for _, id := range cancelled {
		r.emit(harness.ApprovalCancelled{ID: id})
	}
	ev := harness.TurnEnded{Status: model.TurnCompleted, ForkPoint: turnID}
	switch {
	case status == "interrupted" || interrupted:
		ev.Status = model.TurnInterrupted
	case status == "failed":
		ev.Status = model.TurnFailed
		ev.Error = r.lastError
		if turnErr != nil && turnErr.Message != "" {
			ev.Error = turnErr.Message
		}
		if ev.Error == "" {
			ev.Error = "turn failed"
		}
		if r.overLimit || turnErr != nil && limitError(turnErr.CodexErrorInfo) {
			r.mu.Lock()
			ev.Limit = harness.LimitReached(r.limits)
			r.mu.Unlock()
		}
	}
	if t := r.usageTotal; t != nil {
		b := r.usageBase
		if b == nil {
			b = &usage{}
		}
		ev.Usage = &model.Usage{
			InputTokens: t.InputTokens - b.InputTokens, OutputTokens: t.OutputTokens - b.OutputTokens,
			CacheReadTokens: t.CachedInputTokens - b.CachedInputTokens, CacheWriteTokens: t.CacheWriteTokens - b.CacheWriteTokens,
		}
	}
	r.lastError, r.overLimit = "", false
	r.items = map[string]*model.Item{}
	r.plan = nil
	r.emit(ev)
}

func statusOf(s string, completed bool) model.ItemStatus {
	switch s {
	case "completed":
		return model.ItemCompleted
	case "failed", "declined":
		return model.ItemFailed
	case "inProgress", "in_progress":
		return model.ItemInProgress
	}
	if completed {
		return model.ItemCompleted
	}
	return model.ItemInProgress
}

func (r *runtime) onItem(ti threadItem, completed bool) {
	it := r.items[ti.ID]
	if it == nil {
		it = &model.Item{ID: ti.ID}
		r.items[ti.ID] = it
	}
	st := statusOf(ti.Status, completed)
	switch ti.Type {
	case "userMessage", "hookPrompt":
		return
	case "agentMessage":
		it.Kind, it.Status = model.ItemAssistantMessage, st
		if ti.Text != "" || completed {
			it.Text = ti.Text
		}
		if strings.TrimSpace(it.Text) == "" {
			return // shown once text streams in
		}
	case "reasoning":
		it.Kind, it.Status = model.ItemReasoning, st
		text := strings.Join(ti.Summary, "\n\n")
		if text == "" {
			var parts []string
			json.Unmarshal(ti.Content, &parts)
			text = strings.Join(parts, "\n\n")
		}
		if text != "" {
			it.Text = text
		}
		if strings.TrimSpace(it.Text) == "" {
			return // nothing to show yet
		}
	case "plan":
		it.Kind, it.Status, it.Plan = model.ItemPlan, model.ItemCompleted, &model.Plan{Text: ti.Text}
	case "commandExecution":
		it.Kind, it.Status = model.ItemToolCall, st
		if it.Tool == nil {
			it.Tool = &model.ToolCall{Name: "shell", Kind: commandKind(ti.CommandActions)}
		}
		it.Tool.Title = commandTitle(ti.Command, ti.CommandActions)
		it.Tool.Input, _ = json.Marshal(map[string]any{"command": ti.Command})
		if ti.AggregatedOutput != nil {
			it.Tool.Output = *ti.AggregatedOutput
		}
		it.Tool.ExitCode = ti.ExitCode
	case "fileChange":
		it.Kind, it.Status = model.ItemToolCall, st
		if it.Tool == nil {
			it.Tool = &model.ToolCall{Name: "apply_patch", Kind: model.ToolEdit}
		}
		var paths []string
		var diff strings.Builder
		for _, c := range ti.Changes {
			paths = append(paths, r.rel(c.Path))
			diff.WriteString(c.Diff)
		}
		it.Tool.Paths = paths
		it.Tool.Output = diff.String()
		switch len(paths) {
		case 0:
			it.Tool.Title = "Edit files"
		case 1:
			it.Tool.Title = "Edit " + paths[0]
		default:
			it.Tool.Title = fmt.Sprintf("Edit %d files", len(paths))
		}
	case "mcpToolCall", "dynamicToolCall":
		it.Kind, it.Status = model.ItemToolCall, st
		name := ti.Tool
		if ti.Server != "" {
			name = ti.Server + "." + ti.Tool
		}
		it.Tool = &model.ToolCall{Name: name, Kind: model.ToolOther, Title: name, Input: ti.Arguments}
		if len(ti.Result) > 0 && string(ti.Result) != "null" {
			it.Tool.Output, it.Images = r.mcpResult(ti.Result)
		}
		if len(ti.ContentItems) > 0 {
			var text []string
			it.Images = nil
			for _, c := range ti.ContentItems {
				switch c.Type {
				case "inputText":
					text = append(text, c.Text)
				case "inputImage":
					if ref, ok := r.keepImage(c.ImageURL, ""); ok {
						it.Images = append(it.Images, ref)
					}
				}
			}
			it.Tool.Output = strings.Join(text, "\n")
		}
		if len(ti.Error) > 0 && string(ti.Error) != "null" {
			it.Tool.Output = string(ti.Error)
		}
	case "imageView":
		// The model looked at an image file.
		it.Kind, it.Status = model.ItemToolCall, st
		path := r.rel(ti.Path)
		it.Tool = &model.ToolCall{Name: "view_image", Kind: model.ToolRead, Title: "View " + path, Paths: []string{path}}
		if ref, ok := r.keepImage("", ti.Path); ok {
			it.Images = []model.ImageRef{ref}
		}
	case "imageGeneration":
		it.Kind, it.Status = model.ItemToolCall, st
		it.Tool = &model.ToolCall{Name: "image_generation", Kind: model.ToolOther, Title: "Generate an image", Output: ti.RevisedPrompt}
		if ti.SavedPath != "" {
			it.Tool.Paths = []string{r.rel(ti.SavedPath)}
		}
		var result string
		json.Unmarshal(ti.Result, &result)
		if ref, ok := r.keepImage(result, ti.SavedPath); ok {
			it.Images = []model.ImageRef{ref}
		}
	case "webSearch":
		it.Kind, it.Status = model.ItemToolCall, st
		it.Tool = &model.ToolCall{Name: "web_search", Kind: model.ToolFetch, Title: "Search " + ti.Query}
	case "collabAgentToolCall", "subAgentActivity":
		it.Kind, it.Status = model.ItemToolCall, st
		it.Tool = &model.ToolCall{Name: "agent", Kind: model.ToolThink, Title: "Sub-agent"}
	case "contextCompaction":
		it.Kind, it.Status, it.Text = model.ItemNotice, model.ItemCompleted, "Context compacted"
	case "enteredReviewMode", "exitedReviewMode":
		it.Kind, it.Status, it.Text = model.ItemNotice, model.ItemCompleted, ti.Review
	default:
		return
	}
	r.emit(harness.ItemEvent{Item: cloneItem(it)})
}

// mcpResult splits an MCP tool result into its text and images. Other
// results (structured content only, say) are shown as JSON.
func (r *runtime) mcpResult(raw json.RawMessage) (string, []model.ImageRef) {
	var res struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
			Data string `json:"data"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &res) != nil || len(res.Content) == 0 {
		return string(raw), nil
	}
	var text []string
	var images []model.ImageRef
	for _, c := range res.Content {
		switch c.Type {
		case "text":
			text = append(text, c.Text)
		case "image":
			if ref, ok := r.keepImage(c.Data, ""); ok {
				images = append(images, ref)
			} else {
				text = append(text, "[image]")
			}
		}
	}
	if len(text) == 0 && len(images) == 0 {
		return string(raw), nil
	}
	return strings.Join(text, "\n"), images
}

// keepImage stores an image given as base64 or a data: URL, or else as a file.
func (r *runtime) keepImage(data, path string) (model.ImageRef, bool) {
	if r.images == nil {
		return model.ImageRef{}, false
	}
	var ref model.ImageRef
	var err error
	switch {
	case data != "" && !strings.HasPrefix(data, "http"):
		ref, err = r.images.PutBase64(data)
	case path != "":
		ref, err = r.images.PutFile(path)
	default:
		return ref, false
	}
	return ref, err == nil
}

func (r *runtime) rel(p string) string {
	if rel, err := filepath.Rel(r.cwd, p); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return p
}

func commandKind(actions []commandAction) model.ToolKind {
	if len(actions) == 1 {
		switch actions[0].Type {
		case "read":
			return model.ToolRead
		case "listFiles", "search":
			return model.ToolSearch
		}
	}
	return model.ToolExecute
}

// commandTitle prefers the parsed command over the `/bin/zsh -lc "..."` wrapper.
func commandTitle(cmd string, actions []commandAction) string {
	if len(actions) > 0 && actions[0].Command != "" {
		parts := make([]string, 0, len(actions))
		for _, a := range actions {
			parts = append(parts, a.Command)
		}
		cmd = strings.Join(parts, " && ")
	}
	line, _, more := strings.Cut(cmd, "\n")
	if len(line) > 160 {
		line = line[:160] + "…"
	} else if more {
		line += " …"
	}
	return line
}

func cloneItem(it *model.Item) model.Item {
	c := *it
	if it.Tool != nil {
		t := *it.Tool
		c.Tool = &t
	}
	return c
}

// Server→client requests (read loop): approvals and questions.
func (r *runtime) onRequest(id json.RawMessage, method string, raw json.RawMessage) {
	var p struct {
		ItemID      string          `json:"itemId"`
		Reason      string          `json:"reason"`
		Command     string          `json:"command"`
		Actions     []commandAction `json:"commandActions"`
		GrantRoot   string          `json:"grantRoot"`
		Decisions   json.RawMessage `json:"availableDecisions"`
		Permissions json.RawMessage `json:"permissions"`
		Questions   []struct {
			ID       string `json:"id"`
			Header   string `json:"header"`
			Question string `json:"question"`
			Options  []struct {
				Label       string `json:"label"`
				Description string `json:"description"`
			} `json:"options"`
		} `json:"questions"`
	}
	json.Unmarshal(raw, &p)
	req := &serverRequest{id: id, method: method, params: raw}
	r.mu.Lock()
	never := neverAsks(r.mode)
	r.mu.Unlock()
	if never && allowedUnasked(method) {
		// The mode changed to Full access during a turn that started asking.
		r.answer(req, harness.Response{OptionID: "allow"})
		return
	}
	ap := model.Approval{ToolItemID: p.ItemID, Detail: p.Reason}
	allowSession := model.ApprovalOption{ID: "allow_session", Label: "Allow for session", Kind: model.OptionAllowSession}
	std := []model.ApprovalOption{
		{ID: "allow", Label: "Allow", Kind: model.OptionAllowOnce}, allowSession,
		{ID: "deny", Label: "Deny", Kind: model.OptionDeny},
	}
	switch method {
	case "item/commandExecution/requestApproval":
		ap.ToolName = "shell"
		ap.Title = commandTitle(p.Command, p.Actions)
		ap.Input, _ = json.Marshal(map[string]any{"command": p.Command})
		ap.Options = std
		if len(p.Decisions) > 0 && !strings.Contains(string(p.Decisions), `"acceptForSession"`) {
			ap.Options = []model.ApprovalOption{std[0], std[2]}
		}
	case "item/fileChange/requestApproval":
		ap.ToolName = "apply_patch"
		ap.Title = "Apply file changes"
		if it := r.items[p.ItemID]; it != nil && it.Tool != nil {
			ap.Title = it.Tool.Title
			ap.Input, _ = json.Marshal(map[string]any{"paths": it.Tool.Paths})
		}
		if p.GrantRoot != "" {
			ap.Detail = strings.TrimSpace(ap.Detail + " (grants write access to " + p.GrantRoot + ")")
		}
		ap.Options = std
	case "item/permissions/requestApproval":
		ap.ToolName = "permissions"
		ap.Title = "Grant additional permissions"
		ap.Input = p.Permissions
		ap.Options = std
	case "item/tool/requestUserInput":
		ap.Special, ap.Title = model.SpecialQuestion, "Codex has a question"
		req.question = map[string]userInput{}
		for _, q := range p.Questions {
			// A question may have no options, to answer in the user's own words.
			mq := model.Question{Question: q.Question, Header: q.Header, Options: []model.QuestionOption{}}
			in := userInput{id: q.ID}
			for _, o := range q.Options {
				mq.Options = append(mq.Options, model.QuestionOption{Label: o.Label, Description: o.Description})
				in.labels = append(in.labels, o.Label)
			}
			ap.Questions = append(ap.Questions, mq)
			req.question[q.Question] = in
		}
		ap.Options = []model.ApprovalOption{{ID: "allow", Label: "Submit", Kind: model.OptionAllowOnce}, {ID: "deny", Label: "Skip", Kind: model.OptionDeny}}
	case "mcpServer/elicitation/request":
		r.conn.Reply(id, map[string]any{"action": "decline"})
		return
	default:
		r.conn.ReplyError(id, -32601, "remote-agent does not support "+method)
		return
	}
	if it := r.items[p.ItemID]; it != nil && it.Kind == model.ItemToolCall {
		it.Status = model.ItemPending
		r.emit(harness.ItemEvent{Item: cloneItem(it)})
	}
	r.mu.Lock()
	r.nextReq++
	aid := fmt.Sprintf("req-%d", r.nextReq)
	r.requests[aid] = req
	r.mu.Unlock()
	r.emit(harness.ApprovalEvent{ID: aid, Approval: ap})
	// SetMode answers only the requests it finds shown, so that ApprovalResolved
	// follows the ApprovalEvent; one shown as the mode changed is answered here.
	r.mu.Lock()
	req.shown = true
	late := neverAsks(r.mode) && allowedUnasked(method) && r.requests[aid] == req
	r.mu.Unlock()
	if late {
		r.allow(context.Background(), aid)
	}
}

// allow answers a pending request with "allow" for the user, unless they
// answered it first.
func (r *runtime) allow(ctx context.Context, id string) {
	if r.Respond(ctx, id, harness.Response{OptionID: "allow"}) == nil {
		r.emit(harness.ApprovalResolved{ID: id, OptionID: "allow"})
	}
}
