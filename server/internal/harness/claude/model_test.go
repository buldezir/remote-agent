package claude

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"remote-agent/internal/harness"
)

func TestSetModel(t *testing.T) {
	path := prefixTranscript(t, "testdata/compact.ndjson", 8, `
{"dir":"out","frame":{"type":"control_request","request_id":"req_4","request":{"subtype":"set_model","model":"claude-opus-5-5"}}}
{"dir":"in","frame":{"type":"control_response","response":{"subtype":"success","request_id":"req_4","response":{}}}}
{"dir":"out","frame":{"type":"control_request","request_id":"req_5","request":{"subtype":"apply_flag_settings","settings":{"effortLevel":"low"}}}}
{"dir":"in","frame":{"type":"control_response","response":{"subtype":"success","request_id":"req_5","response":{}}}}
{"dir":"out","frame":{"type":"control_request","request_id":"req_6","request":{"subtype":"get_settings"}}}
{"dir":"in","frame":{"type":"control_response","response":{"subtype":"success","request_id":"req_6","response":{"applied":{"model":"claude-opus-5-5","effort":"low"}}}}}
`)
	rt, _ := openReplay(t, path, "claude-rec/ws", harness.OpenOptions{SessionID: "local-session", Mode: "default"})
	defer rt.Close()
	if err := rt.SetModel(context.Background(), "claude-opus-5-5", "low"); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case ev := <-rt.Events():
			if m, ok := ev.(harness.ModelInfo); ok && m.ID == "claude-opus-5-5" {
				if m.Effort != "low" {
					t.Fatalf("reported %+v", m)
				}
				return
			}
		case <-time.After(2 * time.Second):
			t.Fatal("no model reported after the switch")
		}
	}
}

// A default model or effort can't be set on a live process: Claude would
// keep the one set before.
func TestSetModelDefaultReopens(t *testing.T) {
	path := prefixTranscript(t, "testdata/compact.ndjson", 8, "")
	rt, _ := openReplay(t, path, "claude-rec/ws", harness.OpenOptions{SessionID: "local-session", Mode: "default"})
	defer rt.Close()
	for _, c := range [][2]string{{"", "high"}, {"claude-opus-5-5", ""}, {"", ""}} {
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
	lines := splitLines(b)
	if len(lines) < n {
		t.Fatalf("%s has %d lines", src, len(lines))
	}
	path := filepath.Join(t.TempDir(), "replay.ndjson")
	body := joinLines(lines[:n]) + extra
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func splitLines(b []byte) []string {
	var out []string
	start := 0
	for i, c := range b {
		if c == '\n' {
			if i > start {
				out = append(out, string(b[start:i]))
			}
			start = i + 1
		}
	}
	if start < len(b) {
		out = append(out, string(b[start:]))
	}
	return out
}

func joinLines(lines []string) string {
	s := ""
	for _, l := range lines {
		s += l + "\n"
	}
	return s
}
