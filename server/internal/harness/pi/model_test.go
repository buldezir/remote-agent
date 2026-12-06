package pi

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"remote-agent/internal/harness"
	"remote-agent/internal/harness/replaytest"
)

func TestSetModel(t *testing.T) {
	path := prefixTranscript(t, "testdata/compact.ndjson", 4, `
{"dir":"out","frame":{"id":"2","type":"set_model","provider":"cursor","modelId":"other"}}
{"dir":"in","frame":{"id":"2","type":"response","command":"set_model","success":true}}
{"dir":"out","frame":{"id":"3","type":"set_thinking_level","level":"high"}}
{"dir":"in","frame":{"id":"3","type":"response","command":"set_thinking_level","success":true}}
{"dir":"out","frame":{"id":"4","type":"get_state"}}
{"dir":"in","frame":{"id":"4","type":"response","command":"get_state","success":true,"data":{"model":{"id":"other","provider":"cursor","reasoning":true},"thinkingLevel":"high","isStreaming":false}}}
`)
	rt, diag := open(t, path, "local")
	defer rt.Close()
	if err := rt.SetModel(context.Background(), "cursor/other", "high"); err != nil {
		t.Fatal(err)
	}
	_, sent := replaytest.Diag(t, diag)
	var model, level map[string]any
	for _, f := range sent {
		switch f["type"] {
		case "set_model":
			model = f
		case "set_thinking_level":
			level = f
		}
	}
	if model["provider"] != "cursor" || model["modelId"] != "other" {
		t.Fatalf("set_model: %#v", model)
	}
	if level["level"] != "high" {
		t.Fatalf("set_thinking_level: %#v", level)
	}
	// What pi applied, read back after the switch.
	for {
		select {
		case ev := <-rt.Events():
			if m, ok := ev.(harness.ModelInfo); ok && m.ID == "cursor/other" {
				if m.Effort != "high" {
					t.Fatalf("reported %+v", m)
				}
				return
			}
		case <-time.After(2 * time.Second):
			t.Fatal("no model reported after the switch")
		}
	}
}

func prefixTranscript(t *testing.T, src string, n int, extra string) string {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	start := 0
	for i, c := range b {
		if c == '\n' {
			if i > start {
				lines = append(lines, string(b[start:i]))
			}
			start = i + 1
		}
	}
	if len(lines) < n {
		t.Fatalf("%s has %d lines", src, len(lines))
	}
	path := filepath.Join(t.TempDir(), "replay.ndjson")
	body := ""
	for _, l := range lines[:n] {
		body += l + "\n"
	}
	if err := os.WriteFile(path, []byte(body+extra), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}
