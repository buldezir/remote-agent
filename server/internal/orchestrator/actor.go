package orchestrator

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"remote-agent/internal/gitx"
	"remote-agent/internal/harness"
	"remote-agent/internal/model"
	"remote-agent/internal/store"
)

const flushInterval = 100 * time.Millisecond

type queuedPrompt struct {
	item     *model.Item
	input    harness.Input
	queuedAt time.Time
	reportTo string // the session whose agent sent it, which its turn reports to (reports.go)
}

type pendingApproval struct {
	adapterID string
	gen       int
}

type actor struct {
	o       *Orchestrator
	mu      sync.Mutex
	sess    *model.Session
	project *model.Project // fixed; whether it's a git repository is git
	git     atomic.Bool    // RefreshGit sets it when the folder becomes one

	rt              harness.Runtime
	rtGen           int
	runtimeNativeID string
	runtimePrompted bool
	rtHandoff       bool // the runtime is a fresh conversation, which the first prompt brings the transcript to
	// The session's model changed while the agent couldn't take it: during
	// a turn, which goes on with the model it started with. The next turn
	// gives it to the agent (modelPending), or starts the agent again with
	// it (reopenModel) once that stops no background work.
	modelPending bool
	reopenModel  bool
	starting     bool       // startTurn waits for the agent to take the model, without a.mu
	modelMu      sync.Mutex // one setModel at a time
	archiving    bool

	turn      *model.Turn
	lastTurnN int
	queue     []queuedPrompt
	holds     int      // sendNow calls interrupting the turn; the queue waits for them
	note      string   // prepended to the next prompt (e.g. after a revert)
	reportTo  []string // the sessions whose agents the running turn reports to (reports.go)

	keyToID   map[string]string          // adapter item key -> item id (per runtime)
	items     map[string]*model.Item     // live items of the current turn, by id
	flushed   map[string]bool            // ids persisted at least once
	approvals map[string]pendingApproval // approval item id -> adapter id
	linked    map[string]linkedImage     // image files replies linked to, by path
	dirty     []string
	timer     *time.Timer

	lastActive time.Time
	deleted    bool // the session is gone from the store; nothing more is written
}

func newActor(o *Orchestrator, s *model.Session, p *model.Project) *actor {
	a := &actor{
		o: o, sess: s, project: p, lastActive: time.Now(),
		keyToID: map[string]string{}, items: map[string]*model.Item{}, flushed: map[string]bool{},
		approvals: map[string]pendingApproval{},
	}
	a.git.Store(p != nil && p.IsGitRepo)
	return a
}

// isGit reports whether the project is a git repository, as far as rad
// knows: the project as the actor was made, or RefreshGit since.
func (a *actor) isGit() bool {
	return a.project != nil && a.git.Load()
}

func (a *actor) write(ctx context.Context, f func(w *store.W) error) error {
	if a.deleted {
		return errorf(CodeNotFound, "session %s not found", a.sess.ID)
	}
	_, err := a.o.st.Write(ctx, func(w *store.W) error {
		if err := f(w); err != nil {
			return err
		}
		return w.SetItemCount(a.sess.ID, a.sess.ItemCount)
	})
	if err != nil {
		a.o.log.Error("persist failed", "session", a.sess.ID, "err", err)
	}
	return err
}

func (a *actor) newItem(kind model.ItemKind, status model.ItemStatus) *model.Item {
	a.sess.ItemCount++
	it := &model.Item{ID: store.NewID(), SessionID: a.sess.ID, Order: a.sess.ItemCount, Kind: kind, Status: status}
	if a.turn != nil {
		it.TurnID = a.turn.ID
	}
	return it
}

func (a *actor) putItem(w *store.W, it *model.Item) error {
	a.flushed[it.ID] = true
	cp := *it
	return w.PutItem(&cp)
}

func (a *actor) putSession(w *store.W) error {
	cp := *a.sess
	err := w.PutSession(&cp)
	a.sess.UpdatedAt = cp.UpdatedAt // which markRead keeps
	return err
}

// prompt records the user message and starts a turn, or queues it. With
// steer, a prompt sent while a turn runs joins that turn where the agent
// can take it (steerLocked), and is queued where it can't.
func (a *actor) prompt(ctx context.Context, text string, refs []model.ImageRef, files []harness.Image, commandID string, steer bool) (*model.Item, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	it, err := a.promptLocked(ctx, text, refs, files, commandID, false)
	if err != nil || !steer || it.Status != model.ItemQueued {
		return it, err
	}
	i := slices.IndexFunc(a.queue, func(q queuedPrompt) bool { return q.item.ID == it.ID })
	if _, can := a.rt.(harness.Steerer); i < 0 || !can || isCommand(a.queue[i].input) {
		return it, nil // it waits, as where the agent can't take it
	}
	q := a.queue[i]
	if ok, err := a.steerLocked(ctx, i); err != nil {
		// It waits in the queue, as any prompt sent during a turn does.
		a.o.log.Warn("steer failed; the prompt is queued", "session", a.sess.ID, "err", err)
	} else if ok {
		cp := *q.item
		return &cp, nil
	}
	return it, nil
}

// sendDraft sends the session's draft as prompt does, and removes it.
func (a *actor) sendDraft(ctx context.Context, commandID string) (*model.Item, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var d model.Draft // none: a retry of a send that went, which its receipt answers
	if a.sess.Draft != nil {
		d = *a.sess.Draft
	}
	ids := make([]string, len(d.Images))
	for i, ref := range d.Images {
		ids[i] = ref.ID
	}
	_, files, err := a.o.images(ids)
	if err != nil {
		return nil, err
	}
	return a.promptLocked(ctx, d.Text, d.Images, files, commandID, true)
}

// promptLocked is prompt, with a.mu held. With draft, the prompt is the
// session's draft, which goes with the user message.
func (a *actor) promptLocked(ctx context.Context, text string, refs []model.ImageRef, files []harness.Image, commandID string, draft bool) (*model.Item, error) {
	if a.deleted {
		return nil, errorf(CodeNotFound, "session %s not found", a.sess.ID)
	}
	if a.sess.Archived || a.archiving {
		return nil, errorf(CodeConflict, "session is archived")
	}
	if res, ok, err := a.o.receipt(ctx, commandID); err != nil {
		return nil, err
	} else if ok {
		var prev model.Item
		return &prev, json.Unmarshal(res, &prev)
	}
	saved := a.sess.Draft
	if draft {
		if saved == nil {
			return nil, errorf(CodeConflict, "the session has no draft")
		}
		a.sess.Draft = nil
	}
	it := a.newItem(model.ItemUserMessage, model.ItemQueued)
	it.TurnID = "" // set when its turn starts
	it.Text, it.Images = text, refs
	retitle := a.untitled()
	if retitle {
		a.sess.Title = titleFrom(text)
	}
	if err := a.write(ctx, func(w *store.W) error {
		if err := a.putItem(w, it); err != nil {
			return err
		}
		if retitle || draft {
			if err := a.putSession(w); err != nil {
				return err
			}
		}
		return w.PutReceipt(commandID, it)
	}); err != nil {
		a.sess.Draft = saved // still there to send again
		return nil, err
	}
	if retitle {
		ws := a.sess.Workspace
		a.o.nameSession(a.sess.ID, a.projectName(), text, true, ws.Kind == model.WorkspaceWorktree && isProvisional(ws.Branch, a.sess.ID))
	}
	a.lastActive = time.Now()
	attrs := []any{"chars", utf8.RuneCountInString(text), "lines", strings.Count(text, "\n") + 1}
	if len(refs) > 0 {
		attrs = append(attrs, "images", len(refs))
	}
	busy := a.turn != nil || a.holds > 0
	a.o.log.Info("prompt", a.logAttrs(append(attrs, "queued", busy, "device", clientOf(ctx))...)...)
	q := queuedPrompt{it, harness.Input{Text: text, Images: files}, time.Now(), reportToOf(ctx)}
	if busy {
		a.queue = append(a.queue, q)
		cp := *it // the queued item is updated when its turn starts
		return &cp, nil
	}
	return it, a.startTurn(ctx, q)
}

