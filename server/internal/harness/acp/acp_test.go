package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"remote-agent/internal/config"
	"remote-agent/internal/harness"
	"remote-agent/internal/harness/replaytest"
	"remote-agent/internal/model"
)

func TestMain(m *testing.M) {
	replaytest.Main()
	os.Exit(m.Run())
}

const prompt = "Create hello.txt containing hi, then reply with one short sentence."

// openReplay also returns the diag log, which records what the adapter sent.
func openReplay(t *testing.T, id, transcript, ws string, opts ...func(*harness.OpenOptions)) (*Harness, harness.Runtime, string) {
	t.Helper()
	root := t.TempDir()
	cwd := filepath.Join(root, ws)
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	exe, env := replaytest.Command(t, transcript, root)
	h := New(config.ACPAgent{ID: id, Command: exe, Args: []string{"acp"}, Env: env})
	diag := filepath.Join(t.TempDir(), "diag.ndjson")
	o := harness.OpenOptions{SessionID: "local", Cwd: cwd,
		Instructions: "Show images as Markdown.", DiagPath: diag,
		MCP: &harness.MCPServer{URL: "http://127.0.0.1:7421/v1/mcp", Token: "secret-token", Command: []string{"/bin/rad", "mcp"}}}
	for _, f := range opts {
		f(&o)
	}
	rt, err := h.Open(context.Background(), o)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return h, rt, diag
}

// allowOnce picks the first allow_once option (neither transcript asks, though).
func allowOnce(ev harness.ApprovalEvent) string {
	for _, o := range ev.Approval.Options {
		if o.Kind == model.OptionAllowOnce {
			return o.ID
		}
	}
	return ev.Approval.Options[0].ID
}

func texts(items []model.Item) []string {
	var out []string
	for _, it := range items {
		out = append(out, it.Text)
	}
	return out
}

// Every item must be final by the time the turn ends; otherwise a later turn
// would complete it and move it below the next prompt.
func checkFinal(t *testing.T, turn *replaytest.Turn) {
	t.Helper()
	for _, k := range turn.Keys {
		if it := turn.Items[k]; it.Status != model.ItemCompleted {
			t.Errorf("%s item %q is %s at turn end", it.Kind, it.ID, it.Status)
		}
	}
}

