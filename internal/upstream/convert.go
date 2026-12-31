package upstream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

// ConvertThinkingEffort 保留上游支持的完整档位。不同套餐/模型开放的档位不同
// （免费号常见 standard / extended，Pro/Codex 还可能支持 low / medium / high /
// xhigh / max / ultra），这里只把别名归一化，其余非空值原样透传。
func ConvertThinkingEffort(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "", "auto", "default":
		return ""
	case "extra-high", "extra_high":
		return "xhigh"
	default:
		return value
	}
}

func (u *OpenAIBackendAPI) convertMessage(ctx context.Context, message map[string]any) (map[string]any, error) {
	role, _ := message["role"].(string)
	if role == "" {
		role = "user"
	}
	parts := []any{}
	attachments := []map[string]any{}
	switch content := message["content"].(type) {
	case string:
		parts = append(parts, content)
	case []any:
		text := strings.Builder{}
		for _, raw := range content {
			item, _ := raw.(map[string]any)
			if item["type"] == "text" || item["type"] == "input_text" {
				text.WriteString(fmt.Sprint(item["text"]))
			}
			if item["type"] == "image" {
				data, ok := item["data"].([]byte)
				if !ok {
					return nil, errors.New("image data must be bytes")
				}
				width, height, mimeType, err := imageMetadata(data)
				if err != nil {
					return nil, err
				}
				name, _ := item["name"].(string)
				if name == "" {
					name = "image.png"
				}
				uploaded, err := u.Upload(ctx, data, width, height, mimeType, name)
				if err != nil {
					return nil, err
				}
				fileID := fmt.Sprint(uploaded["file_id"])
				parts = append(parts, map[string]any{"content_type": "image_asset_pointer", "asset_pointer": "sediment://" + fileID, "width": width, "height": height, "size_bytes": len(data)})
				attachment := map[string]any{"id": fileID, "name": name, "size": len(data), "width": width, "height": height, "mime_type": mimeType, "source": "local"}
				if libraryID, ok := uploaded["library_file_id"].(string); ok && libraryID != "" {
					attachment["library_file_id"] = libraryID
				}
				attachments = append(attachments, attachment)
			}
		}
		if text.Len() > 0 {
			parts = append(parts, text.String())
		}
	default:
		return nil, errors.New("only string or list message content is supported")
	}
	contentType := "text"
	if len(attachments) > 0 {
		contentType = "multimodal_text"
	}
	messageID := uuid.NewString()
	metadata := map[string]any{}
	if role == "user" {
		metadata["automation_creation_attribution"] = map[string]any{"origin": "conversation", "flow_id": messageID}
	}
	if len(attachments) > 0 {
		metadata["attachments"] = attachments
	}
	if settings, ok := message["image_generation_settings"]; ok && settings != nil {
		metadata["image_generation_settings"] = settings
	}
	return map[string]any{"id": messageID, "author": map[string]any{"role": role, "name": nil, "metadata": map[string]any{}}, "create_time": float64(time.Now().UnixNano()) / 1e9, "update_time": nil, "content": map[string]any{"content_type": contentType, "parts": parts}, "metadata": metadata, "channel": nil, "recipient": "all", "status": "finished_successfully", "end_turn": nil, "weight": 1}, nil
}

func readConversationSSE(reader io.Reader, delta func(string) error) (string, error) {
	return readConversationSSEWithTextRequirement(reader, delta, true)
}

func readConversationSSEWithTextRequirement(reader io.Reader, delta func(string) error, requireText bool, createdCallbacks ...func(string) error) (string, error) {
	conversationID, _, err := readConversationSSEWithMessage(reader, delta, requireText, createdCallbacks...)
	return conversationID, err
}

// readConversationSSEWithMessage also returns the assistant message id seen on
// the stream, so callers that need to address that message afterwards (speech
// synthesis) can skip a second round trip to fetch the conversation.
func readConversationSSEWithMessage(reader io.Reader, delta func(string) error, requireText bool, createdCallbacks ...func(string) error) (string, string, error) {
	return readConversationSSEWithMessageEvents(reader, delta, requireText, nil, createdCallbacks...)
}

