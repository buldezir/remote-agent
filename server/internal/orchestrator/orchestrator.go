// Package orchestrator owns session lifecycles: it turns client commands into
// harness calls, and harness events into persisted, published state.
//
// Each session with activity has an actor guarded by its own mutex. Runtime
// methods are never called in a way that waits on event consumption, and
// runtimes are closed outside the actor lock, so event loops cannot deadlock.
package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"remote-agent/internal/gitx"
	"remote-agent/internal/harness"
	"remote-agent/internal/images"
	"remote-agent/internal/model"
	"remote-agent/internal/store"
)

type Options struct {
	WorktreesDir string
	LogsDir      string
	Images       *images.Store // nil: prompts can't carry images, and agents' images are dropped
	IdleTimeout  time.Duration
	Log          *slog.Logger
	// MCP is rad's MCP server, without a token, which agents get with their
	// session's (AgentToken); nil: agents don't get it.
	MCP *harness.MCPServer
}

type Orchestrator struct {
	st  *store.Store
	reg *harness.Registry
	opt Options
	log *slog.Logger

	mu       sync.Mutex
	actors   map[string]*actor
	inflight map[string]*sync.Mutex
	tokens   map[string]string // the MCP token of each session's agent -> the session
	parents  map[string]string // a session an agent started with rad's tools -> that agent's session
	waiters  map[[2]string]int // a session and the session whose agent waits for it -> how many waits (reports.go)
	reports  sync.WaitGroup    // reports on their way (reports.go)

	bg     context.Context // the system agent's calls; cancelled by Shutdown
	stopBg context.CancelFunc
	naming sync.WaitGroup
	// namingOrder runs each session's naming requests in turn (naming.go).
	namingOrder namingOrder

	limits limitsState // the agents' usage limits (limits.go)
	prs    prState     // the sessions' pull requests (pullrequests.go)

	gitScan sync.Mutex // one RefreshProjects at a time (projects.go)
}

func New(st *store.Store, reg *harness.Registry, opt Options) *Orchestrator {
	if opt.Log == nil {
		opt.Log = slog.Default()
	}
	if opt.IdleTimeout == 0 {
		opt.IdleTimeout = 30 * time.Minute
	}
	bg, stopBg := context.WithCancel(context.Background())
	return &Orchestrator{st: st, reg: reg, opt: opt, log: opt.Log, actors: map[string]*actor{}, inflight: map[string]*sync.Mutex{},
		tokens: map[string]string{}, parents: map[string]string{}, waiters: map[[2]string]int{}, bg: bg, stopBg: stopBg,
		limits: limitsState{tried: map[string]time.Time{}, wake: make(chan struct{}, 1)}, prs: newPRState()}
}

func (o *Orchestrator) Registry() *harness.Registry { return o.reg }

type clientKey struct{}

// WithClient tags ctx with the name of the device a command came from, for the log.
func WithClient(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, clientKey{}, name)
}

func clientOf(ctx context.Context) string {
	name, _ := ctx.Value(clientKey{}).(string)
	return name
}

// lockCommand serializes concurrent retries of the same command id.
func (o *Orchestrator) lockCommand(id string) func() {
	if id == "" {
		return func() {}
	}
	o.mu.Lock()
	m := o.inflight[id]
	if m == nil {
		m = &sync.Mutex{}
		o.inflight[id] = m
	}
	o.mu.Unlock()
	m.Lock()
	return func() {
		m.Unlock()
		o.mu.Lock()
		delete(o.inflight, id)
		o.mu.Unlock()
	}
}

// receipt returns the stored result for an already-applied command.
func (o *Orchestrator) receipt(ctx context.Context, commandID string) (json.RawMessage, bool, error) {
	var res json.RawMessage
	var ok bool
	_, err := o.st.Write(ctx, func(w *store.W) error {
		var err error
		res, ok, err = w.Receipt(commandID)
		return err
	})
	return res, ok, err
}

// Projects.