func TestReplayCursor(t *testing.T) {
	h, rt, diag := openReplay(t, "cursor", "testdata/cursor.ndjson", "acp-rec/ws")
	if rt.NativeID() != "814aab6f-57ff-49f2-a32c-492fb2ff0b98" {
		t.Errorf("NativeID() = %q", rt.NativeID())
	}

	turn := replaytest.RunTurn(t, rt, prompt, allowOnce)

	// ACP has no system prompt, so the instructions go before the first prompt.
	_, sent := replaytest.Diag(t, diag)
	var blocks []any
	for _, f := range sent {
		if f["method"] == "session/prompt" {
			blocks = f["params"].(map[string]any)["prompt"].([]any)
			break
		}
	}
	if len(blocks) != 2 || blocks[0].(map[string]any)["text"] != "Show images as Markdown." || blocks[1].(map[string]any)["text"] != prompt {
		t.Errorf("first prompt = %v, want the instructions, then the prompt", blocks)
	}
	// rad's MCP server, as `rad mcp` with the URL and token in its environment.
	if i := slices.IndexFunc(sent, func(f map[string]any) bool { return f["method"] == "session/new" }); i < 0 {
		t.Error("no session/new")
	} else if servers := sent[i]["params"].(map[string]any)["mcpServers"].([]any); len(servers) != 1 ||
		fmt.Sprint(servers[0]) != "map[args:[mcp] command:/bin/rad env:[map[name:RAD_MCP_URL value:http://127.0.0.1:7421/v1/mcp] map[name:RAD_MCP_TOKEN value:secret-token]] name:rad]" {
		t.Errorf("mcpServers = %v", servers)
	}

	if got := texts(turn.ItemsOf(model.ItemReasoning)); !slices.Equal(got, []string{
		`Creating hello.txt with "hi" and replying with one short sentence.`,
		`Created hello.txt with "hi". Preparing a short reply.`,
	}) {
		t.Errorf("reasoning = %q", got)
	}
	if got := texts(turn.ItemsOf(model.ItemAssistantMessage)); !slices.Equal(got, []string{
		"I'll create `hello.txt` with `hi` and then reply in one short sentence.",
		"Created `hello.txt` with the word hi.",
	}) {
		t.Errorf("assistant = %q", got)
	}
	// Transcript order: thought, message, tool, thought, message.
	var kinds []model.ItemKind
	for _, k := range turn.Keys {
		kinds = append(kinds, turn.Items[k].Kind)
	}
	if want := []model.ItemKind{model.ItemReasoning, model.ItemAssistantMessage, model.ItemToolCall, model.ItemReasoning, model.ItemAssistantMessage}; !slices.Equal(kinds, want) {
		t.Errorf("item kinds = %v, want %v", kinds, want)
	}

	tools := turn.ItemsOf(model.ItemToolCall)
	if len(tools) != 1 {
		t.Fatalf("tool calls = %+v", tools)
	}
	tool := tools[0].Tool
	if tools[0].Status != model.ItemCompleted || tool.Kind != model.ToolEdit || tool.Name != "Edit File" || tool.Title != "Edit hello.txt" {
		t.Errorf("tool = %s %+v", tools[0].Status, tool)
	}
	if !slices.Equal(tool.Paths, []string{"hello.txt"}) || tool.Output != "Edited hello.txt" {
		t.Errorf("tool paths = %v, output = %q", tool.Paths, tool.Output)
	}
	checkFinal(t, turn)

	if turn.End.Status != model.TurnCompleted || turn.End.Error != "" || turn.End.Usage != nil {
		t.Errorf("turn end = %+v", turn.End)
	}

	// Modes and models learned from session/new are offered by later probes.
	var info model.HarnessInfo
	h.Overlay(&info)
	if info.DefaultMode != "agent" || len(info.Modes) != 3 || len(info.Models) == 0 || !info.Caps.SetMode || !info.Caps.ModelSelect {
		t.Errorf("overlay = %+v", info)
	}

	// Cursor puts the effort in the model value.
	if got, want := turn.ModelInfos(), []harness.ModelInfo{{ID: "grok-4.6[effort=high,fast=true]", Name: "grok-4.6", Effort: "high"}}; !slices.Equal(got, want) {
		t.Errorf("model = %v, want %v", got, want)
	}
	replaytest.CloseClean(t, rt)
}