func readConversationSSEWithMessageEvents(reader io.Reader, delta func(string) error, requireText bool, eventCallback func(map[string]any), createdCallbacks ...func(string) error) (string, string, error) {
	var captureFile *os.File
	if captureDir := strings.TrimSpace(os.Getenv("CHATGPT2API_UPSTREAM_SSE_CAPTURE_DIR")); captureDir != "" {
		if err := os.MkdirAll(captureDir, 0o700); err == nil {
			name := fmt.Sprintf("upstream-sse-%d-%s.sse", time.Now().UnixNano(), uuid.NewString())
			if file, err := os.OpenFile(filepath.Join(captureDir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err == nil {
				captureFile = file
				reader = io.TeeReader(reader, file)
			}
		}
	}
	if captureFile != nil {
		defer captureFile.Close()
	}
	var created func(string) error
	if len(createdCallbacks) > 0 {
		created = createdCallbacks[0]
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
	conversationID, current, messageID := "", "", ""
	eventCounts := map[string]int{}
	channels := map[string]bool{}
	upstreamError := ""
	started, createdSent := false, false
	ignoreConversationPatches := false
	pendingDirectAppend := ""
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		value := strings.TrimPrefix(line, "data: ")
		if value == "[DONE]" {
			break
		}
		var event map[string]any
		if json.Unmarshal([]byte(value), &event) != nil {
			eventCounts["invalid_json"]++
			continue
		}
		if eventCallback != nil {
			eventCallback(event)
		}
		eventType, _ := event["type"].(string)
		if eventType == "" {
			eventType = "event"
			if event["v"] != nil {
				eventType = "delta"
			}
		}
		eventCounts[eventType]++
		if value := event["error"]; value != nil {
			upstreamError = fmt.Sprint(value)
		} else if value := event["error_code"]; value != nil {
			upstreamError = fmt.Sprint(value)
		}
		// ChatGPT can send a text append and immediately repeat that same append
		// inside a larger metadata patch. The latter is a state mirror, not new
		// assistant text. Apply the matching content operation only once.
		mirrorAppend := pendingDirectAppend
		if id, ok := event["conversation_id"].(string); ok {
			conversationID = id
		}
		if nested, ok := event["v"].(map[string]any); ok {
			if id, ok := nested["conversation_id"].(string); ok {
				conversationID = id
			}
		}
		if !createdSent && conversationID != "" {
			createdSent = true
			if created != nil {
				if err := created(conversationID); err != nil {
					return conversationID, messageID, err
				}
			}
		}
		text := current
		if started && visuallyHiddenAssistantFinal(event) {
			// The web client sometimes emits a hidden rebuilt final message after
			// the visible answer. Subsequent events can be content patches for that
			// hidden message and often omit the message metadata that identifies it.
			// Once this marker appears, never treat anonymous patches as visible text.
			ignoreConversationPatches = true
			continue
		}
		message := assistantMessage(event)
		if message != nil {
			channels[fmt.Sprint(message["channel"])] = true
			id, _ := message["id"].(string)
			status, _ := message["status"].(string)
			if !started && (message["end_turn"] == true || strings.HasPrefix(status, "finished")) {
				continue
			}
			if messageID != "" && id != "" && id != messageID {
				continue
			}
			started = true
			if messageID == "" {
				messageID = id
			}
			if value := messageText(message); value != "" {
				text = value
			}
		} else if started && !ignoreConversationPatches {
			if mirrorAppend != "" {
				var skipped bool
				text, skipped = applyConversationTextPatchSkippingMirroredAppend(event, current, mirrorAppend)
				if skipped {
					// Keep the mirror armed: the same append can appear in more
					// than one consecutive metadata patch.
					pendingDirectAppend = mirrorAppend
				} else if value, ok := conversationTextAppend(event); ok {
					pendingDirectAppend = value
				}
			} else {
				text = applyConversationTextPatch(event, current)
				if value, ok := conversationTextAppend(event); ok {
					pendingDirectAppend = value
				}
			}
		} else {
			continue
		}
		if text == current {
			continue
		}
		next := conversationSnapshotDelta(current, text)
		current = text
		if next != "" && delta != nil {
			if err := delta(next); err != nil {
				return conversationID, messageID, err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return conversationID, messageID, err
	}
	if current == "" && upstreamError != "" {
		return conversationID, messageID, fmt.Errorf("ChatGPT SSE upstream error: conversation_id=%s, events=%v, upstream_error=%s", defaultConversationID(conversationID), eventCounts, upstreamError)
	}
	if current == "" && requireText {
		return conversationID, messageID, fmt.Errorf("ChatGPT SSE completed without assistant text: conversation_id=%s, events=%v, assistant_channels=%v, upstream_error=%s", defaultConversationID(conversationID), eventCounts, channels, defaultUpstreamError(upstreamError))
	}
	return conversationID, messageID, nil
}

func visuallyHiddenAssistantFinal(event map[string]any) bool {
	candidates := []map[string]any{event}
	if value, ok := event["v"].(map[string]any); ok {
		candidates = append(candidates, value)
	}
	for _, candidate := range candidates {
		message, _ := candidate["message"].(map[string]any)
		author, _ := message["author"].(map[string]any)
		metadata, _ := message["metadata"].(map[string]any)
		recipient, _ := message["recipient"].(string)
		channel, _ := message["channel"].(string)
		status, _ := message["status"].(string)
		finished := strings.HasPrefix(status, "finished") || status == "completed" || message["end_turn"] == true
		if author["role"] == "assistant" && finished && metadata["is_visually_hidden_from_conversation"] == true &&
			(recipient == "" || recipient == "all") && (channel == "" || channel == "final") {
			return true
		}
	}
	return false
}

func conversationTextAppend(event map[string]any) (string, bool) {
	if event["p"] == nil && event["o"] == nil {
		if value, ok := event["v"].(string); ok {
			return value, true
		}
	}
	if event["p"] == "/message/content/parts/0" && event["o"] == "append" {
		value, _ := event["v"].(string)
		return value, true
	}
	operations, _ := event["v"].([]any)
	for index := len(operations) - 1; index >= 0; index-- {
		operation, _ := operations[index].(map[string]any)
		if operation["p"] == "/message/content/parts/0" && operation["o"] == "append" {
			value, _ := operation["v"].(string)
			return value, true
		}
	}
	return "", false
}

func applyConversationTextPatchSkippingMirroredAppend(event map[string]any, current, mirrored string) (string, bool) {
	original := current
	if event["p"] == nil && event["o"] == nil {
		if value, ok := event["v"].(string); ok && value == mirrored {
			return current, true
		}
	}
	if event["p"] == "/message/content/parts/0" && event["o"] == "append" {
		return applyConversationTextPatch(event, current), false
	}
	operations, ok := event["v"].([]any)
	if !ok {
		return applyConversationTextPatch(event, current), false
	}
	skipped := false
	for _, raw := range operations {
		operation, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if !skipped && operation["p"] == "/message/content/parts/0" && operation["o"] == "append" {
			if value, ok := operation["v"].(string); ok && value == mirrored {
				skipped = true
				continue
			}
		}
		current = applyConversationTextPatch(operation, current)
	}
	if !skipped {
		return applyConversationTextPatch(event, original), false
	}
	return current, true
}

// conversationSnapshotDelta converts the upstream's mixed append/snapshot
// stream into append-only deltas. ChatGPT can resend a rebuilt answer with the
// same message id after a tool or channel transition. Appending that snapshot
// produces a second copy of the whole answer in clients that cannot replace
// already-rendered text, so a substantial non-prefix rewrite is state-only.
func conversationSnapshotDelta(current, next string) string {
	if current == "" {
		return next
	}
	if strings.HasPrefix(next, current) {
		return strings.TrimPrefix(next, current)
	}
	if index := strings.Index(next, current); index >= 0 {
		return next[index+len(current):]
	}
	// A rebuilt snapshot can contain an already-rendered heading or paragraph
	// after a new preface. Use the longest complete line shared with the old
	// snapshot as an anchor and emit only what follows it. This keeps the new
	// body while avoiding a second copy of the heading and opening paragraphs.
	if delta := snapshotLineContinuation(current, next); delta != "" {
		return delta
	}
	// A substantial rewrite cannot be represented safely as an append-only
	// delta. Keep it as state and wait for a later snapshot that extends it.
	return ""
}

func snapshotLineContinuation(current, next string) string {
	bestLength, bestEnd := 0, 0
	currentLines := strings.Split(current, "\n")
	nextLines := strings.Split(next, "\n")
	nextOffset := 0
	for _, candidate := range nextLines {
		for _, line := range currentLines {
			line = strings.TrimSpace(line)
			if len(line) < 18 || !utf8.ValidString(line) || len(candidate) < 18 {
				continue
			}
			if index := strings.LastIndex(candidate, line); index >= 0 {
				if len(line) >= bestLength {
					bestLength = len(line)
					bestEnd = nextOffset + index + len(line)
				}
				continue
			}
			prefix := 0
			for prefix < len(line) && prefix < len(candidate) && line[prefix] == candidate[prefix] {
				prefix++
			}
			suffix := 0
			for suffix < len(line)-prefix && suffix < len(candidate)-prefix &&
				line[len(line)-1-suffix] == candidate[len(candidate)-1-suffix] {
				suffix++
			}
			matched := prefix + suffix
			if matched < 18 || matched*2 < len(line) || matched < bestLength {
				continue
			}
			bestLength = matched
			bestEnd = nextOffset + len(candidate)
		}
		nextOffset += len(candidate) + 1
	}
	if bestLength < 18 || bestEnd >= len(next) {
		return ""
	}
	return next[bestEnd:]
}

func imageMetadata(data []byte) (int, int, string, error) {
	metadata, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, "", err
	}
	if format == "jpg" {
		format = "jpeg"
	}
	return metadata.Width, metadata.Height, "image/" + format, nil
}

func defaultConversationID(value string) string {
	if value == "" {
		return "unknown"
	}
	return value
}

func defaultUpstreamError(value string) string {
	if value == "" {
		return "none"
	}
	return value
}

func assistantMessage(event map[string]any) map[string]any {
	candidates := []map[string]any{event}
	if value, ok := event["v"].(map[string]any); ok {
		candidates = append(candidates, value)
	}
	for _, candidate := range candidates {
		message, _ := candidate["message"].(map[string]any)
		author, _ := message["author"].(map[string]any)
		metadata, _ := message["metadata"].(map[string]any)
		recipient, _ := message["recipient"].(string)
		channel, _ := message["channel"].(string)
		// The web client can send a second, visually hidden final snapshot after
		// the visible answer. It often starts in the middle of the answer; treating
		// it as another delta creates large repeated sections downstream.
		if author["role"] == "assistant" && metadata["is_visually_hidden_from_conversation"] != true && (recipient == "" || recipient == "all") && (channel == "" || channel == "final") {
			return message
		}
	}
	return nil
}

func messageText(message map[string]any) string {
	content, _ := message["content"].(map[string]any)
	parts, _ := content["parts"].([]any)
	result := strings.Builder{}
	for _, part := range parts {
		if text, ok := part.(string); ok {
			result.WriteString(text)
		}
	}
	if result.Len() == 0 {
		if text, ok := content["text"].(string); ok {
			result.WriteString(text)
		}
	}
	return result.String()
}

func applyConversationTextPatch(event map[string]any, current string) string {
	if event["p"] == "/message/content/parts/0" {
		value, _ := event["v"].(string)
		switch event["o"] {
		case "append":
			return current + value
		case "replace":
			return value
		}
		return current
	}
	if value, ok := event["v"].(string); ok && event["p"] == nil && event["o"] == nil {
		return current + value
	}
	if values, ok := event["v"].([]any); ok {
		for _, raw := range values {
			if operation, ok := raw.(map[string]any); ok {
				current = applyConversationTextPatch(operation, current)
			}
		}
	}
	return current
}
