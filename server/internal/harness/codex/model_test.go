package codex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"remote-agent/internal/config"
	"remote-agent/internal/harness"
	"remote-agent/internal/harness/replaytest"
)

func TestSetModelOnNextTurn(t *testing.T) {
	path := prefixTranscript(t, "testdata/compact.ndjson", 7, `
{"dir":"out","frame":{"id":3,"method":"turn/start","params":{"model":"gpt-other","effort":"high"}}}
{"dir":"in","frame":{"id":3,"result":{"turn":{"id":"t1"}}}}
`)
	root := t.TempDir()
	cwd := filepath.Join(root, "codex-rec/ws")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	exe, env := replaytest.Command(t, path, root)
	diag := filepath.Join(t.TempDir(), "diag.ndjson")
	rt, err := New(config.Command{Command: exe, Env: env}).Open(context.Background(), harness.OpenOptions{
		SessionID: "local", Cwd: cwd, Mode: "auto", DiagPath: diag,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	if err := rt.SetModel(context.Background(), "gpt-other", "high"); err != nil {
		t.Fatal(err)
	}
	if err := rt.Prompt(context.Background(), harness.Input{Text: "go on"}); err != nil {
		t.Fatal(err)
	}
	_, sent := replaytest.Diag(t, diag)
	var turn map[string]any
	for _, f := range sent {
		if f["method"] == "turn/start" {
			turn = f
		}
	}
	params, _ := turn["params"].(map[string]any)
	if params["model"] != "gpt-other" || params["effort"] != "high" {
		t.Fatalf("turn/start params: %#v", params)
	}
	// A default model or effort waits for the thread to resume: turn/start
	// can't clear what an earlier turn set, and Plan needs a model's name.
	for _, c := range [][2]string{{"", "high"}, {"gpt-other", ""}} {
		if err := rt.SetModel(context.Background(), c[0], c[1]); !errors.Is(err, harness.ErrReopen) {
			t.Fatalf("SetModel(%q, %q) = %v, want ErrReopen", c[0], c[1], err)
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