// With the parameterized picker, Cursor lists models by name and each
// model's effort as an option of its own, which rad sets after the model.
func TestReplayCursorModelAndEffort(t *testing.T) {
	h, rt, diag := openReplay(t, "cursor", "testdata/cursor-models.ndjson", "acp-rec/ws3", func(o *harness.OpenOptions) {
		o.Model, o.Effort = "grok-4.7", "low"
	})
	turn := replaytest.RunTurn(t, rt, "Reply with just OK.", allowOnce)
	if got := texts(turn.ItemsOf(model.ItemAssistantMessage)); !slices.Equal(got, []string{"OK"}) {
		t.Errorf("assistant = %q", got)
	}

	_, sent := replaytest.Diag(t, diag)
	var sets []string
	for _, f := range sent {
		params, _ := f["params"].(map[string]any)
		switch f["method"] {
		case "initialize":
			if meta := fmt.Sprint(params["clientCapabilities"].(map[string]any)["_meta"]); meta != "map[parameterizedModelPicker:true]" {
				t.Errorf("initialize _meta = %s", meta)
			}
		case "session/set_config_option":
			sets = append(sets, fmt.Sprintf("%s=%s", params["configId"], params["value"]))
		}
	}
	// The effort's option is Grok 4.7's, reasoning_effort.
	if want := []string{"model=grok-4.7", "reasoning_effort=low"}; !slices.Equal(sets, want) {
		t.Errorf("set_config_option = %v, want %v", sets, want)
	}
	if got, want := turn.ModelInfos(), []harness.ModelInfo{
		{ID: "grok-4.6", Name: "Grok 4.6", Effort: "high"},
		{ID: "grok-4.7", Name: "Grok 4.7", Effort: "low"},
	}; !slices.Equal(got, want) {
		t.Errorf("model = %v, want %v", got, want)
	}

	// Both models the session was on have their efforts; the others, and the
	// harness, none yet.
	var info model.HarnessInfo
	h.Overlay(&info)
	if len(info.Models) != 49 || !info.Caps.ModelSelect || info.Efforts != nil {
		t.Fatalf("overlay: %d models, efforts %v", len(info.Models), info.Efforts)
	}
	efforts := map[string]string{}
	for _, m := range info.Models {
		var ids []string
		for _, e := range m.Efforts {
			ids = append(ids, e.ID)
		}
		efforts[m.ID] = strings.Join(ids, " ")
	}
	if efforts["grok-4.7"] != "low medium high xhigh" || efforts["grok-4.6"] != "low medium high xhigh" || efforts["claude-opus-5-5"] != "" {
		t.Errorf("efforts = %v", efforts)
	}
	if m := info.Models[slices.IndexFunc(info.Models, func(m model.Choice) bool { return m.ID == "grok-4.7" })]; m.Name != "Grok 4.7" || m.Efforts[3].Name != "Extra High" {
		t.Errorf("grok-4.7 = %+v", m)
	}
	replaytest.CloseClean(t, rt)
}

// Cursor lists every model with its settings without a session, so a probe
// offers them all, each with its own efforts.
func TestProbeCursorModels(t *testing.T) {
	exe, env := replaytest.Command(t, "testdata/cursor-list-models.ndjson", t.TempDir())
	h := New(config.ACPAgent{ID: "cursor", Command: exe, Args: []string{"acp"}, Env: env})
	info := h.Probe(context.Background())
	if !info.Installed || info.Version != "2026.11.22-e9042b2" || !info.Caps.ModelSelect || info.Efforts != nil {
		t.Fatalf("probe = %+v", info)
	}
	efforts := map[string]string{}
	names := map[string]string{}
	for _, m := range info.Models {
		var ids []string
		for _, e := range m.Efforts {
			ids = append(ids, e.ID)
		}
		efforts[m.ID], names[m.ID] = strings.Join(ids, " "), m.Name
	}
	if len(info.Models) != 49 || info.Models[0].ID != "default" || names["default"] != "Auto" || names["claude-opus-5-5"] != "Claude Opus 5.5" {
		t.Errorf("%d models, first %+v, names %v", len(info.Models), info.Models[0], names)
	}
	for id, want := range map[string]string{
		"default":         "",
		"grok-4.7":        "low medium high xhigh",
		"claude-opus-5":   "low medium high xhigh max", // beside its thinking switch
		"claude-sonnet-4": "",                          // only the switch
		"gpt-5.5":         "none low medium high extra-high",
		"kimi-k3":         "low high max",
	} {
		if efforts[id] != want {
			t.Errorf("%s efforts = %q, want %q", id, efforts[id], want)
		}
	}
}

