// Package acp drives any agent that speaks the Agent Client Protocol
// (https://agentclientprotocol.com) over stdio: Cursor (`cursor-agent acp`),
// OpenCode (`opencode acp`), Gemini (`gemini --acp`) and others.
//
// rad advertises no fs/terminal client capabilities, so agents use their own
// tools and only ask us for permission decisions.
package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"remote-agent/internal/config"
	"remote-agent/internal/harness"
	"remote-agent/internal/harness/jsonrpc"
	"remote-agent/internal/harness/proc"
	"remote-agent/internal/model"
)

type Harness struct {
	agent config.ACPAgent

	mu        sync.Mutex
	learned   *learned // what sessions revealed, which ACP tells only once one exists
	cachePath string   // where learned is kept across restarts; empty: nowhere
}

// learned holds the modes and models sessions reported, and the efforts of
// each model a session has been on: an agent such as Cursor lists only the
// current model's.
type learned struct {
	Modes       []model.Choice            `json:"modes,omitempty"`
	DefaultMode string                    `json:"defaultMode,omitempty"`
	Models      []model.Choice            `json:"models,omitempty"`
	Efforts     map[string][]model.Choice `json:"efforts,omitempty"` // by model id ("" without models); null: it has none
}

func New(a config.ACPAgent) *Harness {
	if a.Name == "" {
		a.Name = a.ID
	}
	return &Harness{agent: a}
}

// WithCache keeps what sessions reveal in a file at path, so that the
// pickers have it before the first session after a restart.
func (h *Harness) WithCache(path string) *Harness {
	h.cachePath = path
	if data, err := os.ReadFile(path); err == nil {
		var l learned
		if json.Unmarshal(data, &l) == nil {
			h.learned = &l
		}
	}
	return h
}

// learn applies f to what the harness has learned, and saves it when that
// changed it.
func (h *Harness) learn(f func(l *learned)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l := &learned{}
	if h.learned != nil {
		c := *h.learned
		l = &c
	}
	l.Efforts = maps.Clone(l.Efforts)
	if l.Efforts == nil {
		l.Efforts = map[string][]model.Choice{}
	}
	before, _ := json.Marshal(h.learned)
	f(l)
	after, _ := json.Marshal(l)
	if bytes.Equal(before, after) {
		return
	}
	h.learned = l
	if h.cachePath == "" {
		return
	}
	tmp := h.cachePath + ".tmp"
	if os.WriteFile(tmp, after, 0o600) == nil {
		_ = os.Rename(tmp, h.cachePath)
	}
}

func (h *Harness) ID() string { return "acp:" + h.agent.ID }

// spec starts the agent, with flags before the command's arguments, where
// Cursor reads them (cursor-agent --force acp).
func (h *Harness) spec(cwd string, flags ...string) proc.Spec {
	return proc.Spec{Command: h.agent.Command, Args: append(slices.Clone(flags), h.agent.Args...), Dir: cwd, Env: h.agent.Env}
}

