package acp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"remote-agent/internal/harness"
	"remote-agent/internal/harness/replaytest"
	"remote-agent/internal/images"
	"remote-agent/internal/model"
)

func TestImages(t *testing.T) {
	var b bytes.Buffer
	png.Encode(&b, image.NewGray(image.Rect(0, 0, 7, 3)))
	path := filepath.Join(t.TempDir(), "a.png")
	os.WriteFile(path, b.Bytes(), 0o644)
	in := harness.Input{Text: "look", Images: []harness.Image{{Path: path, MimeType: "image/png"}}}

	r := &runtime{images: images.New(t.TempDir()), tools: map[string]*model.Item{}}
	// An agent without image prompts gets the paths in the text.
	blocks, err := r.promptBlocks(in)
	if err != nil || len(blocks) != 1 || !strings.HasSuffix(blocks[0]["text"].(string), "look\n\nAttached images (open them from disk):\n- "+path) {
		t.Errorf("blocks = %v, %v", blocks, err)
	}
	r.imagePrompts = true
	blocks, err = r.promptBlocks(in)
	if err != nil || len(blocks) != 2 || blocks[0]["type"] != "image" || blocks[0]["mimeType"] != "image/png" || blocks[1]["text"] != "look" {
		t.Errorf("blocks = %v, %v", blocks, err)
	}

	data := base64.StdEncoding.EncodeToString(b.Bytes())
	it := r.toolItem(update{ToolCallID: "t1", Content: []byte(`[{"type":"content","content":{"type":"image","data":"` + data + `","mimeType":"image/png"}},
		{"type":"content","content":{"type":"text","text":"Screenshot taken"}}]`)})
	if it.Tool.Output != "Screenshot taken" || len(it.Images) != 1 || it.Images[0].Width != 7 {
		t.Errorf("tool item = %+v, %+v", it, it.Tool)
	}
}

// Cursor's read of a picture gives the model the image but its tool call
// only the file's path, so the adapter keeps the file for the transcript.
func TestCursorReadImage(t *testing.T) {
	var b bytes.Buffer
	png.Encode(&b, image.NewGray(image.Rect(0, 0, 64, 32)))
	_, rt, _ := openReplay(t, "cursor", "testdata/cursor-read-image.ndjson", "acp-rec/ws5", func(o *harness.OpenOptions) {
		o.Images = images.New(t.TempDir())
		os.WriteFile(filepath.Join(o.Cwd, "pic.png"), b.Bytes(), 0o644)
		os.WriteFile(filepath.Join(o.Cwd, "notes.txt"), []byte("not a picture"), 0o644)
	})
	turn := replaytest.RunTurn(t, rt, "Read the image file pic.png.", allowOnce)
	tools := turn.ItemsOf(model.ItemToolCall)
	if len(tools) != 1 || tools[0].Tool.Kind != model.ToolRead || tools[0].Tool.Title != "Read pic.png" {
		t.Fatalf("tools = %+v", tools)
	}
	if imgs := tools[0].Images; len(imgs) != 1 || imgs[0].Width != 64 || imgs[0].Height != 32 {
		t.Errorf("images = %+v", imgs)
	}
	replaytest.CloseClean(t, rt)

	// A read of anything else, or one still running, shows no picture.
	r := &runtime{images: images.New(t.TempDir()), tools: map[string]*model.Item{}, cwd: t.TempDir()}
	os.WriteFile(filepath.Join(r.cwd, "notes.png"), []byte("text, named as a picture"), 0o644)
	for _, u := range []string{
		`{"toolCallId":"a","kind":"read","status":"completed","rawInput":{"path":"notes.png"}}`,
		`{"toolCallId":"b","kind":"read","status":"in_progress","rawInput":{"path":"/nowhere/pic.png"}}`,
		`{"toolCallId":"c","kind":"edit","status":"completed","rawInput":{"path":"/nowhere/pic.png"}}`,
	} {
		var up update
		if err := json.Unmarshal([]byte(u), &up); err != nil {
			t.Fatal(err)
		}
		if it := r.toolItem(up); len(it.Images) != 0 {
			t.Errorf("%s: images %+v", up.ToolCallID, it.Images)
		}
	}
}