// openCursor opens a recorded Cursor through a link named as its command,
// which gives it rad's modes for Cursor.
func openCursor(t *testing.T, transcript, mode string, opts ...func(*harness.OpenOptions)) (*Harness, *runtime) {
	t.Helper()
	root := t.TempDir()
	cwd := filepath.Join(root, "acp-rec", "ws4")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	exe, env := replaytest.Command(t, transcript, root)
	link := filepath.Join(t.TempDir(), "cursor-agent")
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	h := New(config.ACPAgent{ID: "cursor", Command: link, Args: []string{"acp"}, Env: env})
	o := harness.OpenOptions{SessionID: "local", Cwd: cwd, Mode: mode, DiagPath: filepath.Join(t.TempDir(), "diag.ndjson")}
	for _, f := range opts {
		f(&o)
	}
	rt, err := h.Open(context.Background(), o)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return h, rt.(*runtime)
}

func modesOf(evs []harness.Event) []string {
	var out []string
	for _, ev := range evs {
		if m, ok := ev.(harness.ModeChanged); ok {
			out = append(out, m.Mode)
		}
	}
	return out
}

// rad gives Cursor the modes it gives Claude Code and Codex: Yolo, its
// default, is Cursor's Agent mode started with --force; Auto is its Agent
// mode, which asks; Plan is its Plan mode.
func TestCursorModes(t *testing.T) {
	var info model.HarnessInfo
	New(config.ACPAgent{ID: "cursor", Command: "/usr/local/bin/cursor-agent", Args: []string{"acp"}}).Overlay(&info)
	var ids []string
	for _, m := range info.Modes {
		ids = append(ids, m.ID)
	}
	if !slices.Equal(ids, []string{"yolo", "plan", "auto"}) || info.DefaultMode != "yolo" || info.AgentMode != "auto" || !info.Caps.SetMode {
		t.Errorf("modes %v, default %q, agents' %q, caps %+v", ids, info.DefaultMode, info.AgentMode, info.Caps)
	}
	h := New(config.ACPAgent{ID: "cursor", Command: "agent", Args: []string{"acp"}})
	for mode, want := range map[string]string{"yolo": "--force acp", "auto": "acp", "plan": "acp", "ask": "acp"} {
		if got := strings.Join(h.spec("/w", cursorModes.native(mode).flags...).Args, " "); got != want {
			t.Errorf("%s: args %q, want %q", mode, got, want)
		}
	}
	// Other agents keep their own modes.
	info = model.HarnessInfo{}
	New(config.ACPAgent{ID: "opencode", Command: "opencode"}).Overlay(&info)
	if info.Modes != nil || info.DefaultMode != "" {
		t.Errorf("opencode = %+v", info)
	}
}

// A session opened in Plan sets Cursor's mode; Plan to Auto stays in the
// process, while Yolo, a flag of the command, needs Cursor started again.
func TestCursorModeChanges(t *testing.T) {
	_, r := openCursor(t, "testdata/cursor-modes.ndjson", "plan")
	if !slices.Equal(r.flags, nil) {
		t.Errorf("flags = %v", r.flags)
	}
	ctx := context.Background()
	if err := r.SetMode(ctx, "auto"); err != nil {
		t.Fatal(err)
	}
	if err := r.SetMode(ctx, "yolo"); !errors.Is(err, harness.ErrReopen) {
		t.Errorf("auto to yolo: %v", err)
	}
	if got := modesOf(replaytest.CloseClean(t, r)); !slices.Equal(got, []string{"plan", "auto"}) {
		t.Errorf("modes = %v", got)
	}
}

// Yolo, the default, starts Cursor with --force and reports Cursor's Agent
// mode as Yolo.
func TestCursorYolo(t *testing.T) {
	_, r := openCursor(t, "testdata/cursor-modes.ndjson", "")
	if !slices.Equal(r.flags, []string{"--force"}) {
		t.Errorf("flags = %v", r.flags)
	}
	ctx := context.Background()
	for _, mode := range []string{"auto", "plan"} {
		if err := r.SetMode(ctx, mode); !errors.Is(err, harness.ErrReopen) {
			t.Errorf("yolo to %s: %v", mode, err)
		}
	}
	// Should Cursor change its mode itself, it reads as rad's.
	for _, mode := range []string{"plan", "agent"} {
		if err := r.setNative(ctx, mode); err != nil {
			t.Fatal(err)
		}
	}
	if got := modesOf(replaytest.CloseClean(t, r)); !slices.Equal(got, []string{"yolo", "plan", "yolo"}) {
		t.Errorf("modes = %v", got)
	}
}