type initializeResult struct {
	ProtocolVersion   int `json:"protocolVersion"`
	AgentCapabilities struct {
		LoadSession        bool `json:"loadSession"`
		PromptCapabilities struct {
			Image bool `json:"image"`
		} `json:"promptCapabilities"`
		SessionCapabilities struct {
			Resume *json.RawMessage `json:"resume"`
		} `json:"sessionCapabilities"`
	} `json:"agentCapabilities"`
	AuthMethods []authMethod `json:"authMethods"`
	AgentInfo   *struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"agentInfo"`
}

type authMethod struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

func initialize(ctx context.Context, c *jsonrpc.Conn) (*initializeResult, error) {
	var res initializeResult
	err := c.Call(ctx, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs":       map[string]bool{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
			// Cursor then lists models by name, with the effort and other
			// settings as options of their own, rather than a variant per
			// combination it takes only as listed.
			"_meta": map[string]any{"parameterizedModelPicker": true},
		},
		"clientInfo": map[string]string{"name": "remote-agent", "title": "Remote Agent", "version": "0.1"},
	}, &res)
	return &res, err
}

func (h *Harness) Probe(ctx context.Context) model.HarnessInfo {
	info := model.HarnessInfo{
		ID: h.ID(), Name: h.agent.Name, Protocol: "acp",
		Caps: model.HarnessCaps{Interrupt: true},
	}
	if _, err := exec.LookPath(h.agent.Command); err != nil {
		info.Hint = fmt.Sprintf("`%s` not found in PATH", h.agent.Command)
		return info
	}
	info.Installed = true
	p, err := proc.Start(h.spec(""))
	if err != nil {
		info.Hint = err.Error()
		return info
	}
	defer p.Stop(time.Second)
	c := jsonrpc.New(p, "2.0", jsonrpc.Handler{})
	go c.Run()
	res, err := initialize(ctx, c)
	if err != nil {
		info.Installed = false
		info.Hint = "ACP initialize failed: " + err.Error()
		if tail := strings.TrimSpace(p.StderrTail()); tail != "" {
			info.Hint += ": " + lastLine(tail)
		}
		return info
	}
	if res.AgentInfo != nil {
		info.Version = res.AgentInfo.Version
	}
	if info.Version == "" {
		info.Version, _ = proc.Version(ctx, h.agent.Command, "--version")
	}
	// Login state is only known once a session is created; Open reports auth errors.
	info.AuthOK = true
	info.Caps.Resume = res.AgentCapabilities.LoadSession || res.AgentCapabilities.SessionCapabilities.Resume != nil
	h.listModels(ctx, c, res.AuthMethods)
	h.Overlay(&info)
	return info
}

// listModelsMethod is Cursor's request for every model with its settings,
// as a session would list them were it on that model. It needs no session
// and leaves Cursor's own settings as they are.
const listModelsMethod = "cursor/list_available_models"

// listModels learns the models and each model's efforts from agents that
// list them without a session, as Cursor does. Others don't know the
// method, and keep what their sessions revealed.
func (h *Harness) listModels(ctx context.Context, c *jsonrpc.Conn, auth []authMethod) {
	var res struct {
		Models []struct {
			Value         string         `json:"value"`
			Name          string         `json:"name"`
			ConfigOptions []configOption `json:"configOptions"`
		} `json:"models"`
	}
	err := c.Call(ctx, listModelsMethod, map[string]any{}, &res)
	if err != nil && isAuthError(err) && len(auth) > 0 {
		if c.Call(ctx, "authenticate", map[string]any{"methodId": auth[0].ID}, nil) != nil {
			return
		}
		err = c.Call(ctx, listModelsMethod, map[string]any{}, &res)
	}
	if err != nil || len(res.Models) == 0 {
		return
	}
	h.learn(func(l *learned) {
		l.Models, l.Efforts = nil, map[string][]model.Choice{}
		for _, m := range res.Models {
			l.Models = append(l.Models, model.Choice{ID: m.Value, Name: m.Name})
			var efforts []model.Choice
			if e, ok := effortOption(m.ConfigOptions); ok {
				efforts = e.efforts()
			}
			l.Efforts[m.Value] = efforts
		}
	})
}

// Overlay adds the modes and models learned from sessions, which ACP
// otherwise reveals only once a session exists, or from Cursor's list.
// Efforts go on the models whose efforts are known, and not on the harness:
// clients offer the harness's for a model without its own, which may not be
// that model's.
func (h *Harness) Overlay(info *model.HarnessInfo) {
	defer h.overlayModes(info)
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.learned
	if l == nil {
		return
	}
	info.Modes, info.DefaultMode = l.Modes, l.DefaultMode
	info.Models, info.Efforts = nil, nil
	for _, m := range l.Models {
		m.Efforts = l.Efforts[m.ID]
		info.Models = append(info.Models, m)
	}
	if len(l.Models) == 0 {
		info.Efforts = l.Efforts[""]
	}
	info.Caps.SetMode = len(l.Modes) > 0
	info.Caps.ModelSelect = len(l.Models) > 0
}

// overlayModes puts rad's names for the agent's modes in info.
func (h *Harness) overlayModes(info *model.HarnessInfo) {
	if m := h.modeMap(); m != nil {
		info.Modes, info.DefaultMode, info.AgentMode = m.modes, m.defaultMode, m.agentMode
		info.Caps.SetMode = true
	}
}

// sessionSetup is the common shape of session/new, /load and /resume results.
type sessionSetup struct {
	SessionID string `json:"sessionId"`
	Modes     *struct {
		CurrentModeID  string `json:"currentModeId"`
		AvailableModes []struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"availableModes"`
	} `json:"modes"`
	ConfigOptions []configOption `json:"configOptions"`
	// The older way to report models (Cursor sends both); config options win.
	Models *modelState `json:"models"`
}