func (o *Orchestrator) AddProject(ctx context.Context, path string) (*model.Project, error) {
	if p, err := o.st.ProjectByPath(ctx, path); err == nil {
		p.IsGitRepo = o.RefreshGit(ctx, p) // it may have become one since
		return p, nil
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.IsDir() {
		return nil, errorf(CodeInvalid, "%s is not a directory", path)
	}
	p := &model.Project{ID: store.NewID(), Path: path, Name: filepath.Base(path), IsGitRepo: gitx.IsRepo(ctx, path), CreatedAt: time.Now().UTC()}
	_, err = o.st.Write(ctx, func(w *store.W) error { return w.PutProject(p) })
	return p, err
}

func (o *Orchestrator) RemoveProject(ctx context.Context, id string) error {
	sessions, err := o.st.Sessions(ctx)
	if err != nil {
		return err
	}
	for _, s := range sessions {
		if s.ProjectID == id && !s.Archived {
			return errorf(CodeConflict, "project has active sessions; archive them first")
		}
	}
	_, err = o.st.Write(ctx, func(w *store.W) error { return w.DeleteProject(id) })
	return err
}

// Sessions.

type WorkspaceParams struct {
	Kind model.WorkspaceKind `json:"kind"`
	// Branch names a new worktree's branch: an existing branch is checked
	// out there, any other name is made at BaseRef.
	Branch  string `json:"branch,omitempty"`
	BaseRef string `json:"baseRef,omitempty"`
	// Path picks a worktree the project's repository has already (one of
	// git.branches' worktrees) instead of making one.
	Path string `json:"path,omitempty"`
}

type CreateSessionParams struct {
	CommandID string          `json:"commandId"`
	ProjectID string          `json:"projectId"`
	Harness   string          `json:"harness"`
	Model     string          `json:"model,omitempty"`
	Effort    string          `json:"effort,omitempty"`
	Mode      string          `json:"mode,omitempty"`
	Workspace WorkspaceParams `json:"workspace"`
	Prompt    string          `json:"prompt"`
	Images    []string        `json:"images,omitempty"` // attached to the prompt
	Title     string          `json:"title,omitempty"`
	Draft     bool            `json:"draft,omitempty"` // keep the prompt as the session's draft rather than send it
	// StartedBy is the session whose agent started this one with rad's
	// tools; the transcript begins with a notice that says so.
	StartedBy string `json:"-"`
}

func (o *Orchestrator) CreateSession(ctx context.Context, p CreateSessionParams) (*model.Session, error) {
	defer o.lockCommand(p.CommandID)()
	if res, ok, err := o.receipt(ctx, p.CommandID); err != nil {
		return nil, err
	} else if ok {
		var s model.Session
		return &s, json.Unmarshal(res, &s)
	}

	proj, err := o.st.Project(ctx, p.ProjectID)
	if err != nil {
		return nil, errorf(CodeNotFound, "project %s not found", p.ProjectID)
	}
	proj.IsGitRepo = o.RefreshGit(ctx, proj)
	h, ok := o.reg.Get(p.Harness)
	if !ok {
		return nil, errorf(CodeInvalid, "unknown harness %q", p.Harness)
	}
	info := o.reg.Info(ctx, h, false)
	if !info.Installed {
		return nil, errorf(CodeUnavailable, "%s is not installed on this machine", info.Name)
	}
	mode := p.Mode
	if mode == "" {
		mode = info.DefaultMode
	}
	hasPrompt := strings.TrimSpace(p.Prompt) != "" || len(p.Images) > 0
	var draft *model.Draft
	if p.Draft && hasPrompt {
		refs, _, err := o.images(p.Images)
		if err != nil {
			return nil, err
		}
		draft = &model.Draft{Text: p.Prompt, Images: refs}
	}

	p.Title = userTitle(p.Title)
	written := false
	s := &model.Session{
		ID: store.NewID(), ProjectID: proj.ID, Harness: p.Harness, Model: p.Model, Effort: p.Effort, Mode: mode,
		Workspace: model.Workspace{Kind: model.WorkspaceRoot, Path: proj.Path},
		Status:    model.SessionIdle, Title: p.Title, CustomTitle: p.Title != "", Draft: draft, CreatedAt: time.Now().UTC(),
	}
	if s.Title == "" {
		s.Title = titleFrom(p.Prompt)
	}
	if p.Workspace.Kind == model.WorkspaceWorktree {
		if !proj.IsGitRepo {
			return nil, errorf(CodeInvalid, "worktrees need a git repository")
		}
		ws, undo, err := o.worktree(ctx, proj, s, p.Workspace)
		if err != nil {
			return nil, err
		}
		s.Workspace = ws
		// Until the session is written, a failure takes back what was made.
		defer func() {
			if !written {
				undo()
			}
		}()
	} else if proj.IsGitRepo {
		s.Workspace.Branch = gitx.CurrentBranch(ctx, proj.Path)
	}

	var started *model.Item
	if p.StartedBy != "" {
		parent, err := o.st.Session(ctx, p.StartedBy)
		if err != nil {
			return nil, errorf(CodeNotFound, "session %s not found", p.StartedBy)
		}
		started = &model.Item{ID: store.NewID(), SessionID: s.ID, Order: 1, Kind: model.ItemNotice, Status: model.ItemCompleted,
			Text: fmt.Sprintf("Started by the agent of “%s”.", parent.Title)}
		s.ItemCount = 1
	}
	_, err = o.st.Write(ctx, func(w *store.W) error {
		if err := w.PutSession(s); err != nil {
			return err
		}
		if started != nil {
			if err := w.PutItem(started); err != nil {
				return err
			}
			if err := w.SetItemCount(s.ID, s.ItemCount); err != nil {
				return err
			}
		}
		return w.PutReceipt(p.CommandID, s)
	})
	if err != nil {
		return nil, err
	}
	written = true
	if p.StartedBy != "" {
		o.mu.Lock()
		o.parents[s.ID] = p.StartedBy
		o.mu.Unlock()
	}
	if hasPrompt && draft == nil {
		cmd := ""
		if p.CommandID != "" {
			cmd = p.CommandID + "/prompt"
		}
		if _, err := o.Prompt(ctx, s.ID, p.Prompt, p.Images, cmd, false); err != nil {
			o.log.Warn("initial prompt failed", "session", s.ID, "err", err)
		}
	}
	if hasPrompt {
		// A draft names the session as the prompt it will be.
		o.nameSession(s.ID, proj.Name, p.Prompt, p.Title == "", s.Workspace.Kind == model.WorkspaceWorktree && p.Workspace.Branch == "" && p.Workspace.Path == "")
	}
	return s, nil
}

// worktree is the worktree a new session works in: the existing one at
// wp.Path, else a new one, on the existing branch wp.Branch or on a new
// branch (named wp.Branch, or provisionally) at wp.BaseRef. undo removes
// what it made, should the session not be created after all.
func (o *Orchestrator) worktree(ctx context.Context, proj *model.Project, s *model.Session, wp WorkspaceParams) (ws model.Workspace, undo func(), err error) {
	undo = func() {}
	if wp.Path != "" {
		if wp.Branch != "" || wp.BaseRef != "" {
			return ws, undo, errorf(CodeInvalid, "an existing worktree takes no branch or base")
		}
		if !filepath.IsAbs(wp.Path) {
			return ws, undo, errorf(CodeInvalid, "a worktree's path must be absolute")
		}
		wts, err := gitx.Worktrees(ctx, proj.Path)
		if err != nil {
			return ws, undo, errorf(CodeInvalid, "list worktrees: %v", err)
		}
		for _, wt := range wts {
			if !wt.Main && gitx.SamePath(wt.Path, wp.Path) {
				path := filepath.Clean(wp.Path)
				return model.Workspace{Kind: model.WorkspaceWorktree, Path: path, Branch: gitx.CurrentBranch(ctx, path)}, undo, nil
			}
		}
		return ws, undo, errorf(CodeInvalid, "%s is not a worktree of %s", wp.Path, proj.Name)
	}
	if err := checkRefName("branch", wp.Branch); err != nil {
		return ws, undo, err
	}
	if err := checkRefName("base", wp.BaseRef); err != nil {
		return ws, undo, err
	}
	if wp.BaseRef != "" {
		if _, err := gitx.Resolve(ctx, proj.Path, wp.BaseRef+"^{commit}"); err != nil {
			return ws, undo, errorf(CodeInvalid, "no commit %s in %s", wp.BaseRef, proj.Name)
		}
	}
	// git runs to the end even if the client goes, rather than being killed
	// halfway through and leaving a worktree half made.
	gctx := context.WithoutCancel(ctx)
	dir := o.worktreeDir(proj, s.ID)
	if wp.Branch != "" && gitx.BranchExists(ctx, proj.Path, wp.Branch) {
		if wp.BaseRef != "" {
			return ws, undo, errorf(CodeInvalid, "branch %s already exists", wp.Branch)
		}
		if err := gitx.CheckoutWorktree(gctx, proj.Path, dir, wp.Branch); err != nil {
			return ws, undo, errorf(CodeInvalid, "check out %s: %v", wp.Branch, err)
		}
		return model.Workspace{Kind: model.WorkspaceWorktree, Path: dir, Branch: wp.Branch}, o.undoWorktree(proj.Path, dir, ""), nil
	}
	branch := wp.Branch
	if branch == "" {
		branch = provisionalBranch(s.Title, s.ID)
	}
	if err := gitx.AddWorktree(gctx, proj.Path, dir, branch, wp.BaseRef); err != nil {
		return ws, undo, errorf(CodeInvalid, "create worktree: %v", err)
	}
	return model.Workspace{Kind: model.WorkspaceWorktree, Path: dir, Branch: branch, BaseRef: wp.BaseRef}, o.undoWorktree(proj.Path, dir, branch), nil
}

// undoWorktree removes a worktree rad just made at dir, and the branch it
// made for it, if any.
func (o *Orchestrator) undoWorktree(repo, dir, branch string) func() {
	return func() {
		ctx := context.Background()
		if err := gitx.RemoveWorktree(ctx, repo, dir); err != nil {
			o.log.Warn("removing a new session's worktree failed", "dir", dir, "err", err)
		}
		if branch != "" {
			if err := gitx.DeleteBranch(ctx, repo, branch); err != nil {
				o.log.Warn("deleting a new session's branch failed", "branch", branch, "err", err)
			}
		}
	}
}

// checkRefName refuses a branch or ref that git would read as an option.
func checkRefName(what, name string) error {
	if strings.HasPrefix(name, "-") {
		return errorf(CodeInvalid, "a %s can't start with -: %s", what, name)
	}
	return nil
}

// worktreeDir is the folder for a new session's worktree, in the worktrees
// folder: the project's name and the end of the session's id, the suffix
// its provisional branch has, such as remote-agent-3f9a1c. Where that
// folder is taken, more of the id.
func (o *Orchestrator) worktreeDir(proj *model.Project, sessionID string) string {
	id := strings.ReplaceAll(sessionID, "-", "")
	name := slug(proj.Name) + "-"
	dir := ""
	for _, n := range []int{6, 12, len(id)} {
		dir = filepath.Join(o.opt.WorktreesDir, name+id[len(id)-n:])
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			break
		}
	}
	return dir
}