// untitled reports whether the session has the default title still, which
// its first prompt or draft replaces. A title the user chose stays.
func (a *actor) untitled() bool {
	return !a.sess.CustomTitle && (a.sess.Title == "" || a.sess.Title == "New session")
}

func (a *actor) projectName() string {
	if a.project == nil {
		return ""
	}
	return a.project.Name
}

// logAttrs describes the session for the log, leaving out the conversation:
// no prompt text, and no title, which is made from the first prompt.
func (a *actor) logAttrs(extra ...any) []any {
	s := a.sess
	attrs := []any{"session", s.ID}
	if a.project != nil {
		attrs = append(attrs, "project", a.project.Name)
	}
	attrs = append(attrs, "harness", s.Harness)
	m, effort := s.Model, s.Effort
	if s.ModelInfo != nil {
		m, effort = s.ModelInfo.ID, s.ModelInfo.Effort
	}
	for _, kv := range [][2]string{{"model", m}, {"effort", effort}, {"mode", s.Mode}, {"branch", s.Workspace.Branch}} {
		if kv[1] != "" {
			attrs = append(attrs, kv[0], kv[1])
		}
	}
	if s.Workspace.Kind == model.WorkspaceWorktree {
		attrs = append(attrs, "worktree", true)
	}
	return append(attrs, extra...)
}

func (a *actor) startTurn(ctx context.Context, q queuedPrompt) error {
	if a.rt != nil && (a.modelPending || a.reopenModel) {
		a.starting = true
		a.applyModelLocked(ctx)
		a.starting = false
		if a.deleted || a.archiving || a.sess.Archived {
			// Archived or deleted while the agent took the model: the
			// prompt goes as the queue does.
			q.item.Status = model.ItemCancelled
			a.write(ctx, func(w *store.W) error { return a.putItem(w, q.item) })
			a.failQueue(ctx)
			return errorf(CodeConflict, "session is archived")
		}
	}
	if a.rt == nil {
		if err := a.open(ctx); err != nil {
			if harness.IsAuthError(err.Error()) {
				a.o.reg.SignedOut(a.sess.Harness, "Signed out: "+err.Error())
			}
			q.item.Status = model.ItemFailed
			e := a.newItem(model.ItemError, model.ItemCompleted)
			e.Text = "Could not start " + a.sess.Harness + ": " + err.Error()
			a.sess.Status, a.sess.Error = model.SessionError, err.Error()
			a.reportTo = nil
			a.addReport(q.reportTo)
			to := a.takeReports()
			a.write(ctx, func(w *store.W) error {
				if err := a.putItem(w, q.item); err != nil {
					return err
				}
				if err := a.putItem(w, e); err != nil {
					return err
				}
				return a.putSession(w)
			})
			a.o.sendReports(*a.sess, "", model.TurnFailed, e.Text, to)
			a.failQueue(ctx)
			return err
		}
	}
	turn := a.newTurn(ctx)
	a.addReport(q.reportTo)
	a.o.log.Info("turn started", "session", a.sess.ID, "turn", turn.N, "waited", time.Since(q.queuedAt).Round(time.Millisecond))
	q.item.TurnID, q.item.Status = turn.ID, model.ItemCompleted
	if q.item.Order < a.sess.ItemCount {
		// It waited in the queue: move it below the previous turn's output.
		a.sess.ItemCount++
		q.item.Order = a.sess.ItemCount
	}
	if err := a.write(ctx, func(w *store.W) error {
		if err := w.PutTurn(turn); err != nil {
			return err
		}
		if err := a.putItem(w, q.item); err != nil {
			return err
		}
		return a.putSession(w)
	}); err != nil {
		return err
	}
	in := q.input
	// The notes wait out a /compact for the next prompt: Codex compacts
	// without the prompt's text, and Claude and Pi take it as instructions
	// for the summary.
	handed := false
	if _, compact := in.Command(harness.Compact.Name); !compact {
		var notes []string
		handed = a.rtHandoff
		if handed {
			notes = append(notes, a.handoff(ctx, q.item.ID))
		}
		if a.note != "" {
			notes = append(notes, a.note)
			a.note = ""
		}
		if note := strings.Join(notes, "\n\n"); note != "" {
			if strings.HasPrefix(strings.TrimSpace(in.Text), "/") || strings.HasPrefix(strings.TrimSpace(in.Text), "$") {
				in.Text = strings.TrimSpace(in.Text) + "\n\n" + note
			} else {
				in.Text = strings.TrimSuffix(note+"\n\n"+in.Text, "\n\n")
			}
		}
		in = a.withMentions(in, q.input.Text)
	}
	if err := a.rt.Prompt(ctx, in); err != nil {
		a.endTurn(ctx, harness.TurnEnded{Status: model.TurnFailed, Error: err.Error()})
		return err
	}
	if handed {
		a.rtHandoff = false
		if a.sess.HandoffFrom != "" {
			a.sess.HandoffFrom = ""
			a.write(ctx, a.putSession)
		}
	}
	a.runtimePrompted = true
	a.persistNativeID(ctx)
	return nil
}

// newTurn makes the next turn the current one, with a checkpoint of the
// files before it, and the session running.
func (a *actor) newTurn(ctx context.Context) *model.Turn {
	n := a.lastTurnN + 1
	turn := &model.Turn{ID: store.NewID(), SessionID: a.sess.ID, N: n, Status: model.TurnRunning, StartedAt: time.Now().UTC()}
	if !a.isGit() {
		a.o.RefreshGit(ctx, a.project) // git init since the project was added?
	}
	turn.CheckpointBefore = a.checkpoint(ctx, n, "before")
	a.refreshBranch(ctx)
	a.turn, a.lastTurnN = turn, n
	a.reportTo = nil
	a.sess.Status, a.sess.Error = model.SessionRunning, ""
	return turn
}

// onTurnStarted records a turn the agent began on its own, with no prompt:
// its notice, if any, is the turn's first item.
func (a *actor) onTurnStarted(ctx context.Context, ev harness.TurnStarted) {
	if a.turn != nil {
		return
	}
	a.runtimePrompted = true
	a.persistNativeID(ctx)
	turn := a.newTurn(ctx)
	a.o.log.Info("turn started", "session", a.sess.ID, "turn", turn.N, "by", "agent")
	var notice *model.Item
	if ev.Notice != "" {
		notice = a.newItem(model.ItemNotice, model.ItemCompleted)
		notice.Text = ev.Notice
	}
	a.write(ctx, func(w *store.W) error {
		if err := w.PutTurn(turn); err != nil {
			return err
		}
		if notice != nil {
			if err := a.putItem(w, notice); err != nil {
				return err
			}
		}
		return a.putSession(w)
	})
}

func (a *actor) open(ctx context.Context) error {
	h, ok := a.o.reg.Get(a.sess.Harness)
	if !ok {
		return fmt.Errorf("harness %q is not configured", a.sess.Harness)
	}
	opts := a.openOptions()
	rt, err := h.Open(ctx, opts)
	if err != nil && opts.ResumeID != "" && ctx.Err() == nil {
		fork := opts.Fork
		if fork {
			a.o.log.Warn("fork failed; the conversation goes to the agent as text", "session", a.sess.ID, "err", err)
		} else {
			a.o.log.Warn("resume failed; starting a fresh conversation", "session", a.sess.ID, "err", err)
		}
		opts.ResumeID, opts.Fork, opts.ForkAt = "", false, ""
		rt, err = h.Open(ctx, opts)
		if err == nil {
			n := a.newItem(model.ItemNotice, model.ItemCompleted)
			n.Text = "Could not resume the previous conversation; started a new one."
			if fork {
				n.Text = "Could not copy the conversation into the fork; the agent gets it as text with the next prompt."
			}
			a.write(ctx, func(w *store.W) error { return a.putItem(w, n) })
		}
	}
	if err != nil {
		return err
	}
	a.attachRuntime(rt, opts)
	return nil
}

