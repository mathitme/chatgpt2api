package upstream

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadConversationSSEIgnoresCompletedAssistantHistory(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"v":{"message":{"id":"old","author":{"role":"assistant"},"status":"finished_successfully","end_turn":true,"content":{"parts":["old answer"]}}}}` + "\n\n",
		`data: {"v":{"message":{"id":"new","author":{"role":"assistant"},"status":"in_progress","content":{"parts":[""]}}}}` + "\n\n",
		`data: {"p":"/message/content/parts/0","o":"append","v":"new answer"}` + "\n\n",
		"data: [DONE]\n\n",
	}, "")
	var output strings.Builder
	if _, err := readConversationSSE(strings.NewReader(stream), func(value string) error { output.WriteString(value); return nil }); err != nil {
		t.Fatal(err)
	}
	if output.String() != "new answer" {
		t.Fatalf("got %q", output.String())
	}
}

func TestReadConversationSSEIgnoresVisuallyHiddenFinalSnapshot(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"v":{"message":{"id":"visible","author":{"role":"assistant"},"channel":"final","status":"in_progress","content":{"parts":["visible answer"]}}}}` + "\n\n",
		`data: {"v":{"message":{"id":"hidden","author":{"role":"assistant"},"channel":"final","status":"finished_successfully","content":{"parts":["visible answer plus a repeated hidden snapshot"]},"metadata":{"is_visually_hidden_from_conversation":true}}}}` + "\n\n",
		"data: [DONE]\n\n",
	}, "")
	var output strings.Builder
	if _, err := readConversationSSE(strings.NewReader(stream), func(value string) error { output.WriteString(value); return nil }); err != nil {
		t.Fatal(err)
	}
	if output.String() != "visible answer" {
		t.Fatalf("got %q", output.String())
	}
}

func TestReadConversationSSEIgnoresPatchesAfterVisuallyHiddenFinalSnapshot(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"v":{"message":{"id":"visible","author":{"role":"assistant"},"channel":"final","status":"in_progress","content":{"parts":["visible answer"]}}}}` + "\n\n",
		`data: {"v":{"message":{"id":"hidden","author":{"role":"assistant"},"channel":"final","status":"finished_successfully","content":{"parts":["visible answer plus hidden rebuild"]},"metadata":{"is_visually_hidden_from_conversation":true}}}}` + "\n\n",
		`data: {"p":"/message/content/parts/0","o":"append","v":" and a leaked hidden tail"}` + "\n\n",
		"data: [DONE]\n\n",
	}, "")
	var output strings.Builder
	if _, err := readConversationSSE(strings.NewReader(stream), func(value string) error { output.WriteString(value); return nil }); err != nil {
		t.Fatal(err)
	}
	if output.String() != "visible answer" {
		t.Fatalf("got %q", output.String())
	}
}

func TestReadConversationSSEContinuesAfterHiddenInProgressFragment(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"v":{"message":{"id":"visible","author":{"role":"assistant"},"channel":"final","status":"in_progress","content":{"parts":["start"]}}}}` + "\n\n",
		`data: {"v":{"message":{"id":"fragment","author":{"role":"assistant"},"channel":"final","status":"in_progress","content":{"parts":["##"]},"metadata":{"is_visually_hidden_from_conversation":true,"is_message_fragment":true}}}}` + "\n\n",
		`data: {"p":"/message/content/parts/0","o":"append","v":" continued"}` + "\n\n",
		"data: [DONE]\n\n",
	}, "")
	var output strings.Builder
	if _, err := readConversationSSE(strings.NewReader(stream), func(value string) error { output.WriteString(value); return nil }); err != nil {
		t.Fatal(err)
	}
	if got, want := output.String(), "start continued"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestReadConversationSSEDoesNotDoubleApplyMirroredAppend(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"v":{"message":{"id":"m1","author":{"role":"assistant"},"status":"in_progress","content":{"parts":["start"]}}}}` + "\n\n",
		`data: {"p":"/message/content/parts/0","o":"append","v":" middle"}` + "\n\n",
		`data: {"o":"patch","v":[{"p":"/message/update_time","o":"replace","v":1},{"p":"/message/content/parts/0","o":"append","v":" middle"},{"p":"/message/metadata/model_dil_v2/code","o":"replace","v":"state"}]}` + "\n\n",
		`data: {"o":"patch","v":[{"p":"/message/update_time","o":"replace","v":2},{"p":"/message/content/parts/0","o":"append","v":" middle"}]}` + "\n\n",
		`data: {"p":"/message/content/parts/0","o":"append","v":" end"}` + "\n\n",
		`data: {"p":"/message/content/parts/0","o":"append","v":" end"}` + "\n\n",
		"data: [DONE]\n\n",
	}, "")
	var output strings.Builder
	if _, err := readConversationSSE(strings.NewReader(stream), func(value string) error { output.WriteString(value); return nil }); err != nil {
		t.Fatal(err)
	}
	if got, want := output.String(), "start middle end end"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestConversationSnapshotDeltaDoesNotReplayRebuiltAnswer(t *testing.T) {
	current := strings.Repeat("前面已经输出的完整正文，", 12)
	next := current + "后续新增内容。"
	if got := conversationSnapshotDelta(current, next); got != "后续新增内容。" {
		t.Fatalf("append snapshot delta = %q", got)
	}
	if got := conversationSnapshotDelta(current, current[:len(current)-3]+"被重建的结尾"); got != "" {
		t.Fatalf("rewritten snapshot delta = %q", got)
	}
	if got := conversationSnapshotDelta(current, current); got != "" {
		t.Fatalf("duplicate snapshot delta = %q", got)
	}
}

func TestConversationSnapshotDeltaContinuesAfterRepeatedHeading(t *testing.T) {
	current := "# 标题：完整回答\n\n开头已经输出的正文。"
	next := "# 标题：完整 # 标题：完整回答\n\n## 新的章节\n\n后续正文。"
	if got, want := conversationSnapshotDelta(current, next), "\n\n## 新的章节\n\n后续正文。"; got != want {
		t.Fatalf("rebuilt snapshot continuation = %q, want %q", got, want)
	}
}

func TestReadConversationSSECapturesRawStreamWhenConfigured(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CHATGPT2API_UPSTREAM_SSE_CAPTURE_DIR", dir)
	stream := "data: {\"v\":{\"message\":{\"id\":\"m1\",\"author\":{\"role\":\"assistant\"},\"status\":\"in_progress\",\"content\":{\"parts\":[\"captured\"]}}}}\n\n" + "data: [DONE]\n\n"
	if _, err := readConversationSSE(strings.NewReader(stream), nil); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("capture files = %d, want 1", len(files))
	}
	captured, err := os.ReadFile(filepath.Join(dir, files[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	if string(captured) != stream {
		t.Fatalf("captured stream = %q, want %q", captured, stream)
	}
}
