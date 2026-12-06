package api

import (
	"context"
	"encoding/json"
	"errors"

	"remote-agent/internal/fsbrowse"
	"remote-agent/internal/gitx"
	"remote-agent/internal/harness"
	"remote-agent/internal/model"
	"remote-agent/internal/orchestrator"
	"remote-agent/internal/store"
	"remote-agent/internal/tasks"
)

func decode[T any](raw json.RawMessage) (T, error) {
	var v T
	if len(raw) == 0 || string(raw) == "null" {
		return v, nil
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, invalid("bad params: %v", err)
	}
	return v, nil
}

// call decodes params into P and invokes f.
func call[P any](raw json.RawMessage, f func(P) (any, error)) (any, error) {
	p, err := decode[P](raw)
	if err != nil {
		return nil, err
	}
	return f(p)
}

type idParams struct {
	ID string `json:"id"`
}

type sessionParams struct {
	SessionID string `json:"sessionId"`
}

type pathParams struct {
	Path string `json:"path"`
}

type harnessListParams struct {
	Refresh bool `json:"refresh"`
}

type promptParams struct {
	CommandID string   `json:"commandId"`
	SessionID string   `json:"sessionId"`
	Text      string   `json:"text"`
	Images    []string `json:"images,omitempty"` // ids from POST /v1/images
	Steer     bool     `json:"steer,omitempty"`  // join the running turn (session.steer)
}

type saveDraftParams struct {
	SessionID string   `json:"sessionId"`
	Text      string   `json:"text"`
	Images    []string `json:"images,omitempty"` // ids from POST /v1/images
}

type sendDraftParams struct {
	CommandID string `json:"commandId"`
	SessionID string `json:"sessionId"`
}

type interruptParams struct {
	SessionID string `json:"sessionId"`
	Force     bool   `json:"force"`
}

type queuedPromptParams struct {
	SessionID string `json:"sessionId"`
	ItemID    string `json:"itemId"`
}

type setModeParams struct {
	SessionID string `json:"sessionId"`
	Mode      string `json:"mode"`
}

type setModelParams struct {
	SessionID string `json:"sessionId"`
	Harness   string `json:"harness,omitempty"`
	Model     string `json:"model,omitempty"`
	Effort    string `json:"effort,omitempty"`
}

type renameParams struct {
	SessionID string `json:"sessionId"`
	Title     string `json:"title"` // "": rad names it
}

type archiveParams struct { // session.archive and session.delete
	SessionID      string `json:"sessionId"`
	RemoveWorktree bool   `json:"removeWorktree"`
}

type respondParams struct {
	CommandID  string            `json:"commandId"`
	SessionID  string            `json:"sessionId"`
	ApprovalID string            `json:"approvalId"`
	OptionID   string            `json:"optionId"`
	Message    string            `json:"message,omitempty"`
	Answers    map[string]string `json:"answers,omitempty"`
}

type turnDiffParams struct {
	TurnID string   `json:"turnId"`
	Paths  []string `json:"paths,omitempty"`
}

type sessionDiffParams struct {
	SessionID string   `json:"sessionId"`
	Paths     []string `json:"paths,omitempty"`
}

type revertParams struct {
	SessionID string `json:"sessionId"`
	Turn      int    `json:"turn"`
}

type projectIDParams struct {
	ProjectID string `json:"projectId"`
}

type importableParams struct {
	ProjectID string `json:"projectId"`
	Harness   string `json:"harness"`
}

