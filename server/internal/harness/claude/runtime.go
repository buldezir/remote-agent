package claude

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"remote-agent/internal/harness"
	"remote-agent/internal/model"
)

type pending struct {
	toolName    string
	input       json.RawMessage
	suggestions json.RawMessage
	special     model.ApprovalSpecial
}

type blockState struct {
	key  string
	kind model.ItemKind // assistant_message | reasoning | tool_call
	text strings.Builder
}

type streamState struct {
	msgID  string
	blocks map[int]*blockState
}

type runtime struct {
	conn     *conn
	cwd      string
	nativeID string
	log      *slog.Logger
	images   harness.ImageStore
	commands []model.Command
	init     *initResponse // models' names, for reportModel

	events   chan harness.Event
	emitMu   sync.Mutex
	closed   bool
	closing  atomic.Bool
	exitOnce sync.Once

	mu           sync.Mutex
	mode         string
	approvals    map[string]*pending
	interrupting bool
	inTurn       bool
	forkPoint    string // the turn's last message of the main agent, for --resume-session-at

	// Prompts steered into the turn that Claude hasn't read yet, by their
	// text (Steer). It echoes each as it reads it. One it gets after its last
	// step makes it start another turn once the turn ends, which goes on the
	// turn: carried holds the turn's end until then, and carryGen tells the
	// carryTimeout that Claude went on.
	steers   []string
	carried  *harness.TurnEnded
	carryGen int

	// Streaming state per agent (main agent is "", subagents are keyed by
	// their Task tool_use id), since parallel subagents interleave events.
	streams  map[string]*streamState
	counters map[string]map[string]int // stream-side block counters: msgID -> block type -> n
	finals   map[string]map[string]int // assistant-frame-side counters
	tools    map[string]*model.Item    // tool_use id -> item
	plan     *model.Item

	// Background tasks by id, until their notification. Those that end while
	// no turn runs leave a notice for the turn Claude starts to report on them.
	background map[string]model.BackgroundTask
	taskTools  map[string]string // task id -> the tool_use id that started it
	notices    []string

	// Context usage of the main agent: tokens in its last request, and the
	// window of its model (reported when it opens and in result frames).
	ctxModel  string
	ctxUsed   int64
	ctxWindow int64

	// The limit the turn's requests hit, from its last rate_limit_event.
	limitHit *model.UsageWindow
}

func (r *runtime) Commands(context.Context) ([]model.Command, error) {
	return append([]model.Command(nil), r.commands...), nil
}

func (r *runtime) NativeID() string             { return r.nativeID }
func (r *runtime) Events() <-chan harness.Event { return r.events }

func (r *runtime) emit(e harness.Event) {
	r.emitMu.Lock()
	defer r.emitMu.Unlock()
	if !r.closed {
		r.events <- e
	}
}

func (r *runtime) waitExit() {
	<-r.conn.p.Done()
	<-r.conn.done
	var err error
	if !r.closing.Load() {
		err = r.conn.p.Err()
		if err == nil {
			err = fmt.Errorf("claude exited unexpectedly")
			if tail := strings.TrimSpace(r.conn.p.StderrTail()); tail != "" {
				err = fmt.Errorf("claude exited: %s", lastLine(tail))
			}
		}
	}
	r.mu.Lock()
	inTurn := r.inTurn
	r.inTurn, r.carried = false, nil
	r.carryGen++
	r.mu.Unlock()
	if inTurn && err == nil {
		r.emit(harness.TurnEnded{Status: model.TurnInterrupted})
	}
	r.emit(harness.Exited{Err: err})
	r.emitMu.Lock()
	r.closed = true
	close(r.events)
	r.emitMu.Unlock()
}

func (r *runtime) Prompt(ctx context.Context, in harness.Input) error {
	content, err := promptContent(in)
	if err != nil {
		return err
	}
	r.mu.Lock()
	if r.inTurn {
		r.mu.Unlock()
		return fmt.Errorf("a turn is already running")
	}
	r.inTurn = true
	r.interrupting = false
	r.forkPoint = ""
	r.steers, r.carried = nil, nil
	r.limitHit = nil
	r.mu.Unlock()
	if err = r.write(content); err != nil {
		r.mu.Lock()
		r.inTurn = false
		r.mu.Unlock()
	}
	return err
}