func (a *actor) openOptions() harness.OpenOptions {
	opts := harness.OpenOptions{
		SessionID: a.sess.ID, Cwd: a.sess.Workspace.Path, Model: a.sess.Model, Effort: a.sess.Effort, Mode: a.sess.Mode,
		ResumeID: a.sess.NativeID, Log: a.o.log.With("session", a.sess.ID, "harness", a.sess.Harness),
		Instructions: instructions,
	}
	if a.o.opt.Images != nil {
		opts.Images = a.o.opt.Images
	}
	if a.o.opt.LogsDir != "" {
		opts.DiagPath = filepath.Join(a.o.opt.LogsDir, a.sess.ID+".ndjson")
	}
	if m := a.o.opt.MCP; m != nil {
		opts.MCP = &harness.MCPServer{URL: m.URL, Token: a.o.AgentToken(a.sess.ID), Command: m.Command}
	}
	if a.pendingFork() {
		a.forkOptions(&opts)
	}
	return opts
}

// attachRuntime makes rt, opened with opts, the session's runtime.
func (a *actor) attachRuntime(rt harness.Runtime, opts harness.OpenOptions) {
	a.rtGen++
	a.rt = rt
	a.runtimeNativeID = rt.NativeID()
	a.runtimePrompted = false
	a.rtHandoff = (a.pendingFork() && !opts.Fork) || a.sess.HandoffFrom != ""
	a.keyToID = map[string]string{}
	go a.loop(a.rtGen, rt)
}

func (a *actor) persistNativeID(ctx context.Context) {
	if a.runtimePrompted && a.runtimeNativeID != "" && a.runtimeNativeID != a.sess.NativeID {
		a.sess.NativeID = a.runtimeNativeID
		a.write(ctx, a.putSession)
	}
}

// loop consumes runtime events until the runtime closes its channel.
func (a *actor) loop(gen int, rt harness.Runtime) {
	exited := false
	for ev := range rt.Events() {
		a.mu.Lock()
		if gen == a.rtGen && a.rt != nil {
			a.handle(gen, ev)
		}
		if _, ok := ev.(harness.Exited); ok {
			exited = true
		}
		a.mu.Unlock()
	}
	if !exited {
		a.mu.Lock()
		if gen == a.rtGen && a.rt != nil {
			a.handle(gen, harness.Exited{Err: fmt.Errorf("event stream closed")})
		}
		a.mu.Unlock()
	}
}

func (a *actor) handle(gen int, ev harness.Event) {
	ctx := context.Background()
	a.lastActive = time.Now()
	switch ev := ev.(type) {
	case harness.ItemEvent:
		a.onItem(ctx, ev.Item)
	case harness.ApprovalEvent:
		a.onApproval(ctx, gen, ev)
	case harness.ApprovalCancelled:
		a.onApprovalCancelled(ctx, ev.ID)
	case harness.ApprovalResolved:
		a.onApprovalResolved(ctx, ev)
	case harness.TurnStarted:
		a.onTurnStarted(ctx, ev)
	case harness.TurnEnded:
		a.endTurn(ctx, ev)
	case harness.NativeID:
		a.runtimeNativeID = ev.ID
		a.persistNativeID(ctx)
	case harness.ModeChanged:
		if ev.Mode != a.sess.Mode {
			a.sess.Mode = ev.Mode
			a.write(ctx, a.putSession)
		}
	case harness.ContextUsage:
		c := model.ContextUsage{Used: ev.Used, Window: ev.Window}
		if c.Window == 0 && a.sess.Context != nil {
			c.Window = a.sess.Context.Window
		}
		if a.sess.Context == nil || *a.sess.Context != c {
			a.sess.Context = &c
			a.write(ctx, a.putSession)
		}
	case harness.ModelInfo:
		m := model.ModelInfo{ID: ev.ID, Name: ev.Name, Effort: ev.Effort}
		if a.sess.ModelInfo == nil || *a.sess.ModelInfo != m {
			a.sess.ModelInfo = &m
			a.write(ctx, a.putSession)
		}
	case harness.WorkdirChanged:
		a.onWorkdir(ctx, ev.Dir)
	case harness.UsageLimits:
		a.o.setLimits(ctx, a.sess.Harness, ev.Limits)
	case harness.BackgroundTasks:
		if !slices.Equal(ev.Tasks, a.sess.BackgroundTasks) {
			a.sess.BackgroundTasks = ev.Tasks
			a.write(ctx, a.putSession)
		}
	case harness.Exited:
		a.onExit(ctx, ev.Err)
	}
}

func (a *actor) onItem(ctx context.Context, in model.Item) {
	id, known := a.keyToID[in.ID]
	var it *model.Item
	if known {
		it = a.items[id]
	}
	if it == nil {
		it = a.newItem(in.Kind, in.Status)
		if known {
			it.ID = id // update for an item from an earlier turn
		}
		a.keyToID[in.ID] = it.ID
		a.items[it.ID] = it
	}
	it.Kind, it.Status, it.Text, it.Tool, it.Plan, it.Images = in.Kind, in.Status, in.Text, in.Tool, in.Plan, in.Images
	if it.Kind == model.ItemAssistantMessage {
		var linked []model.ImageRef
		it.Text, linked = a.linkImages(it.Text)
		it.Images = append(slices.Clip(it.Images), linked...)
	}
	if in.ParentItemID != "" {
		it.ParentItemID = a.keyToID[in.ParentItemID]
	}
	if it.Tool != nil && len(it.Tool.Output) > model.MaxToolOutput {
		t := *it.Tool
		t.Output = "…\n" + t.Output[len(t.Output)-model.MaxToolOutput:]
		it.Tool = &t
	}
	if a.flushed[it.ID] && it.Status == model.ItemInProgress {
		a.markDirty(it.ID)
		return
	}
	a.flush(ctx, it.ID)
}

func (a *actor) markDirty(id string) {
	if !slices.Contains(a.dirty, id) {
		a.dirty = append(a.dirty, id)
	}
	if a.timer == nil {
		a.timer = time.AfterFunc(flushInterval, func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.timer = nil
			a.flush(context.Background())
		})
	}
}