// AgentToken is the token the session's agent calls rad's MCP server with.
// It lasts as long as rad runs, or until the session is archived or deleted.
func (o *Orchestrator) AgentToken(sessionID string) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	for tok, id := range o.tokens {
		if id == sessionID {
			return tok
		}
	}
	tok := store.RandomToken(32)
	o.tokens[tok] = sessionID
	return tok
}

// TokenSession returns the session whose agent has token.
func (o *Orchestrator) TokenSession(token string) (string, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	id, ok := o.tokens[token]
	return id, ok && token != ""
}

// Lineage returns the sessions whose agents started sessionID, one after
// another with rad's tools, nearest first, as far as this rad has seen.
func (o *Orchestrator) Lineage(sessionID string) []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []string
	for id := o.parents[sessionID]; id != "" && len(out) < 100; id = o.parents[id] {
		out = append(out, id)
	}
	return out
}

func (o *Orchestrator) dropToken(sessionID string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for tok, id := range o.tokens {
		if id == sessionID {
			delete(o.tokens, tok)
		}
	}
}

func (o *Orchestrator) actor(ctx context.Context, sessionID string) (*actor, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if a := o.actors[sessionID]; a != nil {
		return a, nil
	}
	s, err := o.st.Session(ctx, sessionID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errorf(CodeNotFound, "session %s not found", sessionID)
	} else if err != nil {
		return nil, err
	}
	turns, err := o.st.Turns(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	proj, _ := o.st.Project(ctx, s.ProjectID)
	a := newActor(o, s, proj)
	if len(turns) > 0 {
		a.lastTurnN = turns[len(turns)-1].N
	}
	o.actors[sessionID] = a
	return a, nil
}

// Prompt sends text and the images with the given ids (from POST
// /v1/images) to a session: it starts a turn, or waits in the queue while
// one runs. With steer, it joins the running turn instead, where the agent
// can take it (Steer).
func (o *Orchestrator) Prompt(ctx context.Context, sessionID, text string, imageIDs []string, commandID string, steer bool) (*model.Item, error) {
	if strings.TrimSpace(text) == "" && len(imageIDs) == 0 {
		return nil, errorf(CodeInvalid, "empty prompt")
	}
	refs, files, err := o.images(imageIDs)
	if err != nil {
		return nil, err
	}
	a, err := o.actor(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return a.prompt(ctx, text, refs, files, commandID, steer)
}

// images looks up the images with the given ids (from POST /v1/images).
func (o *Orchestrator) images(ids []string) ([]model.ImageRef, []harness.Image, error) {
	var refs []model.ImageRef
	var files []harness.Image
	for _, id := range ids {
		if o.opt.Images == nil {
			return nil, nil, errorf(CodeInvalid, "this server does not keep images")
		}
		ref, path, err := o.opt.Images.Get(id)
		if err != nil {
			return nil, nil, errorf(CodeInvalid, "unknown image %q", id)
		}
		refs = append(refs, ref)
		files = append(files, harness.Image{Path: path, MimeType: ref.MimeType})
	}
	return refs, files, nil
}

// SaveDraft keeps text and the images with the given ids in the session, as
// a prompt to send later with SendDraft. Saving nothing removes the draft.
func (o *Orchestrator) SaveDraft(ctx context.Context, sessionID, text string, imageIDs []string) (*model.Session, error) {
	refs, _, err := o.images(imageIDs)
	if err != nil {
		return nil, err
	}
	a, err := o.actor(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return a.saveDraft(ctx, text, refs)
}

// SendDraft sends the session's draft as a prompt, and removes it.
func (o *Orchestrator) SendDraft(ctx context.Context, sessionID, commandID string) (*model.Item, error) {
	a, err := o.actor(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return a.sendDraft(ctx, commandID)
}

// Commands opens the session's agent only when the composer asks for suggestions.
func (o *Orchestrator) Commands(ctx context.Context, sessionID string) ([]model.Command, error) {
	a, err := o.actor(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	if a.deleted {
		a.mu.Unlock()
		return nil, errorf(CodeNotFound, "session %s not found", sessionID)
	}
	if a.sess.Archived || a.archiving {
		a.mu.Unlock()
		return []model.Command{}, nil
	}
	h, ok := o.reg.Get(a.sess.Harness)
	capable, supports := h.(harness.CommandDiscovery)
	if !ok || !supports || !capable.SupportsCommands() {
		a.mu.Unlock()
		return []model.Command{}, nil
	}
	rt, gen, opts := a.rt, a.rtGen, a.openOptions()
	a.lastActive = time.Now()
	a.mu.Unlock()
	if rt == nil {
		startup, cancel := context.WithTimeout(ctx, 60*time.Second)
		candidate, err := h.Open(startup, opts)
		cancel()
		if err != nil {
			return nil, err
		}
		a.mu.Lock()
		if a.deleted || a.archiving || a.sess.Archived || a.rtGen != gen || a.rt != nil {
			archived, deleted := a.archiving || a.sess.Archived, a.deleted
			a.mu.Unlock()
			candidate.Close()
			if deleted {
				return nil, errorf(CodeNotFound, "session %s not found", sessionID)
			}
			if archived {
				return []model.Command{}, nil
			}
			return nil, errorf(CodeConflict, "session changed while discovering skills; try again")
		}
		a.attachRuntime(candidate, opts)
		rt, gen = a.rt, a.rtGen
		a.mu.Unlock()
	}
	listing, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	commands := []model.Command{}
	if lister, ok := rt.(harness.CommandLister); ok {
		commands, err = lister.Commands(listing)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.deleted {
		return nil, errorf(CodeNotFound, "session %s not found", sessionID)
	}
	if a.sess.Archived || a.archiving {
		return []model.Command{}, nil
	}
	if a.rt == nil || a.rtGen != gen {
		return nil, errorf(CodeConflict, "session changed while discovering skills; try again")
	}
	if commands == nil {
		commands = []model.Command{}
	}
	return commands, err
}

func (o *Orchestrator) Interrupt(ctx context.Context, sessionID string, force bool) error {
	a, err := o.actor(ctx, sessionID)
	if err != nil {
		return err
	}
	return a.interrupt(ctx, force)
}

// SendNow interrupts the running turn so that the queued prompt itemID
// starts next.
func (o *Orchestrator) SendNow(ctx context.Context, sessionID, itemID string) error {
	a, err := o.actor(ctx, sessionID)
	if err != nil {
		return err
	}
	return a.sendNow(ctx, itemID)
}

// Steer adds the queued prompt itemID to the running turn, without
// interrupting it, for agents that take one (harness.Steerer); when the turn
// ends first, the prompt starts the next one, as queued prompts do.
func (o *Orchestrator) Steer(ctx context.Context, sessionID, itemID string) error {
	a, err := o.actor(ctx, sessionID)
	if err != nil {
		return err
	}
	return a.steer(ctx, itemID)
}

// CancelQueued takes the queued prompt itemID out of the queue, unsent.
func (o *Orchestrator) CancelQueued(ctx context.Context, sessionID, itemID string) error {
	a, err := o.actor(ctx, sessionID)
	if err != nil {
		return err
	}
	return a.cancelQueued(ctx, itemID)
}

func (o *Orchestrator) Respond(ctx context.Context, sessionID, approvalID string, r harness.Response, commandID string) error {
	a, err := o.actor(ctx, sessionID)
	if err != nil {
		return err
	}
	return a.respond(ctx, approvalID, r, commandID)
}

func (o *Orchestrator) SetMode(ctx context.Context, sessionID, mode string) error {
	a, err := o.actor(ctx, sessionID)
	if err != nil {
		return err
	}
	return a.setMode(ctx, mode)
}

// SetModel changes what a session runs: its agent, model and effort. An
// empty harness keeps the current agent; an empty model or effort is that
// agent's default.
func (o *Orchestrator) SetModel(ctx context.Context, sessionID, harnessID, model, effort string) (*model.Session, error) {
	a, err := o.actor(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return a.setModel(ctx, harnessID, model, effort)
}

// Rename gives the session the user's title, which rad's naming then leaves
// alone; "" gives it back to rad's naming.
func (o *Orchestrator) Rename(ctx context.Context, sessionID, title string) (*model.Session, error) {
	a, err := o.actor(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return a.rename(ctx, title)
}

// MarkRead records that a client showed the session: it is no longer unread.
func (o *Orchestrator) MarkRead(ctx context.Context, sessionID string) error {
	a, err := o.actor(ctx, sessionID)
	if err != nil {
		return err
	}
	return a.markRead(ctx)
}

func (o *Orchestrator) Archive(ctx context.Context, sessionID string, removeWorktree bool) error {
	a, err := o.actor(ctx, sessionID)
	if err != nil {
		return err
	}
	err = a.archive(ctx, removeWorktree)
	// The actor refuses prompts now; if the store didn't take the archive,
	// the next command loads the session afresh.
	o.mu.Lock()
	delete(o.actors, sessionID)
	o.mu.Unlock()
	o.dropToken(sessionID)
	return err
}

// Unarchive brings an archived session back: it takes prompts again, and
// its agent picks up its conversation. A worktree archived with it is made
// again from its branch.
func (o *Orchestrator) Unarchive(ctx context.Context, sessionID string) (*model.Session, error) {
	a, err := o.actor(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return a.unarchive(ctx)
}

// Delete removes a session for good, archived or not: its agent stops, and
// its transcript and checkpoints are deleted. removeWorktree deletes its
// worktree too; its branch is kept.
func (o *Orchestrator) Delete(ctx context.Context, sessionID string, removeWorktree bool) error {
	a, err := o.actor(ctx, sessionID)
	if err != nil {
		return err
	}
	err = a.delete(ctx, removeWorktree)
	// The actor refuses everything now; if the store kept the session, the
	// next command loads it afresh.
	o.mu.Lock()
	delete(o.actors, sessionID)
	delete(o.parents, sessionID)
	o.mu.Unlock()
	o.dropToken(sessionID)
	return err
}

// Recover fixes up state left behind by a previous process: running turns are
// interrupted, pending approvals expire, streaming items are finalized, and
// background tasks are gone.
func (o *Orchestrator) Recover(ctx context.Context) error {
	sessions, err := o.st.Sessions(ctx)
	if err != nil {
		return err
	}
	pending, err := o.st.ItemsWithStatus(ctx, "", model.ItemPending)
	if err != nil {
		return err
	}
	inProgress, err := o.st.ItemsWithStatus(ctx, "", model.ItemInProgress)
	if err != nil {
		return err
	}
	queued, err := o.st.ItemsWithStatus(ctx, "", model.ItemQueued)
	if err != nil {
		return err
	}
	_, err = o.st.Write(ctx, func(w *store.W) error {
		for _, it := range pending {
			if it.Kind == model.ItemApproval {
				it.Status = model.ItemExpired
				if err := w.PutItem(it); err != nil {
					return err
				}
			} else {
				inProgress = append(inProgress, it) // e.g. a tool call awaiting approval
			}
		}
		for _, it := range inProgress {
			it.Status = model.ItemCompleted
			if it.Kind == model.ItemToolCall {
				it.Status = model.ItemFailed
			}
			if err := w.PutItem(it); err != nil {
				return err
			}
		}
		for _, it := range queued {
			it.Status = model.ItemCancelled
			if err := w.PutItem(it); err != nil {
				return err
			}
		}
		for _, s := range sessions {
			if s.Status != model.SessionRunning && s.Status != model.SessionAwaitingApproval {
				if len(s.BackgroundTasks) > 0 {
					s.BackgroundTasks = nil // they ended with the agent; no news to sort by
					if err := w.PutSessionKeepingTime(s); err != nil {
						return err
					}
				}
				continue
			}
			s.BackgroundTasks = nil
			turns, err := o.st.Turns(ctx, s.ID)
			if err != nil {
				return err
			}
			for _, t := range turns {
				if t.Status == model.TurnRunning {
					t.Status = model.TurnInterrupted
					now := w.Now()
					t.EndedAt = &now
					if err := w.PutTurn(t); err != nil {
						return err
					}
				}
			}
			s.ItemCount++
			if err := w.PutItem(&model.Item{ID: store.NewID(), SessionID: s.ID, Order: s.ItemCount, Kind: model.ItemNotice,
				Status: model.ItemCompleted, Text: "Server restarted while a turn was running; it was interrupted."}); err != nil {
				return err
			}
			if err := w.SetItemCount(s.ID, s.ItemCount); err != nil {
				return err
			}
			s.Status = model.SessionIdle
			s.Unread = true
			if err := w.PutSession(s); err != nil {
				return err
			}
		}
		return nil
	})
	return err
}

// Run reaps idle runtimes, records switched branches, and keeps usage
// limits and pull requests fresh, until ctx is done.
func (o *Orchestrator) Run(ctx context.Context) {
	go o.watchLimits(ctx)
	go o.watchPullRequests(ctx)
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	branches := time.NewTicker(branchPoll)
	defer branches.Stop()
	heads := map[string]*head{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-branches.C:
			o.pollBranches(ctx, heads)
		case <-t.C:
			o.mu.Lock()
			actors := make([]*actor, 0, len(o.actors))
			for _, a := range o.actors {
				actors = append(actors, a)
			}
			o.mu.Unlock()
			for _, a := range actors {
				a.reapIfIdle(o.opt.IdleTimeout)
			}
		}
	}
}

// Shutdown stops every runtime, and the system agent.
func (o *Orchestrator) Shutdown() {
	o.stopBg()
	defer o.naming.Wait()
	defer o.reports.Wait()
	o.mu.Lock()
	actors := make([]*actor, 0, len(o.actors))
	for _, a := range o.actors {
		actors = append(actors, a)
	}
	o.mu.Unlock()
	var wg sync.WaitGroup
	for _, a := range actors {
		if rt := a.detach("server shutting down"); rt != nil {
			wg.Add(1)
			go func() { defer wg.Done(); rt.Close() }()
		}
	}
	wg.Wait()
}

func titleFrom(prompt string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(model.MentionDisplay(prompt)), "\n")
	if line == "" {
		return "New session"
	}
	if utf8.RuneCountInString(line) > 80 {
		r := []rune(line)
		line = string(r[:79]) + "…"
	}
	return line
}

func slug(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= 32 {
			break
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "session"
	}
	return out
}

func checkpointRef(sessionID string, n int, phase string) string {
	return fmt.Sprintf("refs/ra/cp/%s/%d-%s", sessionID, n, phase)
}