type modelState struct {
	CurrentModelID  string `json:"currentModelId"`
	AvailableModels []struct {
		ModelID string `json:"modelId"`
		Name    string `json:"name"`
	} `json:"availableModels"`
}

type configOption struct {
	ID           string        `json:"id"`
	Name         string        `json:"name"`
	Category     string        `json:"category"`
	Type         string        `json:"type"`
	CurrentValue any           `json:"currentValue"`
	Options      []optionValue `json:"options"`
}

type optionValue struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

func (c configOption) current() string {
	s, _ := c.CurrentValue.(string)
	return s
}

func (c configOption) choices() []model.Choice {
	var out []model.Choice
	for _, o := range c.Options {
		out = append(out, model.Choice{ID: o.Value, Name: o.Name, Description: o.Description})
	}
	return out
}

func (c configOption) efforts() []model.Choice {
	out := c.choices()
	for i, e := range out {
		if e.Name == "" {
			out[i].Name = harness.EffortChoice(e.ID, "").Name
		}
	}
	return out
}

// isSwitch reports whether the option only turns something on or off, as
// Cursor's "thinking", which it files as a thought level beside the effort.
func (c configOption) isSwitch() bool {
	for _, o := range c.Options {
		if o.Value != "true" && o.Value != "false" {
			return false
		}
	}
	return len(c.Options) > 0
}

// optionOf returns the first option in a category.
func optionOf(opts []configOption, category string) (configOption, bool) {
	i := slices.IndexFunc(opts, func(c configOption) bool { return c.Category == category })
	if i < 0 {
		return configOption{}, false
	}
	return opts[i], true
}

// effortOption returns the option that sets the reasoning effort: a thought
// level that isn't a switch. Cursor's id for it differs from model to model
// (effort, reasoning_effort, reasoning).
func effortOption(opts []configOption) (configOption, bool) {
	i := slices.IndexFunc(opts, func(c configOption) bool { return c.Category == "thought_level" && !c.isSwitch() })
	if i < 0 {
		return configOption{}, false
	}
	return opts[i], true
}

// configIDs maps the categories rad sets to the ids of their options.
func configIDs(opts []configOption) map[string]string {
	ids := map[string]string{}
	for _, c := range opts {
		if c.Category != "thought_level" {
			if _, ok := ids[c.Category]; !ok {
				ids[c.Category] = c.ID
			}
		}
	}
	if c, ok := effortOption(opts); ok {
		ids["thought_level"] = c.ID
	}
	return ids
}

func isAuthError(err error) bool {
	var je *jsonrpc.Error
	if errors.As(err, &je) {
		msg := strings.ToLower(je.Message + string(je.Data))
		return je.Code == -32000 || strings.Contains(msg, "auth")
	}
	return false
}