func (c *conn) dispatch(method string, raw json.RawMessage) (any, error) {
	// Commands outlive a dropped connection: a half-applied create or prompt
	// is worse than finishing it. Clients retry with the same commandId.
	ctx := orchestrator.WithClient(context.WithoutCancel(c.ctx), c.device.Name)
	o := c.s.orch
	switch method {
	case "server.info":
		return serverInfoResult{serverInfo: c.s.info(), Roots: c.s.fs.Roots(), DeviceID: c.device.ID, Terminal: c.s.Terminals != nil, Terminals: c.s.Terminals != nil, Drafts: true, Forks: true, ForkInWorktree: true,
			Commit: c.s.Tasks != nil, Search: true, Rename: true, Unarchive: true, Devices: c.s.PairURLs != nil, ModelSwitch: true}, nil

	case "device.unpair":
		// The phone forgets this server: revoke its own token. The socket is
		// closed by the periodic revalidation (or by the client).
		_, err := c.s.st.DeleteDevice(ctx, c.device.ID)
		return nil, err

	case "device.pairingLink":
		return c.s.pairingLink(ctx)

	case "device.list":
		return c.s.deviceList(ctx, c.device.ID)

	case "device.revoke":
		return call(raw, func(p idParams) (any, error) { return nil, c.s.revokeDevice(ctx, p.ID) })

	case "harness.list":
		return call(raw, func(p harnessListParams) (any, error) {
			return map[string]any{"harnesses": o.Registry().Installed(ctx, p.Refresh)}, nil
		})

	case "harness.update":
		return call(raw, func(p harnessParams) (any, error) { return c.s.updateAgent(ctx, p.Harness) })

	case "harness.login":
		return call(raw, func(p harnessParams) (any, error) { return c.s.loginAgent(ctx, p.Harness) })

	case "server.settings":
		return o.Settings(ctx)

	case "server.setSettings":
		return call(raw, func(p model.ServerSettings) (any, error) { return o.SetSettings(ctx, p) })

	case "terminal.list":
		return c.s.terminalList(ctx)

	case "terminal.closeAll":
		if c.s.Terminals == nil {
			return map[string]int{"closed": 0}, nil
		}
		return map[string]int{"closed": c.s.Terminals.CloseAll()}, nil

	case "server.checkUpdate":
		return call(raw, func(p checkUpdateParams) (any, error) { return c.s.checkUpdate(ctx, p) })

	case "server.update":
		return c.s.updateServer(ctx)

	case "task.list":
		return call(raw, func(p sessionParams) (any, error) {
			list := []model.Task{}
			if c.s.Tasks != nil {
				list = c.s.Tasks.List(p.SessionID)
			}
			return map[string]any{"tasks": list}, nil
		})

	case "task.get", "task.cancel", "task.input":
		if c.s.Tasks == nil {
			return nil, &methodError{"not_found", tasks.ErrNotFound.Error()}
		}
		return call(raw, func(p taskInputParams) (any, error) {
			switch method {
			case "task.get":
				t, err := c.s.Tasks.Get(p.ID)
				return t, c.s.taskError(err)
			case "task.cancel":
				return nil, c.s.taskError(c.s.Tasks.Cancel(p.ID))
			default:
				return nil, c.s.taskError(c.s.Tasks.Input(p.ID, p.Text))
			}
		})

	case "fs.list":
		return call(raw, func(p pathParams) (any, error) {
			l, err := c.s.fs.List(p.Path)
			if errors.Is(err, fsbrowse.ErrOutsideRoots) {
				return nil, invalid("%v", err)
			}
			return l, err
		})

	case "project.list":
		o.RefreshProjects(ctx) // any that git init made repositories since
		ps, err := c.s.st.Projects(ctx)
		if ps == nil {
			ps = []*model.Project{}
		}
		return map[string]any{"projects": ps}, err

	case "project.add":
		return call(raw, func(p pathParams) (any, error) {
			path, err := c.s.fs.Resolve(p.Path)
			if err != nil {
				return nil, invalid("%v", err)
			}
			return o.AddProject(ctx, path)
		})

	case "project.remove":
		return call(raw, func(p idParams) (any, error) { return nil, o.RemoveProject(ctx, p.ID) })

	case "session.list":
		ss, err := c.s.st.Sessions(ctx)
		if ss == nil {
			ss = []*model.Session{}
		}
		return map[string]any{"sessions": ss}, err

	case "session.create":
		return call(raw, func(p orchestrator.CreateSessionParams) (any, error) { return o.CreateSession(ctx, p) })

	case "session.fork":
		return call(raw, func(p orchestrator.ForkParams) (any, error) { return o.Fork(ctx, p) })

	case "session.importable":
		return call(raw, func(p importableParams) (any, error) {
			list, err := o.Importable(ctx, p.ProjectID, p.Harness)
			return map[string]any{"sessions": list}, err
		})

	case "session.import":
		return call(raw, func(p orchestrator.ImportParams) (any, error) { return o.Import(ctx, p) })

	case "session.search":
		return call(raw, func(p store.SearchParams) (any, error) {
			results, more, err := c.s.st.Search(ctx, p)
			return model.SearchResults{Results: results, More: more, Indexing: c.s.st.Indexing()}, err
		})

	case "session.commands":
		return call(raw, func(p sessionParams) (any, error) {
			commands, err := o.Commands(ctx, p.SessionID)
			return map[string]any{"commands": commands}, err
		})

	case "session.prompt":
		return call(raw, func(p promptParams) (any, error) {
			return o.Prompt(ctx, p.SessionID, p.Text, p.Images, p.CommandID, p.Steer)
		})

	case "session.saveDraft":
		return call(raw, func(p saveDraftParams) (any, error) { return o.SaveDraft(ctx, p.SessionID, p.Text, p.Images) })

	case "session.sendDraft":
		return call(raw, func(p sendDraftParams) (any, error) { return o.SendDraft(ctx, p.SessionID, p.CommandID) })

	case "session.interrupt":
		return call(raw, func(p interruptParams) (any, error) { return nil, o.Interrupt(ctx, p.SessionID, p.Force) })

	case "session.sendNow":
		return call(raw, func(p queuedPromptParams) (any, error) { return nil, o.SendNow(ctx, p.SessionID, p.ItemID) })

	case "session.steer":
		return call(raw, func(p queuedPromptParams) (any, error) { return nil, o.Steer(ctx, p.SessionID, p.ItemID) })

	case "session.cancelQueued":
		return call(raw, func(p queuedPromptParams) (any, error) { return nil, o.CancelQueued(ctx, p.SessionID, p.ItemID) })

	case "session.setMode":
		return call(raw, func(p setModeParams) (any, error) { return nil, o.SetMode(ctx, p.SessionID, p.Mode) })

	case "session.setModel":
		return call(raw, func(p setModelParams) (any, error) {
			return o.SetModel(ctx, p.SessionID, p.Harness, p.Model, p.Effort)
		})

	case "session.rename":
		return call(raw, func(p renameParams) (any, error) { return o.Rename(ctx, p.SessionID, p.Title) })

	case "session.markRead":
		return call(raw, func(p sessionParams) (any, error) { return nil, o.MarkRead(ctx, p.SessionID) })

	case "session.archive":
		return call(raw, func(p archiveParams) (any, error) {
			// End the session's shell first, so nothing it runs writes into
			// a worktree as it's removed, and again for one opened meanwhile.
			c.s.closeTerminal(p.SessionID)
			defer c.s.closeTerminal(p.SessionID)
			return nil, o.Archive(ctx, p.SessionID, p.RemoveWorktree)
		})

	case "session.unarchive":
		return call(raw, func(p sessionParams) (any, error) { return o.Unarchive(ctx, p.SessionID) })

	case "session.delete":
		return call(raw, func(p archiveParams) (any, error) {
			c.s.closeTerminal(p.SessionID)
			defer c.s.closeTerminal(p.SessionID)
			return nil, o.Delete(ctx, p.SessionID, p.RemoveWorktree)
		})

	case "approval.respond":
		return call(raw, func(p respondParams) (any, error) {
			return nil, o.Respond(ctx, p.SessionID, p.ApprovalID,
				harness.Response{OptionID: p.OptionID, Message: p.Message, Answers: p.Answers}, p.CommandID)
		})

	case "subscribe":
		return call(raw, func(p subscribeParams) (any, error) { return c.subscribe(p) })

	case "unsubscribe":
		return call(raw, func(p streamParams) (any, error) { c.unsubscribe(p.Stream); return nil, nil })

	case "git.turnDiff":
		return call(raw, func(p turnDiffParams) (any, error) { return o.TurnDiff(ctx, p.TurnID, p.Paths) })

	case "git.sessionDiff":
		return call(raw, func(p sessionDiffParams) (any, error) { return o.SessionDiff(ctx, p.SessionID, p.Paths) })

	case "git.revert":
		return call(raw, func(p revertParams) (any, error) {
			files, err := o.Revert(ctx, p.SessionID, p.Turn)
			if files == nil {
				files = []gitx.FileStat{}
			}
			return map[string]any{"files": files}, err
		})

	case "git.commitPreview":
		return call(raw, func(p sessionParams) (any, error) { return o.CommitPreview(ctx, p.SessionID) })

	case "git.commit":
		return call(raw, func(p orchestrator.CommitParams) (any, error) { return c.s.commit(ctx, p) })

	case "git.branches":
		return call(raw, func(p projectIDParams) (any, error) {
			proj, err := c.s.st.Project(ctx, p.ProjectID)
			if err != nil {
				return nil, &methodError{"not_found", "project not found"}
			}
			return c.s.branches(ctx, proj)
		})
	}
	return nil, &methodError{"method_not_found", "unknown method " + method}
}

// branches lists a project's branches, the one its folder has checked out,
// and its worktrees but the main one: for git.branches and list_branches.
func (s *Server) branches(ctx context.Context, proj *model.Project) (map[string]any, error) {
	if !s.orch.RefreshGit(ctx, proj) {
		return map[string]any{"branches": []string{}, "current": "", "worktrees": []model.WorktreeInfo{}}, nil
	}
	bs, err := gitx.Branches(ctx, proj.Path)
	if err != nil {
		return nil, err
	}
	wts, err := gitx.Worktrees(ctx, proj.Path)
	if err != nil {
		return nil, err
	}
	worktrees := []model.WorktreeInfo{}
	for _, wt := range wts {
		if !wt.Main {
			worktrees = append(worktrees, model.WorktreeInfo{Path: wt.Path, Branch: wt.Branch})
		}
	}
	return map[string]any{"branches": bs, "current": gitx.CurrentBranch(ctx, proj.Path), "worktrees": worktrees}, nil
}