// Fast, on by default for Grok 4.7, goes off once the model is set, since
// rad has no picker for it.
func TestCursorFastOff(t *testing.T) {
	var diag string
	_, r := openCursor(t, "testdata/cursor-fast.ndjson", "", func(o *harness.OpenOptions) {
		o.Model, o.Effort, diag = "grok-4.7", "low", o.DiagPath
	})
	replaytest.CloseClean(t, r)
	_, sent := replaytest.Diag(t, diag)
	var sets []string
	for _, f := range sent {
		if f["method"] == "session/set_config_option" {
			params := f["params"].(map[string]any)
			sets = append(sets, fmt.Sprintf("%s=%s", params["configId"], params["value"]))
		}
	}
	if want := []string{"model=grok-4.7", "reasoning_effort=low", "fast=false"}; !slices.Equal(sets, want) {
		t.Errorf("set_config_option = %v, want %v", sets, want)
	}
}

// Cursor's Claude models have a thinking switch beside the effort, and
// some only the switch, which is no effort.
func TestEffortOption(t *testing.T) {
	opus := options(t, `[{"id":"model","category":"model","currentValue":"claude-opus-5","options":[{"value":"default","name":"Auto"},{"value":"claude-opus-5","name":"Claude Opus 5"},{"value":"claude-sonnet-4","name":"Claude Sonnet 4"}]},
		{"id":"thinking","name":"Thinking","category":"thought_level","currentValue":"true","options":[{"value":"false","name":"Off"},{"value":"true","name":"On"}]},
		{"id":"context","name":"Context","category":"model_config","currentValue":"300k","options":[{"value":"300k","name":"300K"},{"value":"1m","name":"1M"}]},
		{"id":"effort","name":"Effort","category":"thought_level","currentValue":"high","options":[{"value":"low","name":"Low"},{"value":"medium","name":"Medium"},{"value":"high","name":"High"},{"value":"xhigh","name":"Extra High"},{"value":"max","name":"Max"}]}]`)
	sonnet := options(t, `[{"id":"model","category":"model","currentValue":"claude-sonnet-4","options":[{"value":"default","name":"Auto"},{"value":"claude-opus-5","name":"Claude Opus 5"},{"value":"claude-sonnet-4","name":"Claude Sonnet 4"}]},
		{"id":"thinking","name":"Thinking","category":"thought_level","currentValue":"false","options":[{"value":"false","name":"Off"},{"value":"true","name":"On"}]}]`)

	if got := configIDs(opus)["thought_level"]; got != "effort" {
		t.Errorf("opus effort option = %q", got)
	}
	if got := modelInfo(opus, nil); got != (harness.ModelInfo{ID: "claude-opus-5", Name: "Claude Opus 5", Effort: "high"}) {
		t.Errorf("opus = %+v", got)
	}
	if id, ok := configIDs(sonnet)["thought_level"]; ok {
		t.Errorf("sonnet effort option = %q", id)
	}
	if got := modelInfo(sonnet, nil); got.Effort != "" {
		t.Errorf("sonnet = %+v", got)
	}

	// A model change lists the new model's options only.
	r := &runtime{h: New(config.ACPAgent{ID: "cursor"}), events: make(chan harness.Event, 4), configs: map[string]string{}}
	r.updateOptions(opus)
	r.updateOptions(sonnet)
	if _, ok := r.configs["thought_level"]; ok || len(r.options) != 2 {
		t.Errorf("after the change: configs %v, %d options", r.configs, len(r.options))
	}
	if ev := (<-r.events).(harness.ModelInfo); ev.ID != "claude-opus-5" {
		t.Errorf("first model = %+v", ev)
	}
	if ev := (<-r.events).(harness.ModelInfo); ev != (harness.ModelInfo{ID: "claude-sonnet-4", Name: "Claude Sonnet 4"}) {
		t.Errorf("second model = %+v", ev)
	}
}