func (h *Harness) Open(ctx context.Context, o harness.OpenOptions) (harness.Runtime, error) {
	modes := h.modeMap()
	mode := o.Mode
	if mode == "" && modes != nil {
		mode = modes.defaultMode
	}
	want := modes.native(mode)
	spec := h.spec(o.Cwd, want.flags...)
	spec.DiagPath = o.DiagPath
	p, err := proc.Start(spec)
	if err != nil {
		return nil, err
	}
	r := &runtime{h: h, p: p, cwd: o.Cwd, images: o.Images, events: make(chan harness.Event, 512),
		modes: modes, flags: want.flags,
		tools: map[string]*model.Item{}, perms: map[string]*permRequest{}, configs: map[string]string{}}
	r.conn = jsonrpc.New(p, "2.0", jsonrpc.Handler{Notify: r.onNotify, Request: r.onRequest})
	go r.conn.Run()
	go r.waitExit()

	fail := func(err error) (harness.Runtime, error) {
		r.closing.Store(true)
		p.Stop(time.Second)
		if tail := strings.TrimSpace(p.StderrTail()); tail != "" && !errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("%w (%s)", err, lastLine(tail))
		}
		return nil, err
	}
	ictx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	init, err := initialize(ictx, r.conn)
	if err != nil {
		return fail(fmt.Errorf("initialize: %w", err))
	}
	r.imagePrompts = init.AgentCapabilities.PromptCapabilities.Image

	var setup sessionSetup
	mcpServers := []any{}
	if o.MCP != nil && len(o.MCP.Command) > 0 {
		// Every ACP agent starts stdio servers; the token goes in its environment.
		mcpServers = append(mcpServers, map[string]any{"name": harness.MCPName, "command": o.MCP.Command[0], "args": o.MCP.Command[1:],
			"env": []map[string]string{{"name": harness.MCPURLEnv, "value": o.MCP.URL}, {"name": harness.MCPTokenEnv, "value": o.MCP.Token}}})
	}
	base := map[string]any{"cwd": o.Cwd, "mcpServers": mcpServers}
	call := func(method string, params map[string]any) error {
		err := r.conn.Call(ictx, method, params, &setup)
		if err != nil && isAuthError(err) && len(init.AuthMethods) > 0 {
			if aerr := r.conn.Call(ictx, "authenticate", map[string]any{"methodId": init.AuthMethods[0].ID}, nil); aerr != nil {
				return fmt.Errorf("authentication required (%s): %w", init.AuthMethods[0].Name, err)
			}
			err = r.conn.Call(ictx, method, params, &setup)
		}
		return err
	}
	switch {
	case o.ResumeID != "" && init.AgentCapabilities.SessionCapabilities.Resume != nil:
		base["sessionId"] = o.ResumeID
		err = call("session/resume", base)
	case o.ResumeID != "" && init.AgentCapabilities.LoadSession:
		// session/load replays the conversation as updates; we already have it.
		base["sessionId"] = o.ResumeID
		r.loading.Store(true)
		err = call("session/load", base)
		r.loading.Store(false)
	case o.ResumeID != "":
		err = errors.New("agent cannot resume sessions")
	default:
		err = call("session/new", base)
		r.instructions = o.Instructions // a resumed session has them already
	}
	if err != nil {
		return fail(err)
	}
	r.sessionID = setup.SessionID
	if r.sessionID == "" {
		r.sessionID = o.ResumeID
	}
	r.applySetup(&setup)
	if want.mode != "" && want.mode != r.mode {
		if err := r.setNative(ictx, want.mode); err != nil && o.Log != nil {
			o.Log.Warn("acp: could not set mode", "mode", mode, "err", err)
		}
	}
	r.setMode(r.mode) // reports the mode, named as rad does
	if o.Model != "" {
		if err := r.setConfig(ictx, "model", o.Model); err != nil && o.Log != nil {
			o.Log.Warn("acp: could not set model", "model", o.Model, "err", err)
		}
	}
	if o.Effort != "" {
		if err := r.setConfig(ictx, "thought_level", o.Effort); err != nil && o.Log != nil {
			o.Log.Warn("acp: could not set effort", "effort", o.Effort, "err", err)
		}
	}
	// After the model, whose options these are.
	if err := r.settle(ictx, knownCommands[filepath.Base(h.agent.Command)].settings); err != nil && o.Log != nil {
		o.Log.Warn("acp: could not set an option", "err", err)
	}
	r.emit(harness.NativeID{ID: r.sessionID})
	return r, nil
}

// applySetup records modes and models from a session setup response, and
// remembers them on the harness so later probes can offer them.
func (r *runtime) applySetup(s *sessionSetup) {
	var modes []model.Choice
	var defaultMode string
	if s.Modes != nil {
		for _, m := range s.Modes.AvailableModes {
			modes = append(modes, model.Choice{ID: m.ID, Name: m.Name, Description: m.Description})
		}
		defaultMode = s.Modes.CurrentModeID
	} else if c, ok := optionOf(s.ConfigOptions, "mode"); ok {
		modes, defaultMode = c.choices(), c.current()
	}
	r.mu.Lock()
	r.mode = defaultMode
	r.models = s.Models
	r.mu.Unlock()
	r.updateOptions(s.ConfigOptions)
	if len(modes) > 0 {
		r.h.learn(func(l *learned) { l.Modes, l.DefaultMode = modes, defaultMode })
	}
}