// flush persists dirty items followed by extra ids, in that order.
func (a *actor) flush(ctx context.Context, extra ...string) {
	ids := append(a.dirty, extra...)
	a.dirty = nil
	if a.timer != nil {
		a.timer.Stop()
		a.timer = nil
	}
	if len(ids) == 0 {
		return
	}
	a.write(ctx, func(w *store.W) error {
		seen := map[string]bool{}
		for _, id := range ids {
			if it := a.items[id]; it != nil && !seen[id] {
				seen[id] = true
				if err := a.putItem(w, it); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (a *actor) onApproval(ctx context.Context, gen int, ev harness.ApprovalEvent) {
	ap := ev.Approval
	if ap.ToolItemID != "" {
		ap.ToolItemID = a.keyToID[ap.ToolItemID]
	}
	it := a.newItem(model.ItemApproval, model.ItemPending)
	it.Approval = &ap
	a.items[it.ID] = it
	a.approvals[it.ID] = pendingApproval{adapterID: ev.ID, gen: gen}
	a.sess.Status = model.SessionAwaitingApproval
	a.sess.Unread = true
	ids := append(a.dirty, it.ID)
	a.dirty = nil
	a.write(ctx, func(w *store.W) error {
		for _, id := range ids {
			if x := a.items[id]; x != nil {
				if err := a.putItem(w, x); err != nil {
					return err
				}
			}
		}
		return a.putSession(w)
	})
}

func (a *actor) approvalItemByAdapterID(adapterID string) string {
	for id, p := range a.approvals {
		if p.adapterID == adapterID && p.gen == a.rtGen {
			return id
		}
	}
	return ""
}

func (a *actor) onApprovalCancelled(ctx context.Context, adapterID string) {
	id := a.approvalItemByAdapterID(adapterID)
	if id == "" {
		return
	}
	delete(a.approvals, id)
	it := a.items[id]
	if it == nil {
		return
	}
	it.Status = model.ItemCancelled
	a.syncStatus()
	a.write(ctx, func(w *store.W) error {
		if err := a.putItem(w, it); err != nil {
			return err
		}
		return a.putSession(w)
	})
}

// onApprovalResolved records the answer the adapter gave a pending approval
// itself, as if the user had chosen that option.
func (a *actor) onApprovalResolved(ctx context.Context, ev harness.ApprovalResolved) {
	id := a.approvalItemByAdapterID(ev.ID)
	if id == "" {
		return
	}
	delete(a.approvals, id)
	it := a.items[id]
	if it == nil || it.Approval == nil {
		return
	}
	ap := *it.Approval
	ap.Decision = &model.Decision{OptionID: ev.OptionID, At: time.Now().UTC()}
	it.Approval = &ap
	it.Status = model.ItemResolved
	a.syncStatus()
	a.write(ctx, func(w *store.W) error {
		if err := a.putItem(w, it); err != nil {
			return err
		}
		return a.putSession(w)
	})
}

// syncStatus derives the session status from the current turn and approvals.
func (a *actor) syncStatus() {
	switch {
	case len(a.approvals) > 0:
		a.sess.Status = model.SessionAwaitingApproval
	case a.turn != nil:
		a.sess.Status = model.SessionRunning
	case a.sess.Status != model.SessionError:
		a.sess.Status = model.SessionIdle
	}
}

func (a *actor) respond(ctx context.Context, approvalID string, r harness.Response, commandID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if res, ok, err := a.o.receipt(ctx, commandID); err != nil {
		return err
	} else if ok && res != nil {
		return nil
	}
	p, ok := a.approvals[approvalID]
	it := a.items[approvalID]
	if !ok || it == nil || a.rt == nil || p.gen != a.rtGen {
		return errorf(CodeConflict, "approval is no longer pending")
	}
	valid := false
	for _, opt := range it.Approval.Options {
		if opt.ID == r.OptionID {
			valid = true
		}
	}
	if !valid {
		return errorf(CodeInvalid, "unknown option %q", r.OptionID)
	}
	if err := a.rt.Respond(ctx, p.adapterID, r); err != nil {
		return err
	}
	delete(a.approvals, approvalID)
	ap := *it.Approval
	ap.Decision = &model.Decision{OptionID: r.OptionID, Message: r.Message, Answers: r.Answers, At: time.Now().UTC()}
	it.Approval = &ap
	it.Status = model.ItemResolved
	a.syncStatus()
	return a.write(ctx, func(w *store.W) error {
		if err := a.putItem(w, it); err != nil {
			return err
		}
		if err := a.putSession(w); err != nil {
			return err
		}
		return w.PutReceipt(commandID, map[string]bool{"ok": true})
	})
}

// endTurn finalizes the current turn and starts the next queued prompt.
func (a *actor) endTurn(ctx context.Context, ev harness.TurnEnded) {
	turn := a.turn
	if turn == nil {
		return
	}
	a.dirty = nil
	if a.timer != nil {
		a.timer.Stop()
		a.timer = nil
	}
	var changed []*model.Item
	carried := map[string]*model.Item{}
	for id, it := range a.items {
		switch {
		case it.Kind == model.ItemApproval && it.Status == model.ItemPending:
			it.Status = model.ItemCancelled
			delete(a.approvals, id)
		case open(it) && a.goesOn(it):
			carried[id] = it
			continue
		case open(it):
			it.Status = model.ItemCompleted
			if it.Kind == model.ItemToolCall && ev.Status != model.TurnCompleted {
				it.Status = model.ItemFailed
			}
		}
		changed = append(changed, it)
	}
	slices.SortFunc(changed, func(x, y *model.Item) int { return int(x.Order - y.Order) })
	if ev.Status == "" {
		ev.Status = model.TurnCompleted
	}
	now := time.Now().UTC()
	turn.Status, turn.Usage, turn.Error, turn.EndedAt, turn.ForkPoint = ev.Status, ev.Usage, ev.Error, &now, ev.ForkPoint
	turn.CheckpointAfter = a.checkpoint(ctx, turn.N, "after")
	a.refreshBranch(ctx)
	if a.isGit() {
		a.o.nudgePullRequest(a.sess.ID) // the agent may have pushed, or opened one
	}
	if ev.Status == model.TurnFailed && ev.Limit != nil {
		// Which limit, and when it resets, rather than the agent's words.
		turn.Error = limitError(a.o.agentName(a.sess.Harness), *ev.Limit, now)
	}
	if turn.Error != "" {
		e := a.newItem(model.ItemError, model.ItemCompleted)
		e.Text = turn.Error
		if ev.Status == model.TurnFailed {
			e.Limit = ev.Limit
		}
		changed = append(changed, e)
	}
	a.turn = nil
	a.lastActive = time.Now()
	a.syncStatus()
	a.sess.Unread = true
	a.logTurnEnd(turn)
	reportTo := a.takeReports() // before the status is written, which ends the waits
	switch {
	case ev.Status == model.TurnFailed && harness.IsAuthError(ev.Error):
		line, _, _ := strings.Cut(strings.TrimSpace(ev.Error), "\n")
		a.o.reg.SignedOut(a.sess.Harness, "Signed out: "+line)
	case ev.Status == model.TurnCompleted:
		a.o.reg.SignedIn(a.sess.Harness)
	}
	a.write(ctx, func(w *store.W) error {
		for _, it := range changed {
			if err := a.putItem(w, it); err != nil {
				return err
			}
		}
		if err := w.PutTurn(turn); err != nil {
			return err
		}
		return a.putSession(w)
	})
	a.items = carried
	a.o.sendReports(*a.sess, turn.ID, turn.Status, turn.Error, reportTo)
	if slices.Contains(renamesAfter, turn.N) && ev.Status != model.TurnFailed && !a.sess.CustomTitle && !a.sess.Archived && !a.archiving && !a.deleted {
		a.o.renameFromWork(a.sess.ID, a.projectName(), "")
	}
	if a.rt != nil { // else the agent exited, which cancels the queue
		a.startNext(ctx)
	}
}

// startNext starts the first queued prompt, unless a turn is running or a
// sendNow is still interrupting one.
func (a *actor) startNext(ctx context.Context) {
	if len(a.queue) == 0 || a.turn != nil || a.holds > 0 {
		return
	}
	next := a.queue[0]
	a.queue = a.queue[1:]
	a.startTurn(ctx, next)
}

func open(it *model.Item) bool {
	return it.Status == model.ItemInProgress || it.Status == model.ItemPending
}

// goesOn reports whether an unfinished item outlives its turn: it is a
// background subagent's, under a tool call that has returned or that an
// earlier turn made.
func (a *actor) goesOn(it *model.Item) bool {
	if it.ParentItemID == "" {
		return false
	}
	parent := a.items[it.ParentItemID]
	return parent == nil || parent.Status == model.ItemCompleted
}

func (a *actor) logTurnEnd(t *model.Turn) {
	attrs := []any{"turn", t.N, "status", t.Status, "duration", t.EndedAt.Sub(t.StartedAt).Round(time.Millisecond)}
	if c := a.sess.Context; c != nil && c.Window > 0 {
		attrs = append(attrs, "context", fmt.Sprintf("%d%%", c.Used*100/c.Window))
	}
	if u := t.Usage; u != nil {
		attrs = append(attrs, "input_tokens", u.InputTokens+u.CacheReadTokens+u.CacheWriteTokens, "output_tokens", u.OutputTokens)
		if u.CostUSD > 0 {
			attrs = append(attrs, "cost_usd", fmt.Sprintf("%.4f", u.CostUSD))
		}
	}
	if t.Error != "" {
		attrs = append(attrs, "error", t.Error)
	}
	level := slog.LevelInfo
	if t.Status == model.TurnFailed {
		level = slog.LevelWarn
	}
	a.o.log.Log(context.Background(), level, "turn ended", a.logAttrs(attrs...)...)
}

func (a *actor) failQueue(ctx context.Context) {
	if len(a.queue) == 0 {
		return
	}
	q := a.queue
	a.queue = nil
	a.write(ctx, func(w *store.W) error {
		for _, p := range q {
			p.item.Status = model.ItemCancelled
			if err := a.putItem(w, p.item); err != nil {
				return err
			}
		}
		return nil
	})
}

func (a *actor) onExit(ctx context.Context, err error) {
	a.rt = nil
	a.rtGen++
	a.modelPending, a.reopenModel = false, false // the next start takes the session's
	// An idle agent stopped after idle_timeout, or one that quit between
	// turns, is no news: the session keeps its updatedAt, by which the
	// clients order it and show its age.
	news := err != nil || len(a.sess.BackgroundTasks) > 0
	a.sess.BackgroundTasks = nil // they end with the agent's process
	if a.turn != nil {
		msg := ""
		if err != nil {
			msg = "Agent exited: " + err.Error()
		}
		st := model.TurnInterrupted
		if err != nil {
			st = model.TurnFailed
		}
		a.endTurn(ctx, harness.TurnEnded{Status: st, Error: msg})
	}
	a.failQueue(ctx)
	if err != nil {
		a.sess.Status, a.sess.Error = model.SessionError, err.Error()
	} else {
		a.syncStatus()
	}
	// What background subagents left unfinished ends with the process.
	var left []*model.Item
	for _, it := range a.items {
		if open(it) {
			it.Status = model.ItemFailed
			left = append(left, it)
		}
	}
	a.items = map[string]*model.Item{}
	news = news || len(left) > 0
	a.write(ctx, func(w *store.W) error {
		for _, it := range left {
			if err := a.putItem(w, it); err != nil {
				return err
			}
		}
		if !news {
			cp := *a.sess
			return w.PutSessionKeepingTime(&cp)
		}
		return a.putSession(w)
	})
}

// detach takes the runtime away from the actor, finalizing state as if it
// exited. The caller must Close the returned runtime without holding a.mu.
func (a *actor) detach(reason string) harness.Runtime {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.detachLocked(reason)
}

func (a *actor) detachLocked(reason string) harness.Runtime {
	rt := a.rt
	if rt == nil {
		return nil
	}
	a.onExit(context.Background(), nil)
	if reason != "" {
		a.o.log.Info("runtime stopped", "session", a.sess.ID, "reason", reason)
	}
	return rt
}

// releaseLocked drops the runtime without ending a turn or the queue, so
// the next prompt can start the agent again. The caller Closes it without
// holding a.mu, and makes sure no background work goes with it, which
// would be left running in the session. detachLocked can't: its exit
// cancels the queue.
func (a *actor) releaseLocked(reason string) harness.Runtime {
	rt := a.rt
	if rt == nil {
		return nil
	}
	a.rt = nil
	a.rtGen++
	a.modelPending, a.reopenModel = false, false // the next start takes the session's
	if reason != "" {
		a.o.log.Info("runtime stopped", "session", a.sess.ID, "reason", reason)
	}
	return rt
}

// recycleLocked stops the runtime and waits for it to close, keeping the
// queue. holds makes a prompt that arrives meanwhile wait its turn. The
// caller holds a.mu.
func (a *actor) recycleLocked(reason string) {
	stale := a.releaseLocked(reason)
	if stale == nil {
		return
	}
	a.holds++
	a.mu.Unlock()
	stale.Close()
	a.mu.Lock()
	a.holds--
}

func (a *actor) reapIfIdle(timeout time.Duration) {
	a.mu.Lock()
	var rt harness.Runtime
	// Stopping the agent would stop its background tasks too, and it reports
	// on them when they end.
	if a.rt != nil && a.turn == nil && len(a.approvals) == 0 && len(a.sess.BackgroundTasks) == 0 && time.Since(a.lastActive) > timeout {
		rt = a.detachLocked("idle")
	}
	a.mu.Unlock()
	if rt != nil {
		rt.Close()
	}
}

func (a *actor) interrupt(ctx context.Context, force bool) error {
	a.mu.Lock()
	a.dropReport(reportToOf(ctx)) // the agent that stops it knows
	a.failQueue(ctx)
	if a.turn == nil || a.rt == nil {
		a.mu.Unlock()
		return nil
	}
	if force {
		rt := a.detachLocked("force stop")
		a.mu.Unlock()
		go rt.Close()
		return nil
	}
	rt := a.rt
	a.mu.Unlock()
	return rt.Interrupt(ctx)
}

// sendNow moves the queued prompt itemID to the front of the queue and
// interrupts the running turn, so that the prompt starts next. Once the
// prompt has left the queue, it does nothing.
func (a *actor) sendNow(ctx context.Context, itemID string) error {
	a.mu.Lock()
	i := slices.IndexFunc(a.queue, func(q queuedPrompt) bool { return q.item.ID == itemID })
	if i < 0 || a.rt == nil {
		a.mu.Unlock()
		return nil
	}
	q := a.queue[i]
	a.queue = slices.Insert(slices.Delete(a.queue, i, i+1), 0, q)
	a.o.log.Info("send now", "session", a.sess.ID, "waited", time.Since(q.queuedAt).Round(time.Millisecond), "device", clientOf(ctx))
	// The turn may end on its own before the agent gets the interrupt. The
	// prompt then waits for the interrupt, which would otherwise stop it.
	a.holds++
	rt := a.rt
	a.mu.Unlock()
	err := rt.Interrupt(ctx)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.holds--
	// If the agent exited meanwhile, what is queued came after: it starts
	// the agent again, as it would have in an idle session.
	a.startNext(ctx)
	return err
}

// steer adds the queued prompt itemID to the running turn, without
// interrupting it, for agents that take one (harness.Steerer). Once the
// prompt has left the queue it does nothing, and when the turn has ended,
// or is ending, the prompt stays in the queue, where it starts the next
// turn.
func (a *actor) steer(ctx context.Context, itemID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := slices.IndexFunc(a.queue, func(q queuedPrompt) bool { return q.item.ID == itemID })
	if i < 0 {
		return nil
	}
	_, err := a.steerLocked(ctx, i)
	return err
}

// steerLocked gives the agent queue[i] in the turn that runs, and moves its
// user message there, below what the turn has shown so far: the agent
// reads it from there on. ok is false when no turn takes it, and it stays
// queued. The caller holds a.mu.
func (a *actor) steerLocked(ctx context.Context, i int) (ok bool, err error) {
	if a.turn == nil || a.rt == nil || a.holds > 0 {
		return false, nil // a sendNow interrupts the turn
	}
	s, can := a.rt.(harness.Steerer)
	if !can {
		return false, errorf(CodeInvalid, "this agent can't take a prompt into a running turn")
	}
	q := a.queue[i]
	if isCommand(q.input) {
		return false, errorf(CodeInvalid, "a slash command can't join a running turn; it waits for the turn to end")
	}
	if err := s.Steer(ctx, a.withMentions(q.input, q.input.Text)); errors.Is(err, harness.ErrNoTurn) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	a.queue = slices.Delete(a.queue, i, i+1)
	a.addReport(q.reportTo)
	a.o.log.Info("steered", "session", a.sess.ID, "turn", a.turn.N, "waited", time.Since(q.queuedAt).Round(time.Millisecond), "device", clientOf(ctx))
	q.item.TurnID, q.item.Status = a.turn.ID, model.ItemCompleted
	if q.item.Order < a.sess.ItemCount {
		a.sess.ItemCount++
		q.item.Order = a.sess.ItemCount
	}
	a.write(ctx, func(w *store.W) error { return a.putItem(w, q.item) })
	return true, nil
}

// isCommand reports whether a prompt is a slash command, which agents run
// only as a prompt of its own, never within a turn.
func isCommand(in harness.Input) bool {
	return strings.HasPrefix(strings.TrimSpace(in.Text), "/")
}

// cancelQueued takes the queued prompt itemID out of the queue, as not sent.
// Once the prompt has left the queue, it does nothing.
func (a *actor) cancelQueued(ctx context.Context, itemID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := slices.IndexFunc(a.queue, func(q queuedPrompt) bool { return q.item.ID == itemID })
	if i < 0 {
		return nil
	}
	q := a.queue[i]
	a.queue = slices.Delete(a.queue, i, i+1)
	a.o.log.Info("queued prompt cancelled", "session", a.sess.ID, "waited", time.Since(q.queuedAt).Round(time.Millisecond), "device", clientOf(ctx))
	q.item.Status = model.ItemCancelled
	return a.write(ctx, func(w *store.W) error { return a.putItem(w, q.item) })
}

// setModel changes the session's agent, model and effort. An empty harness
// keeps the current one; an empty model or effort is that agent's default.
// The agent takes a new model at once when it is idle; during a turn, which
// finishes on the model it started with, the next turn starts on it.
func (a *actor) setModel(ctx context.Context, harnessID, modelID, effort string) (*model.Session, error) {
	a.modelMu.Lock()
	defer a.modelMu.Unlock()
	a.mu.Lock()
	err := a.changeBlocked()
	current := a.sess.Harness
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if harnessID == "" {
		harnessID = current
	}
	h, ok := a.o.reg.Get(harnessID)
	if !ok {
		return nil, errorf(CodeInvalid, "unknown harness %q", harnessID)
	}
	// Info may probe the agent, which takes seconds: not with a.mu, which
	// the running turn's events need.
	info := a.o.reg.Info(ctx, h, false)
	if !info.Installed {
		return nil, errorf(CodeUnavailable, "%s is not installed on this machine", info.Name)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.changeBlocked(); err != nil {
		return nil, err
	}
	switch {
	case harnessID == a.sess.Harness && modelID == a.sess.Model && effort == a.sess.Effort:
		cp := *a.sess
		return &cp, nil
	case harnessID != a.sess.Harness:
		stale, sess, err := a.switchHarnessLocked(ctx, info, modelID, effort)
		if stale != nil {
			a.mu.Unlock()
			stale.Close()
			a.mu.Lock()
		}
		return sess, err
	case a.rt == nil:
		return a.recordModelLocked(ctx, modelID, effort) // the agent takes it as it starts
	case a.turn != nil || a.starting || a.holds > 0:
		a.modelPending, a.reopenModel = true, false
		return a.recordModelLocked(ctx, modelID, effort)
	}

	// The agent is idle: it takes the model now, without a.mu, which its
	// events need. Prompts sent meanwhile wait in the queue.
	rt, gen := a.rt, a.rtGen
	info0 := a.sess.ModelInfo
	a.sess.ModelInfo = nil // what the agent reports from here is the new model's
	a.holds++
	a.mu.Unlock()
	err = rt.SetModel(ctx, modelID, effort)
	a.mu.Lock()
	a.holds--
	defer a.startNext(context.WithoutCancel(ctx))
	if blocked := a.changeBlocked(); blocked != nil {
		return nil, blocked
	}
	if a.rt != rt || a.rtGen != gen {
		err = nil // it stopped meanwhile: the next start takes the model
	}
	switch {
	case errors.Is(err, harness.ErrReopen):
		if len(a.sess.BackgroundTasks) > 0 || len(a.approvals) > 0 {
			a.sess.ModelInfo = info0
			return nil, errorf(CodeConflict, "the agent takes this model when it starts again, which would stop its background work: change it once that ends")
		}
		if len(a.queue) > 0 {
			a.reopenModel = true // the queued prompt starts it again
		} else if stale := a.detachLocked("model"); stale != nil {
			a.mu.Unlock()
			stale.Close()
			a.mu.Lock()
		}
	case err != nil:
		a.sess.ModelInfo = info0
		return nil, err
	}
	return a.recordModelLocked(ctx, modelID, effort)
}

// changeBlocked says why the session's agent or model can't change. The
// caller holds a.mu.
func (a *actor) changeBlocked() error {
	if a.deleted {
		return errorf(CodeNotFound, "session %s not found", a.sess.ID)
	}
	if a.sess.Archived || a.archiving {
		return errorf(CodeConflict, "session is archived")
	}
	return nil
}

// recordModelLocked writes the session's new model and effort. What the
// agent reported for another stays out of sight until it reports again.
func (a *actor) recordModelLocked(ctx context.Context, modelID, effort string) (*model.Session, error) {
	a.sess.Model, a.sess.Effort = modelID, effort
	if mi := a.sess.ModelInfo; mi != nil && (mi.ID != modelID || mi.Effort != effort) {
		a.sess.ModelInfo = nil
	}
	if err := a.write(ctx, a.putSession); err != nil {
		return nil, err
	}
	cp := *a.sess
	return &cp, nil
}

// applyModelLocked gives the running agent the model the session changed
// to during a turn, before the next one starts. It releases a.mu while the
// agent answers; holds keeps prompts that arrive meanwhile in the queue, and
// the caller checks the session again.
func (a *actor) applyModelLocked(ctx context.Context) {
	if a.modelPending && !a.reopenModel {
		a.modelPending = false
		rt, gen := a.rt, a.rtGen
		modelID, effort := a.sess.Model, a.sess.Effort
		a.holds++
		a.mu.Unlock()
		err := rt.SetModel(ctx, modelID, effort)
		a.mu.Lock()
		a.holds--
		if a.rt != rt || a.rtGen != gen {
			return // it stopped meanwhile: the next start takes the model
		}
		switch {
		case errors.Is(err, harness.ErrReopen):
			a.reopenModel = true
		case err != nil:
			a.o.log.Warn("model change failed", "session", a.sess.ID, "err", err)
			n := a.newItem(model.ItemNotice, model.ItemCompleted)
			n.Text = "Could not change the model: " + err.Error()
			a.write(ctx, func(w *store.W) error { return a.putItem(w, n) })
			return
		default:
			return
		}
	}
	a.modelPending = false
	if !a.reopenModel {
		return
	}
	if len(a.sess.BackgroundTasks) > 0 || len(a.approvals) > 0 {
		// Starting the agent again would stop its background work. It keeps
		// the model it has until a turn starts without any.
		a.o.log.Info("model change waits for background work", "session", a.sess.ID)
		return
	}
	a.reopenModel = false
	a.recycleLocked("model")
}

// switchHarnessLocked gives the session to another agent. The caller holds
// a.mu and Closes the returned runtime without it.
func (a *actor) switchHarnessLocked(ctx context.Context, info model.HarnessInfo, modelID, effort string) (harness.Runtime, *model.Session, error) {
	if a.turn != nil || a.starting || a.busyLocked() {
		return nil, nil, errorf(CodeConflict, "the agent is working: wait for it to finish, or stop it, then switch")
	}
	turns, err := a.o.st.Turns(ctx, a.sess.ID)
	if err != nil {
		return nil, nil, err
	}
	from := a.o.agentName(a.sess.Harness)
	to := info.Name
	if to == "" {
		to = a.o.agentName(info.ID)
	}
	// The new agent starts in the session's folder. A folder of the old
	// agent's own, such as Claude's worktree, stays with it.
	moved := a.sess.Workspace.AgentPath
	if moved != "" {
		a.sess.Workspace.AgentPath = ""
		a.refreshBranch(ctx)
	}
	a.sess.Harness, a.sess.Model, a.sess.Effort = info.ID, modelID, effort
	a.sess.Mode = modeFor(info, a.sess.Mode)
	a.sess.NativeID = ""
	a.sess.ModelInfo = nil
	a.modelPending, a.reopenModel = false, false
	// The turns' fork points are in the old agent's conversation, which the
	// new one can't copy.
	var cleared []*model.Turn
	for _, t := range turns {
		if t.ForkPoint != "" {
			c := *t
			c.ForkPoint = ""
			cleared = append(cleared, &c)
		}
	}
	var notice *model.Item
	if a.lastTurnN > 0 {
		a.sess.HandoffFrom = from
		notice = a.newItem(model.ItemNotice, model.ItemCompleted)
		notice.Text = fmt.Sprintf("Switched from %s to %s. The new agent gets the conversation so far with the next prompt.", from, to)
		if moved != "" {
			notice.Text += fmt.Sprintf(" It works in the session's folder, not in %s, where %s worked.", moved, from)
		}
	} else {
		a.sess.HandoffFrom = ""
	}
	if err := a.write(ctx, func(w *store.W) error {
		for _, t := range cleared {
			if err := w.PutTurn(t); err != nil {
				return err
			}
		}
		if notice != nil {
			if err := a.putItem(w, notice); err != nil {
				return err
			}
		}
		return a.putSession(w)
	}); err != nil {
		return nil, nil, err
	}
	stale := a.detachLocked("agent " + info.ID)
	cp := *a.sess
	return stale, &cp, nil
}

// busyLocked reports work a harness change must not interrupt: a queued
// prompt, an open approval, a background task, or a commit holding the
// session. A running turn is separate, so a model change can wait it out.
func (a *actor) busyLocked() bool {
	return a.holds > 0 || len(a.queue) > 0 || len(a.approvals) > 0 || len(a.sess.BackgroundTasks) > 0
}

// modeFor keeps current when the harness offers it, and otherwise uses the
// harness's default.
func modeFor(info model.HarnessInfo, current string) string {
	if slices.ContainsFunc(info.Modes, func(m model.Choice) bool { return m.ID == current }) {
		return current
	}
	return info.DefaultMode
}

func (a *actor) setMode(ctx context.Context, mode string) error {
	a.mu.Lock()
	var stale harness.Runtime
	if a.rt != nil {
		err := a.rt.SetMode(ctx, mode)
		switch {
		case errors.Is(err, harness.ErrReopen):
			// The agent takes the mode as it starts: stop it, and the next
			// prompt resumes the session in it. Not while it works, which
			// stopping would end.
			if a.turn != nil || len(a.approvals) > 0 || len(a.sess.BackgroundTasks) > 0 {
				a.mu.Unlock()
				return errorf(CodeConflict, "the agent takes this mode when it starts again, which it can't while it works: change it once the turn ends")
			}
			stale = a.detachLocked("mode " + mode)
		case err != nil:
			a.mu.Unlock()
			return err
		}
	}
	a.sess.Mode = mode
	err := a.write(ctx, a.putSession)
	a.mu.Unlock()
	if stale != nil {
		stale.Close()
	}
	return err
}

func (a *actor) archive(ctx context.Context, removeWorktree bool) error {
	a.mu.Lock()
	a.archiving = true
	rt := a.detachLocked("archived")
	a.mu.Unlock()
	if rt != nil {
		rt.Close()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.dropWorkspace(ctx, removeWorktree)
	a.sess.Archived = true
	a.sess.Status = model.SessionStopped
	a.sess.Unread = false // and not for the turn the agent stopping ended
	return a.write(ctx, a.putSession)
}

// unarchive brings the session back from the archive. Its worktree, if
// archiving removed it, is checked out again from its branch; without the
// branch, or its project, the session stays archived. Its checkpoints went
// with the archive, so its earlier turns have no diffs.
func (a *actor) unarchive(ctx context.Context) (*model.Session, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.deleted {
		return nil, errorf(CodeNotFound, "session %s not found", a.sess.ID)
	}
	if a.archiving && !a.sess.Archived {
		return nil, errorf(CodeConflict, "the session is being archived")
	}
	if !a.sess.Archived {
		cp := *a.sess
		return &cp, nil
	}
	if a.project == nil {
		return nil, errorf(CodeConflict, "the session's project was removed")
	}
	if ws := a.sess.Workspace; ws.Kind == model.WorkspaceWorktree {
		if _, err := os.Stat(ws.Path); errors.Is(err, fs.ErrNotExist) {
			gitx.PruneWorktrees(ctx, a.project.Path)
			if ws.Branch == "" || !gitx.BranchExists(ctx, a.project.Path, ws.Branch) {
				return nil, errorf(CodeConflict, "the session's worktree was removed, and its branch %s is gone", ws.Branch)
			}
			if err := gitx.CheckoutWorktree(ctx, a.project.Path, ws.Path, ws.Branch); err != nil {
				return nil, errorf(CodeConflict, "checking out %s again: %v", ws.Branch, err)
			}
		}
	}
	a.archiving = false
	a.sess.Archived = false
	if err := a.write(ctx, a.putSession); err != nil {
		a.sess.Archived = true
		return nil, err
	}
	a.o.log.Info("session unarchived", a.logAttrs("device", clientOf(ctx))...)
	cp := *a.sess
	return &cp, nil
}

// saveDraft keeps a prompt in the session to send later, or, with nothing
// in it, removes the draft. A draft names a session that has the default
// title, as a first prompt does. Removing the draft of a session that never
// had a prompt gives it the default title back, so that the next draft or
// prompt names it.
func (a *actor) saveDraft(ctx context.Context, text string, refs []model.ImageRef) (*model.Session, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.deleted {
		return nil, errorf(CodeNotFound, "session %s not found", a.sess.ID)
	}
	if a.sess.Archived || a.archiving {
		return nil, errorf(CodeConflict, "session is archived")
	}
	retitle := false
	if strings.TrimSpace(text) == "" && len(refs) == 0 {
		if a.sess.Draft == nil {
			cp := *a.sess
			return &cp, nil
		}
		a.sess.Draft = nil
		if a.sess.ItemCount == 0 && !a.sess.CustomTitle {
			a.sess.Title = "New session"
		}
	} else {
		a.sess.Draft = &model.Draft{Text: text, Images: refs}
		retitle = a.untitled()
		if retitle {
			a.sess.Title = titleFrom(text)
		}
	}
	if err := a.write(ctx, a.putSession); err != nil {
		return nil, err
	}
	if a.sess.Draft == nil {
		a.o.log.Info("draft removed", a.logAttrs("device", clientOf(ctx))...)
	} else {
		a.o.log.Info("draft saved", a.logAttrs("chars", utf8.RuneCountInString(text), "images", len(refs), "device", clientOf(ctx))...)
	}
	if retitle {
		ws := a.sess.Workspace
		a.o.nameSession(a.sess.ID, a.projectName(), text, true, ws.Kind == model.WorkspaceWorktree && isProvisional(ws.Branch, a.sess.ID))
	}
	cp := *a.sess
	return &cp, nil
}

// rename gives the session the user's title, which rad's naming leaves
// alone from then on. An empty title gives the session back to rad: the
// title its first prompt gives, which the system agent, if set, names again
// (never the branch): from the work, once a turn ran, else from that prompt.
// A fork's is its source's with " (fork)". Renaming
// keeps the session's place in the lists.
func (a *actor) rename(ctx context.Context, title string) (*model.Session, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.deleted {
		return nil, errorf(CodeNotFound, "session %s not found", a.sess.ID)
	}
	title = userTitle(title)
	custom, first := title != "", ""
	if !custom {
		var err error
		if title, first, err = a.automaticTitle(ctx); err != nil {
			return nil, err
		}
	}
	if title == a.sess.Title && custom == a.sess.CustomTitle {
		cp := *a.sess
		return &cp, nil
	}
	a.sess.Title, a.sess.CustomTitle = title, custom
	if err := a.write(ctx, func(w *store.W) error {
		cp := *a.sess
		return w.PutSessionKeepingTime(&cp)
	}); err != nil {
		return nil, err
	}
	a.o.log.Info("session renamed", a.logAttrs("automatic", !custom, "device", clientOf(ctx))...)
	if first != "" && !a.sess.Archived {
		if a.lastTurnN > 0 || a.turn != nil {
			// Named from what the session did, as after its first turns.
			a.o.renameFromWork(a.sess.ID, a.projectName(), first)
		} else {
			a.o.nameSession(a.sess.ID, a.projectName(), first, true, false)
		}
	}
	cp := *a.sess
	return &cp, nil
}

// automaticTitle is the title rad gives the session, and the prompt the
// system agent names it from: the first prompt, else the draft.
func (a *actor) automaticTitle(ctx context.Context) (title, prompt string, err error) {
	if f := a.sess.ForkedFrom; f != nil {
		if src, err := a.o.st.Session(ctx, f.SessionID); err == nil {
			return strings.TrimSuffix(src.Title, forkSuffix) + forkSuffix, "", nil
		}
	}
	items, err := a.o.st.Items(ctx, a.sess.ID)
	if err != nil {
		return "", "", err
	}
	for _, it := range items {
		if it.Kind == model.ItemUserMessage && it.ParentItemID == "" && strings.TrimSpace(it.Text) != "" {
			prompt = it.Text
			break
		}
	}
	if prompt == "" && a.sess.Draft != nil {
		prompt = a.sess.Draft.Text
	}
	return titleFrom(prompt), prompt, nil
}

// markRead records that a client showed the session. It keeps the session's
// place in the lists.
func (a *actor) markRead(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.sess.Unread {
		return nil
	}
	a.sess.Unread = false
	return a.write(ctx, func(w *store.W) error {
		cp := *a.sess
		return w.PutSessionKeepingTime(&cp)
	})
}

// delete stops the agent and removes the session, its transcript, its
// checkpoints and its diagnostic log; the worktree too when asked.
func (a *actor) delete(ctx context.Context, removeWorktree bool) error {
	a.mu.Lock()
	// From here prompts are refused, and nothing is written: not even what
	// stopping the agent would record.
	a.deleted = true
	rt := a.detachLocked("deleted")
	a.mu.Unlock()
	if rt != nil {
		rt.Close()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.dropWorkspace(ctx, removeWorktree)
	if a.o.opt.LogsDir != "" {
		os.Remove(filepath.Join(a.o.opt.LogsDir, a.sess.ID+".ndjson"))
	}
	_, err := a.o.st.Write(ctx, func(w *store.W) error { return w.DeleteSession(a.sess.ID) })
	return err
}

// dropWorkspace deletes the session's checkpoints and, when asked, its
// worktree, if rad made it and no other session works in it.
func (a *actor) dropWorkspace(ctx context.Context, removeWorktree bool) {
	if removeWorktree && a.sess.Workspace.Kind == model.WorkspaceWorktree && a.project != nil && a.ownsWorktree(ctx) {
		if err := gitx.RemoveWorktree(ctx, a.project.Path, a.sess.Workspace.Path); err != nil {
			a.o.log.Warn("remove worktree", "err", err)
		}
	}
	if a.isGit() {
		gitx.DeleteRefs(ctx, a.project.Path, "refs/ra/cp/"+a.sess.ID+"/")
	}
}

// ownsWorktree reports whether the session's worktree is one rad made (in
// its worktrees folder, not one the user or an agent made and the session
// picked) and no other session that isn't archived works in it.
func (a *actor) ownsWorktree(ctx context.Context) bool {
	path := a.sess.Workspace.Path
	if rel, err := filepath.Rel(a.o.opt.WorktreesDir, path); a.o.opt.WorktreesDir == "" || err != nil || !filepath.IsLocal(rel) {
		return false
	}
	sessions, err := a.o.st.Sessions(ctx)
	if err != nil {
		return false
	}
	for _, s := range sessions {
		if s.ID != a.sess.ID && !s.Archived && s.Workspace.Kind == model.WorkspaceWorktree && gitx.SamePath(s.Workspace.Path, path) {
			return false
		}
	}
	return true
}

// dir is the folder the agent works in: Workdir.
func (a *actor) dir() string { return Workdir(a.sess.Workspace) }

// refreshBranch records the branch checked out where the agent works, which
// it (or the user) may have switched. The caller persists the session.
func (a *actor) refreshBranch(ctx context.Context) {
	if !a.isGit() {
		return
	}
	branch := gitx.CurrentBranch(ctx, a.dir())
	if branch == a.sess.Workspace.Branch {
		return
	}
	a.sess.Workspace.Branch = branch
	if pr := a.sess.PullRequest; pr != nil && pr.Head != branch {
		a.sess.PullRequest = nil // the old branch's
	}
	a.o.nudgePullRequest(a.sess.ID)
}

// onWorkdir follows the agent to the folder it moved to, such as a worktree
// it made itself, or back to the workspace. From then on, the branch, the
// checkpoints, the diffs and a new terminal are that folder's. The turn gets
// a new first checkpoint there, so that its changes are the ones made in that
// folder, and the session's changes start from it (movedRef).
func (a *actor) onWorkdir(ctx context.Context, dir string) {
	if sameDir(dir, a.sess.Workspace.Path) {
		dir = ""
	}
	if dir == a.sess.Workspace.AgentPath {
		return
	}
	a.o.log.Info("agent moved", a.logAttrs("dir", cmp.Or(dir, a.sess.Workspace.Path))...)
	a.sess.Workspace.AgentPath = dir
	a.refreshBranch(ctx)
	turn := a.turn
	if turn != nil {
		if cp := a.checkpoint(ctx, turn.N, "before"); cp != "" {
			turn.CheckpointBefore = cp
			if dir != "" {
				if err := gitx.SetRef(ctx, a.project.Path, movedRef(a.sess.ID), cp); err != nil {
					a.o.log.Warn("marking the move failed", "session", a.sess.ID, "err", err)
				}
			}
		}
	}
	a.write(ctx, func(w *store.W) error {
		if turn != nil {
			if err := w.PutTurn(turn); err != nil {
				return err
			}
		}
		return a.putSession(w)
	})
}

// syncBranch records the branch checked out where the agent works when it
// isn't the session's, such as after a switch in a terminal. It keeps the session's
// place in the lists: the switch isn't news from the session.
func (a *actor) syncBranch(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.deleted || a.sess.Archived {
		return
	}
	old := a.sess.Workspace.Branch
	if a.refreshBranch(ctx); a.sess.Workspace.Branch == old {
		return
	}
	a.write(ctx, func(w *store.W) error {
		cp := *a.sess
		return w.PutSessionKeepingTime(&cp)
	})
}

// checkpoint snapshots the folder the agent works in; it returns "" for
// non-git projects.
func (a *actor) checkpoint(ctx context.Context, n int, phase string) string {
	if !a.isGit() {
		return ""
	}
	sha, err := gitx.Checkpoint(ctx, a.dir(), checkpointRef(a.sess.ID, n, phase),
		fmt.Sprintf("rad checkpoint %s turn %d %s", a.sess.ID, n, phase))
	if err != nil {
		a.o.log.Warn("checkpoint failed", "session", a.sess.ID, "err", err)
		return ""
	}
	return sha
}