// Steer writes the prompt to Claude while it works, as Claude Code takes
// one typed during a turn: it reads it at its next step, after the tool
// calls it runs, and goes on with it. One that comes after its last step,
// while it writes its reply, it reads in a turn of its own once the turn
// ends, which rad shows as the same turn (onResult).
func (r *runtime) Steer(ctx context.Context, in harness.Input) error {
	content, err := promptContent(in)
	if err != nil {
		return err
	}
	r.mu.Lock()
	if !r.inTurn || r.interrupting {
		r.mu.Unlock()
		return harness.ErrNoTurn
	}
	r.steers = append(r.steers, in.Text)
	r.mu.Unlock()
	if err = r.write(content); err != nil {
		r.mu.Lock()
		if i := slices.Index(r.steers, in.Text); i >= 0 {
			r.steers = slices.Delete(r.steers, i, i+1)
		}
		r.mu.Unlock()
	}
	return err
}

// write sends Claude a user message.
func (r *runtime) write(content any) error {
	return r.conn.p.WriteJSON(map[string]any{
		"type":               "user",
		"message":            map[string]any{"role": "user", "content": content},
		"parent_tool_use_id": nil,
		"session_id":         r.nativeID,
	})
}

// promptContent is the text alone, or image blocks followed by the text.
func promptContent(in harness.Input) (any, error) {
	if len(in.Images) == 0 {
		return in.Text, nil
	}
	var blocks []map[string]any
	for _, img := range in.Images {
		data, err := img.Base64()
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, map[string]any{"type": "image",
			"source": map[string]any{"type": "base64", "media_type": img.MimeType, "data": data}})
	}
	if in.Text != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": in.Text})
	}
	return blocks, nil
}

func (r *runtime) Interrupt(ctx context.Context) error {
	r.mu.Lock()
	if !r.inTurn {
		r.mu.Unlock()
		return nil
	}
	r.interrupting = true
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := r.conn.request(ctx, map[string]any{"subtype": "interrupt"})
	return err
}

