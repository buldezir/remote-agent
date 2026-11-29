package acp

import (
	"slices"

	"remote-agent/internal/model"
)

// modeMap gives an agent rad's modes in place of its own: each is one of
// the agent's modes, and the flags its command starts with for it.
type modeMap struct {
	modes       []model.Choice
	defaultMode string
	agentMode   string // for the sessions agents start through rad's tools: one that asks
	byMode      map[string]nativeMode
}

type nativeMode struct {
	mode  string   // the agent's own mode
	flags []string // before the command's arguments
}

// cursorModes are Cursor's, as Claude Code's and Codex's are named. Yolo is
// Run Everything, --force: Cursor reads --yolo, its alias elsewhere, only
// for a worktree's trust in ACP. Cursor's --auto-review would be Auto, but
// its ACP server ignores it, so Auto is Cursor's Agent mode, which asks
// before what its allowlist doesn't cover. Its Ask mode still works for
// the sessions that have it.
var cursorModes = &modeMap{
	modes: []model.Choice{
		{ID: "yolo", Name: "Yolo", Description: "Never ask: edit and run anything"},
		{ID: "plan", Name: "Plan", Description: "Read-only; propose a plan first"},
		{ID: "auto", Name: "Auto", Description: "Ask before commands Cursor's allowlist doesn't cover"},
	},
	defaultMode: "yolo",
	agentMode:   "auto",
	byMode: map[string]nativeMode{
		"yolo": {mode: "agent", flags: []string{"--force"}},
		"plan": {mode: "plan"},
		"auto": {mode: "agent"},
	},
}

// native is the agent's mode and flags for a mode of rad's; a mode the map
// doesn't name is the agent's own.
func (m *modeMap) native(mode string) nativeMode {
	if m != nil {
		if n, ok := m.byMode[mode]; ok {
			return n
		}
	}
	return nativeMode{mode: mode}
}

// radMode names the agent's mode, in a process started with flags, as rad
// does.
func (m *modeMap) radMode(native string, flags []string) string {
	if m != nil {
		for _, c := range m.modes {
			if n := m.byMode[c.ID]; n.mode == native && slices.Equal(n.flags, flags) {
				return c.ID
			}
		}
	}
	return native
}