// What sessions revealed outlives the process.
func TestLearnedCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "acp-cursor.json")
	h := New(config.ACPAgent{ID: "cursor"}).WithCache(path)
	h.learnOptions(options(t, `[{"id":"model","category":"model","currentValue":"grok-4.7","options":[{"value":"default","name":"Auto"},{"value":"grok-4.7","name":"Grok 4.7"}]},
		{"id":"reasoning_effort","category":"thought_level","currentValue":"high","options":[{"value":"low","name":"Low"},{"value":"xhigh"}]}]`))
	h.learnOptions(options(t, `[{"id":"model","category":"model","currentValue":"default","options":[{"value":"default","name":"Auto"},{"value":"grok-4.7","name":"Grok 4.7"}]}]`))

	var info model.HarnessInfo
	New(config.ACPAgent{ID: "cursor"}).WithCache(path).Overlay(&info)
	if len(info.Models) != 2 || info.Models[0].Efforts != nil || !info.Caps.ModelSelect {
		t.Fatalf("models = %+v", info.Models)
	}
	if got := info.Models[1].Efforts; len(got) != 2 || got[1].ID != "xhigh" || got[1].Name != "Extra high" {
		t.Errorf("grok-4.7 efforts = %+v", got)
	}
}

func options(t *testing.T, s string) []configOption {
	t.Helper()
	var opts []configOption
	if err := json.Unmarshal([]byte(s), &opts); err != nil {
		t.Fatal(err)
	}
	return opts
}

func TestReplayOpenCode(t *testing.T) {
	_, rt, _ := openReplay(t, "opencode", "testdata/opencode.ndjson", "acp-rec/ws2")
	if rt.NativeID() != "ses_ee207f6aeffehxs1Ib9mB62GAR" {
		t.Errorf("NativeID() = %q", rt.NativeID())
	}

	turn := replaytest.RunTurn(t, rt, prompt, allowOnce)

	// The current mode comes from the "mode" config option.
	var modes []string
	for _, ev := range turn.Events {
		if m, ok := ev.(harness.ModeChanged); ok {
			modes = append(modes, m.Mode)
		}
	}
	if !slices.Equal(modes, []string{"build"}) {
		t.Errorf("modes = %v", modes)
	}

	if got := texts(turn.ItemsOf(model.ItemReasoning)); !slices.Equal(got, []string{"Let me create the file."}) {
		t.Errorf("reasoning = %q", got)
	}
	if got := texts(turn.ItemsOf(model.ItemAssistantMessage)); !slices.Equal(got, []string{"Created hello.txt containing hi."}) {
		t.Errorf("assistant = %q", got)
	}
	tools := turn.ItemsOf(model.ItemToolCall)
	if len(tools) != 1 {
		t.Fatalf("tool calls = %+v", tools)
	}
	tool := tools[0].Tool
	if tools[0].Status != model.ItemCompleted || tool.Kind != model.ToolEdit || tool.Name != "write" || tool.Title != "hello.txt" {
		t.Errorf("tool = %s %+v", tools[0].Status, tool)
	}
	if !slices.Equal(tool.Paths, []string{"hello.txt"}) || tool.Output != "Wrote file successfully." || len(tool.Input) == 0 {
		t.Errorf("tool = %+v", tool)
	}
	checkFinal(t, turn)

	end := turn.End
	if end.Status != model.TurnCompleted || end.Error != "" {
		t.Errorf("turn end = %+v", end)
	}
	if u := end.Usage; u == nil || u.InputTokens != 251 || u.OutputTokens != 7 || u.CacheReadTokens != 10880 {
		t.Errorf("usage = %+v", end.Usage)
	}
	if got, want := turn.Contexts(), []harness.ContextUsage{{Used: 11131, Window: 200000}}; !slices.Equal(got, want) {
		t.Errorf("context = %v, want %v", got, want)
	}

	if got, want := turn.ModelInfos(), []harness.ModelInfo{{ID: "opencode/big-pickle", Name: "OpenCode Zen/Big Pickle"}}; !slices.Equal(got, want) {
		t.Errorf("model = %v, want %v", got, want)
	}
	replaytest.CloseClean(t, rt)
}