// SetModel asks the live process to change model and effort, then reports
// what it applied. A CLI that has no such request, or refuses it, takes
// them only as it starts, and so does a default: Claude has no request
// that clears a model or effort set earlier.
//
// The effort goes in as the settings key, effortLevel: Claude accepts other
// keys without a word and leaves the effort as it was.
func (r *runtime) SetModel(ctx context.Context, model, effort string) error {
	if model == "" || effort == "" {
		return harness.ErrReopen
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, err := r.conn.request(ctx, map[string]any{"subtype": "set_model", "model": model}); err != nil {
		return harness.ErrReopen
	}
	if _, err := r.conn.request(ctx, map[string]any{"subtype": "apply_flag_settings", "settings": map[string]any{"effortLevel": effort}}); err != nil {
		return harness.ErrReopen
	}
	if !r.reportModel(ctx, r.init) {
		r.emit(harness.ModelInfo{ID: model, Name: r.init.modelName(model), Effort: effort})
	}
	return nil
}

func (r *runtime) SetMode(ctx context.Context, mode string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := r.conn.request(ctx, map[string]any{"subtype": "set_permission_mode", "mode": mode}); err != nil {
		return err
	}
	r.setMode(mode)
	return nil
}

func (r *runtime) setMode(mode string) {
	r.mu.Lock()
	changed := r.mode != mode
	r.mode = mode
	r.mu.Unlock()
	if changed {
		r.emit(harness.ModeChanged{Mode: mode})
	}
}

func (r *runtime) Close() error {
	r.closing.Store(true)
	r.conn.p.Stop(3 * time.Second)
	return nil
}

// Respond answers a can_use_tool request.
func (r *runtime) Respond(ctx context.Context, approvalID string, resp harness.Response) error {
	r.mu.Lock()
	p := r.approvals[approvalID]
	delete(r.approvals, approvalID)
	r.mu.Unlock()
	if p == nil {
		return fmt.Errorf("no pending approval %s", approvalID)
	}
	var body map[string]any
	switch resp.OptionID {
	case "deny":
		msg := resp.Message
		if msg == "" {
			msg = "The user denied this action."
			if p.special == model.SpecialPlan {
				msg = "The user wants to keep planning. Revise the plan."
			}
		}
		body = map[string]any{"behavior": "deny", "message": msg}
	default:
		input := p.input
		if p.special == model.SpecialQuestion {
			var m map[string]any
			json.Unmarshal(p.input, &m)
			if m == nil {
				m = map[string]any{}
			}
			m["answers"] = resp.Answers
			input, _ = json.Marshal(m)
		}
		body = map[string]any{"behavior": "allow", "updatedInput": input}
		if p.special == model.SpecialPlan {
			// Building leaves plan mode in the same answer, so no tool call
			// runs in between in another mode.
			body["updatedPermissions"] = []map[string]any{{"type": "setMode", "mode": buildMode(resp.OptionID), "destination": "session"}}
		} else if resp.OptionID == "allow_session" && len(p.suggestions) > 0 && string(p.suggestions) != "null" {
			body["updatedPermissions"] = p.suggestions
		}
	}
	// Approving a plan leaves plan mode; session-wide grants may switch modes.
	// This goes first: Claude reports the mode it takes in a status frame,
	// which corrects it if Claude refused the mode.
	if body["behavior"] == "allow" {
		if p.special == model.SpecialPlan {
			r.setMode(buildMode(resp.OptionID))
		} else if resp.OptionID == "allow_session" {
			if m := suggestedMode(p.suggestions); m != "" {
				r.setMode(m)
			}
		}
	}
	return r.conn.respond(approvalID, body)
}

// buildMode is the mode an approved plan is built in.
func buildMode(optionID string) string {
	if optionID == "yolo" {
		return "bypassPermissions"
	}
	return "auto"
}

type suggestion struct {
	Type     string `json:"type"`
	Mode     string `json:"mode"`
	Behavior string `json:"behavior"`
	Rules    []struct {
		ToolName    string `json:"toolName"`
		RuleContent string `json:"ruleContent"`
	} `json:"rules"`
}

func suggestedMode(raw json.RawMessage) string {
	var ss []suggestion
	json.Unmarshal(raw, &ss)
	for _, s := range ss {
		if s.Type == "setMode" {
			return s.Mode
		}
	}
	return ""
}

func sessionLabel(raw json.RawMessage) string {
	var ss []suggestion
	if json.Unmarshal(raw, &ss) != nil || len(ss) == 0 {
		return ""
	}
	s := ss[0]
	switch s.Type {
	case "setMode":
		if s.Mode == "acceptEdits" {
			return "Allow all edits this session"
		}
		return "Allow & switch to " + s.Mode
	case "addRules":
		if len(s.Rules) > 0 {
			r := s.Rules[0]
			if r.RuleContent != "" {
				return fmt.Sprintf("Always allow %s(%s)", r.ToolName, r.RuleContent)
			}
			return "Always allow " + r.ToolName
		}
	case "addDirectories":
		return "Allow access to this directory"
	}
	return "Allow for session"
}

// Frame handling.

func (r *runtime) onFrame(f frame, raw []byte) {
	switch f.Type {
	case "system":
		switch f.Subtype {
		case "init":
			if f.SessionID != "" && f.SessionID != r.nativeID {
				r.nativeID = f.SessionID
				r.emit(harness.NativeID{ID: f.SessionID})
			}
			if f.PermissionMode != "" {
				r.setMode(f.PermissionMode)
			}
			r.onInit()
		case "status":
			if f.PermissionMode != "" {
				r.setMode(f.PermissionMode)
			}
		case "compact_boundary":
			r.onCompacted(f)
		case "background_tasks_changed":
			r.onBackgroundTasks(f)
		case "task_started":
			if r.taskTools == nil {
				r.taskTools = map[string]string{}
			}
			r.taskTools[f.TaskID] = f.ToolUseID
		case "task_notification":
			r.onTaskNotification(f)
		}
	case "stream_event":
		r.onStreamEvent(f)
	case "assistant":
		r.onAssistant(f)
	case "user":
		r.onUser(f)
	case "result":
		r.onResult(f)
	case "rate_limit_event":
		r.onRateLimit(f.RateLimitInfo)
	case "control_request":
		r.onControlRequest(f)
	case "control_cancel_request":
		r.mu.Lock()
		_, ok := r.approvals[f.RequestID]
		delete(r.approvals, f.RequestID)
		r.mu.Unlock()
		if ok {
			r.emit(harness.ApprovalCancelled{ID: f.RequestID})
		}
	}
}

// onInit starts each turn. One that no prompt started is Claude's own,
// reporting on background tasks that ended, or the turn it ended going on
// with prompts steered into it. Stopped meanwhile, the turn stops there too.
func (r *runtime) onInit() {
	r.mu.Lock()
	own := !r.inTurn
	if own {
		r.inTurn, r.interrupting, r.forkPoint = true, false, ""
	}
	stop := false
	if r.carried != nil {
		r.carryGen++
		stop = r.interrupting
	}
	r.mu.Unlock()
	notices := r.notices
	r.notices = nil
	if own {
		r.emit(harness.TurnStarted{Notice: strings.Join(notices, "\n")})
	}
	if stop {
		// Not on the read loop, which reads the answer.
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			r.conn.request(ctx, map[string]any{"subtype": "interrupt"})
		}()
	}
}

