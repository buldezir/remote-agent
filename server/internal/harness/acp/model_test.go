package acp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"remote-agent/internal/harness/replaytest"
)

func TestSetModel(t *testing.T) {
	opts := `{"id":"model","name":"Model","category":"model","currentValue":"grok","options":[{"value":"grok","name":"Grok"},{"value":"other","name":"Other"}]},{"id":"effort","name":"Effort","category":"thought_level","currentValue":"medium","options":[{"value":"low","name":"Low"},{"value":"medium","name":"Medium"}]}`
	path := filepath.Join(t.TempDir(), "replay.ndjson")
	body := `{"dir":"out","frame":{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}}
{"dir":"in","frame":{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{"promptCapabilities":{"image":false}},"authMethods":[]}}}
{"dir":"out","frame":{"jsonrpc":"2.0","id":2,"method":"session/new","params":{}}}
{"dir":"in","frame":{"jsonrpc":"2.0","id":2,"result":{"sessionId":"s1","configOptions":[` + opts + `]}}}
{"dir":"out","frame":{"jsonrpc":"2.0","id":3,"method":"session/set_config_option","params":{"sessionId":"s1","configId":"model","value":"other"}}}
{"dir":"in","frame":{"jsonrpc":"2.0","id":3,"result":{"configOptions":[` + opts + `]}}}
{"dir":"out","frame":{"jsonrpc":"2.0","id":4,"method":"session/set_config_option","params":{"sessionId":"s1","configId":"effort","value":"low"}}}
{"dir":"in","frame":{"jsonrpc":"2.0","id":4,"result":{"configOptions":[` + opts + `]}}}
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	_, rt, diag := openReplay(t, "cursor", path, "acp-rec/ws")
	defer rt.Close()
	if err := rt.SetModel(context.Background(), "other", "low"); err != nil {
		t.Fatal(err)
	}
	_, sent := replaytest.Diag(t, diag)
	var model, effort map[string]any
	for _, f := range sent {
		if f["method"] != "session/set_config_option" {
			continue
		}
		params, _ := f["params"].(map[string]any)
		switch params["configId"] {
		case "model":
			model = params
		case "effort":
			effort = params
		}
	}
	if model["value"] != "other" || model["sessionId"] != "s1" {
		t.Fatalf("model: %#v", model)
	}
	if effort["value"] != "low" {
		t.Fatalf("effort: %#v", effort)
	}
}