func TestValueParam(t *testing.T) {
	for v, want := range map[string]string{
		"grok-4.6[effort=high,fast=true]":                    "high",
		"grok-4.7[context=256k,reasoning_effort=xhigh,fast]": "xhigh",
		"default[]":           "",
		"opencode/big-pickle": "",
	} {
		if got := valueParam(v, "effort", "reasoning_effort"); got != want {
			t.Errorf("valueParam(%q) = %q, want %q", v, got, want)
		}
	}
}

func TestMaintenanceCommands(t *testing.T) {
	for _, tc := range []struct {
		agent         config.ACPAgent
		update, login string
	}{
		{config.ACPAgent{ID: "cursor", Command: "cursor-agent"}, "cursor-agent update", "cursor-agent login"},
		{config.ACPAgent{ID: "cursor", Command: "/home/me/.local/bin/agent"}, "/home/me/.local/bin/agent update", "/home/me/.local/bin/agent login"},
		{config.ACPAgent{ID: "opencode", Command: "opencode"}, "opencode upgrade", ""},
		{config.ACPAgent{ID: "gemini", Command: "gemini"}, "", ""},
		{config.ACPAgent{ID: "gemini", Command: "gemini", Update: []string{"npm", "i", "-g", "@google/gemini-cli"}}, "npm i -g @google/gemini-cli", ""},
		{config.ACPAgent{ID: "cursor", Command: "cursor-agent", Login: []string{}}, "cursor-agent update", ""},
	} {
		h := New(tc.agent)
		u, ok := h.UpdateCommand()
		if got := strings.Join(u.Args, " "); got != tc.update || ok != (tc.update != "") {
			t.Errorf("%s: update %q %v, want %q", tc.agent.Command, got, ok, tc.update)
		}
		l, ok := h.LoginCommand()
		if got := strings.Join(l.Args, " "); got != tc.login || ok != (tc.login != "") {
			t.Errorf("%s: login %q %v, want %q", tc.agent.Command, got, ok, tc.login)
		}
	}
}

// Cursor's CLI on Grok Build asks which way to sign in before it prints a
// link; rad's sign-in skips that menu, and keeps the agent's own variables.
func TestCursorLoginSkipsChooser(t *testing.T) {
	l, _ := New(config.ACPAgent{ID: "cursor", Command: "cursor-agent", Env: map[string]string{"GROK_HOME": "/g"}}).LoginCommand()
	if l.Env["GROK_SIGN_IN_CHOOSER"] != "0" || l.Env["GROK_HOME"] != "/g" {
		t.Errorf("cursor login env = %v", l.Env)
	}
	l, _ = New(config.ACPAgent{ID: "cursor", Command: "cursor-agent", Env: map[string]string{"GROK_SIGN_IN_CHOOSER": "1"}}).LoginCommand()
	if l.Env["GROK_SIGN_IN_CHOOSER"] != "1" {
		t.Errorf("the agent's env should win: %v", l.Env)
	}
	if l, _ := New(config.ACPAgent{ID: "opencode", Command: "opencode", Login: []string{"opencode", "auth"}}).LoginCommand(); l.Env != nil {
		t.Errorf("opencode login env = %v", l.Env)
	}
}