func (r *runtime) onBackgroundTasks(f frame) {
	if r.background == nil {
		r.background = map[string]model.BackgroundTask{}
	}
	tasks := []model.BackgroundTask{}
	for _, t := range f.Tasks {
		// A command run without a description has the command as its
		// description, which can be a whole script.
		bt := model.BackgroundTask{ID: t.TaskID, Kind: model.BackgroundOther, Description: firstLine(t.Description)}
		switch {
		case t.TaskType == "local_bash":
			bt.Kind = model.BackgroundCommand
		case strings.Contains(t.TaskType, "agent") || strings.Contains(t.TaskType, "teammate"):
			bt.Kind = model.BackgroundAgent
		}
		if bt.Description == "" {
			bt.Description = t.SubagentType
		}
		// Kept after it ends, until its notification, which may come later.
		r.background[bt.ID] = bt
		tasks = append(tasks, bt)
	}
	r.emit(harness.BackgroundTasks{Tasks: tasks})
}

// onTaskNotification notes a background task that ended between turns, for
// the turn Claude then starts. Within a turn, Claude reads it itself.
func (r *runtime) onTaskNotification(f frame) {
	delete(r.taskTools, f.TaskID)
	t, ok := r.background[f.TaskID]
	if !ok {
		return // a command in the foreground
	}
	delete(r.background, f.TaskID)
	r.mu.Lock()
	inTurn := r.inTurn
	r.mu.Unlock()
	if inTurn {
		return
	}
	verb := "ended"
	switch f.Status {
	case "completed":
		verb = "finished"
	case "failed":
		verb = "failed"
	case "stopped", "killed":
		verb = "was stopped"
	}
	n := "Background task " + verb
	if t.Description != "" {
		n += ": " + t.Description
	}
	r.notices = append(r.notices, n)
}

// onCompacted marks where Claude summarized the conversation, after /compact
// or on its own when the context filled up. The summary that follows comes
// as a user message, which isn't shown.
func (r *runtime) onCompacted(f frame) {
	r.emit(harness.ItemEvent{Item: model.Item{ID: "compact:" + f.UUID, Kind: model.ItemNotice,
		Status: model.ItemCompleted, Text: "Context compacted"}})
	if m := f.CompactMetadata; m != nil && m.PostTokens > 0 {
		r.ctxUsed = m.PostTokens
		r.emit(harness.ContextUsage{Used: m.PostTokens, Window: r.ctxWindow})
	}
}

type streamEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		ID string `json:"id"`
	} `json:"message"`
	ContentBlock *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"content_block"`
	Delta *struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Thinking string `json:"thinking"`
	} `json:"delta"`
}

func (r *runtime) blockKey(counters map[string]map[string]int, msgID, typ string) string {
	if counters[msgID] == nil {
		counters[msgID] = map[string]int{}
	}
	n := counters[msgID][typ]
	counters[msgID][typ] = n + 1
	return fmt.Sprintf("%s:%s:%d", msgID, typ, n)
}

func (r *runtime) onStreamEvent(f frame) {
	var ev streamEvent
	if json.Unmarshal(f.Event, &ev) != nil {
		return
	}
	if r.streams == nil {
		r.streams = map[string]*streamState{}
	}
	st := r.streams[f.ParentToolUseID]
	if st == nil {
		st = &streamState{blocks: map[int]*blockState{}}
		r.streams[f.ParentToolUseID] = st
	}
	switch ev.Type {
	case "message_start":
		if ev.Message != nil {
			st.msgID = ev.Message.ID
		}
		st.blocks = map[int]*blockState{}
	case "content_block_start":
		if ev.ContentBlock == nil {
			return
		}
		switch ev.ContentBlock.Type {
		case "text":
			st.blocks[ev.Index] = &blockState{key: r.blockKey(r.counters, st.msgID, "text"), kind: model.ItemAssistantMessage}
		case "thinking":
			st.blocks[ev.Index] = &blockState{key: r.blockKey(r.counters, st.msgID, "thinking"), kind: model.ItemReasoning}
		case "tool_use", "server_tool_use":
			// The full input arrives with the assistant frame; show the call early.
			if special(ev.ContentBlock.Name) || ev.ContentBlock.Name == "TodoWrite" {
				return
			}
			it := r.toolItem(ev.ContentBlock.ID, ev.ContentBlock.Name, nil, f.ParentToolUseID)
			it.Status = model.ItemInProgress
			r.emit(harness.ItemEvent{Item: snapshot(it)})
		}
	case "content_block_delta":
		b := st.blocks[ev.Index]
		if b == nil || ev.Delta == nil {
			return
		}
		switch ev.Delta.Type {
		case "text_delta":
			b.text.WriteString(ev.Delta.Text)
		case "thinking_delta":
			b.text.WriteString(ev.Delta.Thinking)
		default:
			return
		}
		if b.text.Len() == 0 {
			return
		}
		r.emit(harness.ItemEvent{Item: model.Item{ID: b.key, ParentItemID: f.ParentToolUseID, Kind: b.kind, Status: model.ItemInProgress, Text: b.text.String()}})
	}
}

type contentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Source    *struct {
		Type string `json:"type"`
		Data string `json:"data"`
	} `json:"source"` // image
}

type message struct {
	ID      string          `json:"id"`
	Model   string          `json:"model"`
	Content json.RawMessage `json:"content"`
	Usage   *struct {
		InputTokens              int64 `json:"input_tokens"`
		OutputTokens             int64 `json:"output_tokens"`
		CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
		CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

func (m *message) blocks() []contentBlock {
	var bs []contentBlock
	if json.Unmarshal(m.Content, &bs) == nil {
		return bs
	}
	var s string
	if json.Unmarshal(m.Content, &s) == nil && s != "" {
		return []contentBlock{{Type: "text", Text: s}}
	}
	return nil
}

func (r *runtime) onAssistant(f frame) {
	var m message
	if json.Unmarshal(f.Message, &m) != nil {
		return
	}
	if r.finals == nil {
		r.finals = map[string]map[string]int{}
	}
	if f.ParentToolUseID == "" && f.UUID != "" {
		r.mu.Lock()
		r.forkPoint = f.UUID
		r.mu.Unlock()
	}
	// Subagents have their own context; synthetic messages have no usage.
	if u := m.Usage; u != nil && f.ParentToolUseID == "" && m.Model != "<synthetic>" {
		used := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens + u.OutputTokens
		if used > 0 && used != r.ctxUsed {
			r.ctxModel, r.ctxUsed = m.Model, used
			r.emit(harness.ContextUsage{Used: used, Window: r.ctxWindow})
		}
	}
	for _, b := range m.blocks() {
		switch b.Type {
		case "text":
			key := r.blockKey(r.finals, m.ID, "text")
			if strings.TrimSpace(b.Text) == "" {
				continue
			}
			r.emit(harness.ItemEvent{Item: model.Item{ID: key, ParentItemID: f.ParentToolUseID, Kind: model.ItemAssistantMessage, Status: model.ItemCompleted, Text: b.Text}})
		case "thinking":
			key := r.blockKey(r.finals, m.ID, "thinking")
			if strings.TrimSpace(b.Thinking) == "" {
				continue
			}
			r.emit(harness.ItemEvent{Item: model.Item{ID: key, ParentItemID: f.ParentToolUseID, Kind: model.ItemReasoning, Status: model.ItemCompleted, Text: b.Thinking}})
		case "tool_use", "server_tool_use":
			if b.Name == "TodoWrite" {
				r.emitPlan(b.Input)
				continue
			}
			if special(b.Name) {
				continue // shown as an approval card instead
			}
			it := r.toolItem(b.ID, b.Name, b.Input, f.ParentToolUseID)
			r.emit(harness.ItemEvent{Item: snapshot(it)})
		}
	}
}

func special(name string) bool { return name == "AskUserQuestion" || name == "ExitPlanMode" }

func (r *runtime) toolItem(id, name string, input json.RawMessage, parent string) *model.Item {
	if r.tools == nil {
		r.tools = map[string]*model.Item{}
	}
	it := r.tools[id]
	if it == nil {
		it = &model.Item{ID: id, Kind: model.ItemToolCall, Status: model.ItemInProgress, ParentItemID: parent,
			Tool: &model.ToolCall{Name: name, Kind: toolKind(name)}}
		r.tools[id] = it
	}
	if len(input) > 0 {
		it.Tool.Input = input
		it.Tool.Title, it.Tool.Paths = describeTool(name, input, r.cwd)
	} else if it.Tool.Title == "" {
		it.Tool.Title = name
	}
	return it
}

// snapshot copies a tool item for emitting: the read loop keeps updating the
// ToolCall (title, output) while consumers may still be reading the last event.
func snapshot(it *model.Item) model.Item {
	c := *it
	if it.Tool != nil {
		t := *it.Tool
		c.Tool = &t
	}
	return c
}

func (r *runtime) emitPlan(input json.RawMessage) {
	var in struct {
		Todos []struct {
			Content    string `json:"content"`
			Status     string `json:"status"`
			ActiveForm string `json:"activeForm"`
		} `json:"todos"`
	}
	if json.Unmarshal(input, &in) != nil {
		return
	}
	if r.plan == nil {
		r.plan = &model.Item{ID: fmt.Sprintf("plan:%d", time.Now().UnixNano()), Kind: model.ItemPlan, Status: model.ItemCompleted}
	}
	p := &model.Plan{}
	for _, t := range in.Todos {
		p.Entries = append(p.Entries, model.PlanEntry{Content: t.Content, Status: t.Status})
	}
	r.plan.Plan = p
	r.emit(harness.ItemEvent{Item: *r.plan})
}

func (r *runtime) onUser(f frame) {
	var m message
	if json.Unmarshal(f.Message, &m) != nil {
		return
	}
	if f.IsReplay {
		r.onEcho(&m)
	}
	for _, b := range m.blocks() {
		if b.Type != "tool_result" {
			continue
		}
		it := r.tools[b.ToolUseID]
		if it == nil {
			continue // TodoWrite, AskUserQuestion, ExitPlanMode
		}
		it.Tool.Output, it.Images = r.result(b.Content)
		it.Status = model.ItemCompleted
		if b.IsError {
			it.Status = model.ItemFailed
		}
		r.emit(harness.ItemEvent{Item: snapshot(it)})
		delete(r.tools, b.ToolUseID)
		if !b.IsError && it.ParentItemID == "" {
			r.onWorktree(it.Tool.Name, f.ToolUseResult)
		}
	}
}

// onEcho notes that Claude read a prompt steered into the turn.
func (r *runtime) onEcho(m *message) {
	var text strings.Builder
	for _, b := range m.blocks() {
		if b.Type == "text" {
			text.WriteString(b.Text)
		}
	}
	r.mu.Lock()
	if i := slices.Index(r.steers, text.String()); i >= 0 {
		r.steers = slices.Delete(r.steers, i, i+1)
	}
	r.mu.Unlock()
}

// onWorktree follows Claude into a worktree it made with EnterWorktree, and
// back out with ExitWorktree. A subagent's worktree is the subagent's.
func (r *runtime) onWorktree(tool string, result json.RawMessage) {
	var res struct {
		WorktreePath string `json:"worktreePath"`
		RestoredCwd  string `json:"restoredCwd"`
	}
	json.Unmarshal(result, &res)
	switch {
	case tool == "EnterWorktree" && res.WorktreePath != "":
		r.emit(harness.WorkdirChanged{Dir: res.WorktreePath})
	case tool == "ExitWorktree" && res.RestoredCwd != "":
		r.emit(harness.WorkdirChanged{Dir: res.RestoredCwd})
	}
}

// result splits a tool result into its text and images, e.g. a screenshot
// from an MCP tool or an image file Read returned.
func (r *runtime) result(raw json.RawMessage) (string, []model.ImageRef) {
	return toolResult(raw, r.keepImage)
}

// toolResult splits a tool result into its text and the images keep kept.
func toolResult(raw json.RawMessage, keep func(sourceType, data string) (model.ImageRef, bool)) (string, []model.ImageRef) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	var parts []struct {
		Type   string `json:"type"`
		Text   string `json:"text"`
		Source struct {
			Type string `json:"type"`
			Data string `json:"data"`
		} `json:"source"`
	}
	json.Unmarshal(raw, &parts)
	var b strings.Builder
	var images []model.ImageRef
	for _, p := range parts {
		text := p.Text
		if p.Type == "image" {
			if ref, ok := keep(p.Source.Type, p.Source.Data); ok {
				images = append(images, ref)
				continue
			}
			text = "[image]"
		} else if p.Type != "text" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(text)
	}
	return b.String(), images
}

func (r *runtime) keepImage(sourceType, data string) (model.ImageRef, bool) {
	if r.images == nil || sourceType != "base64" {
		return model.ImageRef{}, false
	}
	ref, err := r.images.PutBase64(data)
	if err != nil {
		if r.log != nil {
			r.log.Warn("could not keep an image from a tool result", "err", err)
		}
		return model.ImageRef{}, false
	}
	return ref, true
}

func (r *runtime) onResult(f frame) {
	r.mu.Lock()
	interrupted := r.interrupting
	forkPoint := r.forkPoint
	// Claude reads the steered prompts it hasn't read in a turn of its own,
	// which this one goes on in.
	goesOn := len(r.steers) > 0
	if !goesOn {
		r.inTurn, r.interrupting = false, false
	}
	pendingIDs := make([]string, 0, len(r.approvals))
	for id := range r.approvals {
		pendingIDs = append(pendingIDs, id)
	}
	r.approvals = map[string]*pending{}
	r.mu.Unlock()
	for _, id := range pendingIDs {
		r.emit(harness.ApprovalCancelled{ID: id})
	}
	// Tool calls that never got a result (e.g. after an interrupt) end here,
	// but those of subagents in the background go on.
	for id, it := range r.tools {
		if r.inBackground(it) {
			continue
		}
		it.Status = model.ItemFailed
		r.emit(harness.ItemEvent{Item: snapshot(it)})
		delete(r.tools, id)
	}
	if w := contextWindow(f, r.ctxModel); w > 0 && w != r.ctxWindow {
		r.ctxWindow = w
		if r.ctxUsed > 0 {
			r.emit(harness.ContextUsage{Used: r.ctxUsed, Window: w})
		}
	}
	ev := harness.TurnEnded{Status: model.TurnCompleted, ForkPoint: forkPoint}
	if f.Usage != nil {
		ev.Usage = &model.Usage{
			InputTokens: f.Usage.InputTokens, OutputTokens: f.Usage.OutputTokens,
			CacheReadTokens: f.Usage.CacheReadInputTokens, CacheWriteTokens: f.Usage.CacheCreationInputTokens,
			CostUSD: f.TotalCostUSD,
		}
	}
	r.mu.Lock()
	limitHit := r.limitHit
	if !goesOn {
		r.limitHit = nil
	}
	r.mu.Unlock()
	switch {
	case interrupted:
		ev.Status = model.TurnInterrupted
	case limitHit != nil:
		// Refused for the limit, whatever the result says.
		ev.Status, ev.Limit = model.TurnFailed, limitHit
		ev.Error = cmp.Or(f.Result, strings.Join(f.Errors, "; "), "usage limit reached")
	case f.IsError || (f.Subtype != "" && f.Subtype != "success"):
		ev.Status = model.TurnFailed
		ev.Error = f.Result
		if ev.Error == "" {
			ev.Error = strings.Join(f.Errors, "; ")
		}
		if ev.Error == "" {
			ev.Error = f.Subtype
		}
	}
	r.mu.Lock()
	if c := r.carried; c != nil {
		ev.Usage = addUsage(c.Usage, ev.Usage)
		r.carried = nil
	}
	if goesOn {
		r.carried = &ev
		gen := r.carryGen
		time.AfterFunc(carryTimeout, func() { r.endCarried(gen) })
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	r.emit(ev)
}

// carryTimeout is how long a turn waits for Claude to go on with prompts
// steered into it before it ends anyway: Claude starts at once.
var carryTimeout = 5 * time.Second

// endCarried ends the turn whose end onResult held, unless Claude went on
// with it since (carryGen).
func (r *runtime) endCarried(gen int) {
	r.mu.Lock()
	ev := r.carried
	if ev == nil || gen != r.carryGen {
		r.mu.Unlock()
		return
	}
	r.carried, r.steers = nil, nil
	r.inTurn, r.interrupting = false, false
	r.mu.Unlock()
	if r.log != nil {
		r.log.Warn("claude: steered prompts left unread")
	}
	r.emit(*ev)
}

// addUsage is the usage of a turn that Claude went on in, from its parts'.
// Results report the process's total cost so far, so the later one's is it.
func addUsage(a, b *model.Usage) *model.Usage {
	if a == nil || b == nil {
		return cmp.Or(b, a)
	}
	return &model.Usage{InputTokens: a.InputTokens + b.InputTokens, OutputTokens: a.OutputTokens + b.OutputTokens,
		CacheReadTokens: a.CacheReadTokens + b.CacheReadTokens, CacheWriteTokens: a.CacheWriteTokens + b.CacheWriteTokens,
		CostUSD: b.CostUSD}
}

// inBackground reports whether a tool call is a background subagent's.
func (r *runtime) inBackground(it *model.Item) bool {
	if it.ParentItemID == "" {
		return false
	}
	for id := range r.background {
		if r.taskTools[id] == it.ParentItemID {
			return true
		}
	}
	return false
}

// contextWindow finds the main model's window in a result's per-model usage
// (which also lists models used by subagents and background calls).
func contextWindow(f frame, mainModel string) int64 {
	var max int64
	for name, u := range f.ModelUsage {
		if mainModel != "" && (name == mainModel || u.CanonicalModel == mainModel) {
			return u.ContextWindow
		}
		if u.ContextWindow > max {
			max = u.ContextWindow
		}
	}
	return max
}

type canUseTool struct {
	Subtype              string          `json:"subtype"`
	ToolName             string          `json:"tool_name"`
	DisplayName          string          `json:"display_name"`
	Input                json.RawMessage `json:"input"`
	Description          string          `json:"description"`
	DecisionReason       string          `json:"decision_reason"`
	BlockedPath          string          `json:"blocked_path"`
	PermissionSuggestion json.RawMessage `json:"permission_suggestions"`
	ToolUseID            string          `json:"tool_use_id"`
}

func (r *runtime) onControlRequest(f frame) {
	var req canUseTool
	json.Unmarshal(f.Request, &req)
	if req.Subtype != "can_use_tool" {
		r.conn.respondError(f.RequestID, "unsupported control request "+req.Subtype)
		return
	}
	p := &pending{toolName: req.ToolName, input: req.Input, suggestions: req.PermissionSuggestion}
	ap := model.Approval{ToolName: req.ToolName, Input: req.Input}
	switch req.ToolName {
	case "AskUserQuestion":
		p.special = model.SpecialQuestion
		var in struct {
			Questions []model.Question `json:"questions"`
		}
		json.Unmarshal(req.Input, &in)
		ap.Special, ap.Questions, ap.Title = model.SpecialQuestion, in.Questions, "Claude has a question"
		ap.Options = []model.ApprovalOption{
			{ID: "allow", Label: "Submit", Kind: model.OptionAllowOnce},
			{ID: "deny", Label: "Skip", Kind: model.OptionDeny},
		}
	case "ExitPlanMode":
		p.special = model.SpecialPlan
		var in struct {
			Plan string `json:"plan"`
		}
		json.Unmarshal(req.Input, &in)
		ap.Special, ap.PlanText, ap.Title = model.SpecialPlan, in.Plan, "Ready to code?"
		ap.Options = []model.ApprovalOption{
			{ID: "allow", Label: "Build with auto mode", Kind: model.OptionAllowOnce},
			{ID: "yolo", Label: "Yolo", Kind: model.OptionAllowSession},
			{ID: "deny", Label: "Continue planning", Kind: model.OptionDeny},
		}
	default:
		ap.ToolItemID = req.ToolUseID
		ap.Title, _ = describeTool(req.ToolName, req.Input, r.cwd)
		ap.Detail = req.DecisionReason
		if ap.Detail == "" && req.BlockedPath != "" {
			ap.Detail = "Outside the workspace: " + req.BlockedPath
		}
		ap.Options = []model.ApprovalOption{{ID: "allow", Label: "Allow", Kind: model.OptionAllowOnce}}
		if l := sessionLabel(req.PermissionSuggestion); l != "" {
			ap.Options = append(ap.Options, model.ApprovalOption{ID: "allow_session", Label: l, Kind: model.OptionAllowSession})
		}
		ap.Options = append(ap.Options, model.ApprovalOption{ID: "deny", Label: "Deny", Kind: model.OptionDeny})
		if it := r.tools[req.ToolUseID]; it != nil && it.Status != model.ItemPending {
			it.Status = model.ItemPending
			r.emit(harness.ItemEvent{Item: snapshot(it)})
		}
	}
	r.mu.Lock()
	r.approvals[f.RequestID] = p
	r.mu.Unlock()
	r.emit(harness.ApprovalEvent{ID: f.RequestID, Approval: ap})
}
