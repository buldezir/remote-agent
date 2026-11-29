package main

import (
	"path/filepath"

	"remote-agent/internal/config"
	"remote-agent/internal/harness"
	"remote-agent/internal/harness/acp"
	"remote-agent/internal/harness/claude"
	"remote-agent/internal/harness/codex"
	"remote-agent/internal/harness/pi"
)

// harnessesFor builds the real harness adapters from config.
func harnessesFor(cfg *config.Config) []harness.Harness {
	hs := []harness.Harness{
		claude.New(cfg.HarnessCmd("claude")),
		codex.New(cfg.HarnessCmd("codex")),
		pi.New(cfg.HarnessCmd("pi")),
	}
	for _, a := range cfg.ACP {
		// The models and efforts its sessions reported, for the pickers
		// before its first session after a restart.
		hs = append(hs, acp.New(a).WithCache(filepath.Join(cfg.DataDir, "acp-"+a.ID+".json")))
	}
	return hs
}