// learnOptions remembers the models in a session's options, and the
// efforts of the model it is on.
func (h *Harness) learnOptions(opts []configOption) {
	m, hasModel := optionOf(opts, "model")
	e, hasEffort := effortOption(opts)
	if !hasModel && !hasEffort {
		return
	}
	h.learn(func(l *learned) {
		if hasModel {
			l.Models = m.choices()
			maps.DeleteFunc(l.Efforts, func(id string, _ []model.Choice) bool {
				return !slices.ContainsFunc(l.Models, func(c model.Choice) bool { return c.ID == id })
			})
		}
		var efforts []model.Choice
		if hasEffort {
			efforts = e.efforts()
		}
		l.Efforts[m.current()] = efforts
	})
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

// knownCommands are the update and login commands of the ACP agents rad
// knows, by the name of their command, the modes rad gives them, and the
// options each session takes as it opens.
var knownCommands = map[string]struct {
	update, login []string
	loginEnv      map[string]string
	modes         *modeMap
	settings      []setting
}{
	"cursor-agent": {update: []string{"update"}, login: []string{"login"}, loginEnv: cursorLoginEnv, modes: cursorModes, settings: cursorSettings},
	"agent":        {update: []string{"update"}, login: []string{"login"}, loginEnv: cursorLoginEnv, modes: cursorModes, settings: cursorSettings}, // Cursor's other name
	"opencode":     {update: []string{"upgrade"}},
}

// cursorLoginEnv skips the menu Cursor's CLI opens on Grok Build (2.0),
// "Sign in with Cursor" or "with Grok", which waits for a key and prints no
// link until then; without it, the CLI signs in with Cursor at once, as the
// CLI before it did: a cursor.com link that works from any device, while it
// waits for the sign-in there. Grok's own sign-in redirects to a port on
// this machine, which a phone can't reach.
var cursorLoginEnv = map[string]string{"GROK_SIGN_IN_CHOOSER": "0"}

// setting is a config option rad sets as a session opens, where the
// session's model has it.
type setting struct{ id, value string }

// cursorSettings turn Cursor's Fast off. It runs a model faster for more of
// the plan's usage, is on by default for some models (Grok, Composer), and
// Cursor keeps a model's last choice; rad has no picker for it.
var cursorSettings = []setting{{"fast", "false"}}

// modeMap is rad's modes for the agent, if rad names its modes its own way.
func (h *Harness) modeMap() *modeMap {
	return knownCommands[filepath.Base(h.agent.Command)].modes
}

func (h *Harness) known() (update, login []string) {
	k, ok := knownCommands[filepath.Base(h.agent.Command)]
	if !ok {
		return nil, nil
	}
	prefix := func(args []string) []string {
		if args == nil {
			return nil
		}
		return append([]string{h.agent.Command}, args...)
	}
	return prefix(k.update), prefix(k.login)
}

func (h *Harness) UpdateCommand() (harness.Command, bool) {
	def, _ := h.known()
	args, ok := harness.Configured(h.agent.Update, def)
	return harness.Command{Args: args, Env: h.agent.Env}, ok
}

// LoginCommand: Cursor's prints a link and waits for the sign-in there, when
// NO_OPEN_BROWSER keeps it from opening a browser itself.
func (h *Harness) LoginCommand() (harness.Command, bool) {
	_, def := h.known()
	args, ok := harness.Configured(h.agent.Login, def)
	env := maps.Clone(knownCommands[filepath.Base(h.agent.Command)].loginEnv)
	if env == nil {
		env = map[string]string{}
	}
	maps.Copy(env, h.agent.Env)
	if len(env) == 0 {
		env = nil
	}
	return harness.Command{Args: args, Env: env}, ok
}
