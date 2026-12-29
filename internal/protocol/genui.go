package protocol

import (
	"encoding/json"
	"fmt"
	"html"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// GenUISanitizer removes the private ChatGPT web controls that can be present
// in assistant text. It keeps ordinary text available as soon as it arrives
// and only holds an incomplete control sequence.
type GenUISanitizer struct {
	buf             string
	dilDepth        int
	inFence         bool
	inCode          bool
	pendingSpace    string
	expansionBudget int
	expansionBlocks int
}

const genUIMaxHold = 8000
const genUIMaxExpansion = 128_000
const genUIMaxExpandedLists = 16

var (
	genUIAttributePattern       = regexp.MustCompile(`([A-Za-z_:][-\w:.]*)\s*=\s*["']([^"']*)["']`)
	genUIAttributePrefixPattern = regexp.MustCompile(`(?i)^\s*(?:query|aspectratio|maxwidth|maxheight|on(?:click|change|submit)|value|label|name)\s*=.*$`)
	genUIAttributeLinePattern   = regexp.MustCompile(`(?i)^\s*(?:query|aspectratio|maxwidth|maxheight|on(?:click|change|submit)|value|label|name)\s*=.*(?:/>|\})\s*$`)
	genUIEntityTypes            = map[string]bool{
		"people": true, "company": true, "stock": true, "software": true,
		"database": true, "book": true, "product": true, "brand": true,
		"journal": true, "organization": true, "academic_paper": true,
		"academic_field": true, "disease": true, "medication": true,
		"drug": true, "medicine": true, "mobile_phone": true, "dataset": true,
		"vehicle": true, "machine_learning_model": true, "ai_model": true,
		"paper": true, "historical_event": true, "food": true, "city": true,
		"exam": true, "athlete": true, "article": true,
		"mathematical_object": true, "math_conjecture": true,
		"topological_space": true, "point_of_interest": true,
		"medical_device": true, "clinical_study": true, "bacteria": true,
		"virus": true, "sports_event": true, "place": true, "movie": true,
		"game": true, "person": true, "location": true, "event": true,
		"object": true, "technology": true, "app": true, "film": true,
		"tv_show": true, "known_celebrity": true, "mathematician": true,
		"knot": true, "computer_vision_model": true, "other": true,
	}
	genUITags = map[string]bool{}
)

func init() {
	for _, name := range strings.Fields(`box row column grid stack card section list text title badge icon divider spacer progress markdown button checkbox radio textarea input slider select option link image img asyncimage cite elicitation elicitationsgroup followup command table table-row table-cell math equation formula latex chart callout pressable caption figcaption figure form field label note legend footnote hint tip`) {
		genUITags[name] = true
	}
}

func NewGenUISanitizer() *GenUISanitizer {
	return &GenUISanitizer{expansionBudget: genUIMaxExpansion}
}

func (s *GenUISanitizer) Feed(chunk string) string {
	s.buf += chunk
	return s.drain(false)
}

func (s *GenUISanitizer) Flush() string {
	result := s.drain(true)
	s.buf = ""
	s.dilDepth = 0
	s.inFence, s.inCode = false, false
	s.pendingSpace = ""
	s.expansionBudget = genUIMaxExpansion
	s.expansionBlocks = 0
	return result
}

func (s *GenUISanitizer) drain(eof bool) string {
	var out strings.Builder
	for len(s.buf) > 0 {
		lineEnd := strings.IndexByte(s.buf, '\n')
		line := s.buf
		if lineEnd >= 0 {
			line = s.buf[:lineEnd]
		}
		if !eof && lineEnd < 0 && !s.inFence && !s.inCode && genUIAttributePrefixPattern.MatchString(line) {
			break
		}
		if !s.inFence && !s.inCode && (lineEnd >= 0 || eof) && genUIAttributeLinePattern.MatchString(line) && strings.ContainsAny(line, "=/>}") {
			if lineEnd >= 0 {
				s.buf = s.buf[lineEnd+1:]
			} else {
				s.buf = ""
			}
			continue
		}
		if s.pendingSpace != "" && !strings.HasPrefix(s.buf, "\ue200") {
			if hasPunctuationPrefix(s.buf) {
				s.pendingSpace = ""
			} else {
				out.WriteString(s.pendingSpace)
				s.pendingSpace = ""
			}
		}
		if s.inFence || s.inCode {
			marker := "`"
			if s.inFence {
				marker = "```"
			}
			if index := strings.Index(s.buf, marker); index >= 0 {
				run := 1
				for index+run < len(s.buf) && s.buf[index+run] == '`' {
					run++
				}
				out.WriteString(s.buf[:index+run])
				s.buf = s.buf[index+run:]
				if s.inFence || run < 3 {
					s.inFence, s.inCode = false, false
				} else {
					// A triple-backtick fence can follow an unclosed inline
					// code span in malformed output. Preserve it and enter fence
					// mode so tags inside the fenced block stay literal.
					s.inFence, s.inCode = true, false
				}
				continue
			}
			keep := len(marker) - 1
			if eof {
				keep = 0
			}
			if len(s.buf) > keep {
				out.WriteString(s.buf[:len(s.buf)-keep])
				s.buf = s.buf[len(s.buf)-keep:]
			}
			break
		}
		// Process markup in source order. Searching for PUA, tags, directives,
		// and code fences in separate passes can jump over an earlier token
		// (for example a `{#each ...}` before a later `<button>`), leaking the
		// directive as plain output. PUA keeps its own whitespace handling.
		nextIndex, nextMarker := len(s.buf), ""
		for _, marker := range []string{"\ue200", "`", "<", "{"} {
			if index := strings.Index(s.buf, marker); index >= 0 && index < nextIndex {
				nextIndex, nextMarker = index, marker
			}
		}
		if nextIndex > 0 && nextIndex < len(s.buf) && nextMarker != "\ue200" {
			out.WriteString(s.buf[:nextIndex])
			s.buf = s.buf[nextIndex:]
			continue
		}
		if strings.HasPrefix(s.buf, "`") {
			run := 1
			for run < len(s.buf) && s.buf[run] == '`' {
				run++
			}
			if run == len(s.buf) && !eof {
				break
			}
			out.WriteString(s.buf[:run])
			s.buf = s.buf[run:]
			if run >= 3 {
				s.inFence = true
			} else if run == 1 {
				s.inCode = true
			}
			continue
		}

		if index := strings.Index(s.buf, "\ue200"); index >= 0 && (index == 0 || nextMarker == "\ue200") {
			if index > 0 {
				prefix := s.buf[:index]
				trimmed := strings.TrimRightFunc(prefix, unicode.IsSpace)
				out.WriteString(trimmed)
				s.pendingSpace += prefix[len(trimmed):]
				s.buf = s.buf[index:]
			}
			payloadStart := len("\ue200")
			end := strings.Index(s.buf[payloadStart:], "\ue201")
			if end < 0 {
				if eof {
					s.buf = ""
				} else {
					break
				}
				continue
			}
			end += payloadStart
			label := genUIPayloadText(s.buf[payloadStart:end])
			remainder := s.buf[end+len("\ue201"):]
			if label == "" && len(remainder) == 0 && !eof {
				break
			} else if label == "" && hasPunctuationPrefix(remainder) {
				s.pendingSpace = ""
			} else {
				out.WriteString(s.pendingSpace)
				s.pendingSpace = ""
			}
			out.WriteString(label)
			s.buf = remainder
			continue
		}

		if strings.HasPrefix(s.buf, "<") {
			end, name, closeTag, dil, complete := genUITagEnd(s.buf)
			if dil && !complete {
				if newline := strings.IndexByte(s.buf, '\n'); newline >= 0 {
					// Broken component attributes are often followed by the
					// actual answer on the next line. Drop only the malformed
					// frontend line and resume with that answer.
					s.buf = s.buf[newline+1:]
					continue
				}
				if eof || len(s.buf) > genUIMaxHold {
					// Match the Python sanitizer's fail-open behavior for an
					// incomplete tag. A dangling comparison such as <Ce^{... is
					// ordinary prose/math and must survive the final flush.
					out.WriteString(s.buf)
					s.buf = ""
				} else {
					break
				}
				continue
			}
			if dil && complete {
				raw := s.buf[:end]
				if closeTag {
					if s.dilDepth > 0 {
						s.dilDepth--
					}
				} else if !strings.HasSuffix(strings.TrimSpace(raw), "/>") {
					s.dilDepth++
				}
				out.WriteString(genUITagText(raw, name))
				s.buf = s.buf[end:]
				continue
			}
			// A normal less-than sign, including one in LaTeX, is text.
			out.WriteByte(s.buf[0])
			s.buf = s.buf[1:]
			continue
		}

		if strings.HasPrefix(s.buf, "{") {
			end, directive, complete := genUIDirectiveEnd(s.buf)
			if directive && !complete {
				if eof || len(s.buf) > genUIMaxHold {
					s.buf = ""
				} else {
					break
				}
				continue
			}
			if directive && complete {
				raw := s.buf[:end]
				body := strings.TrimSpace(raw[1 : len(raw)-1])
				if strings.HasPrefix(strings.ToLower(body), "#each") {
					if items, alias, indexAlias, ok := parseLiteralEach(raw); ok {
						blockEnd := eachBlockEnd(s.buf, end)
						if blockEnd > 0 && !genUIListWidgetPattern.MatchString(s.buf[end:blockEnd]) {
							blockEnd = -1
						}
						if blockEnd == 0 && len(s.buf) <= genUIMaxHold && !eof {
							break
						}
						if blockEnd > 0 {
							bodyText := s.buf[end:blockEnd]
							if s.expansionBlocks < genUIMaxExpandedLists {
								if expanded, ok := expandLiteralEach(bodyText, items, alias, indexAlias, s.expansionBudget); ok {
									s.expansionBudget -= len(expanded)
									s.expansionBlocks++
									s.buf = expanded + s.buf[blockEnd:]
									continue
								}
							}
							blockEnd = -1
						}
					}
				}
				if strings.HasPrefix(body, "#") {
					s.dilDepth++
				} else if strings.HasPrefix(body, "/") && s.dilDepth > 0 {
					s.dilDepth--
				}
				s.buf = s.buf[end:]
				continue
			}
			if s.dilDepth > 0 {
				if end := strings.IndexByte(s.buf, '}'); end >= 0 {
					value := strings.TrimSpace(s.buf[1:end])
					if likelyGenUIExpression(value) {
						s.buf = s.buf[end+1:]
						continue
					}
				} else if !eof && len(s.buf) < genUIMaxHold && !strings.ContainsRune(s.buf, '\n') {
					break
				}
			}
			if !eof && s.buf == "{" {
				break
			}
			if end := strings.IndexByte(s.buf, '}'); end > 0 && !strings.ContainsRune(s.buf[:end], '\n') && genUIInlineExpression(s.buf[1:end]) {
				s.buf = s.buf[end+1:]
				continue
			}
			out.WriteByte(s.buf[0])
			s.buf = s.buf[1:]
			continue
		}

		// Bare entity payloads occasionally arrive after the PUA wrapper was
		// stripped by the upstream. Replace only the narrow known signature.
		if strings.HasPrefix(s.buf, "[") {
			if s.buf == "[" && !eof {
				break
			}
			if replacement, end, matched := bareEntityText(s.buf, eof); matched {
				if end == 0 {
					break
				}
				out.WriteString(replacement)
				s.buf = s.buf[end:]
				continue
			}
		}
		if !eof {
			trimmed := strings.TrimRightFunc(s.buf, unicode.IsSpace)
			if len(trimmed) < len(s.buf) {
				if trimmed == "" {
					break
				}
				out.WriteString(trimmed)
				s.buf = s.buf[len(trimmed):]
				break
			}
		}
		out.WriteByte(s.buf[0])
		s.buf = s.buf[1:]
	}
	return out.String()
}

func genUIPayloadText(raw string) string {
	parts := strings.Split(raw, "\ue202")
	if len(parts) == 0 {
		return ""
	}
	kind := strings.ToLower(strings.TrimSpace(parts[0]))
	data := parts[1:]
	switch kind {
	case "entity":
		var value []any
		payload := strings.Join(data, "\ue202")
		if json.Unmarshal([]byte(payload), &value) == nil && len(value) > 1 {
			if label, ok := value[1].(string); ok {
				return strings.TrimSpace(label)
			}
		}
		return strings.TrimSpace(payload)
	case "url":
		label, link := "", ""
		if len(data) > 0 {
			label = strings.TrimSpace(data[0])
		}
		if len(data) > 1 {
			link = strings.TrimSpace(data[1])
		}
		if label != "" && (strings.HasPrefix(link, "http://") || strings.HasPrefix(link, "https://")) {
			return label + " (" + link + ")"
		}
		return label
	case "cite":
		for _, item := range data {
			item = strings.TrimSpace(item)
			lower := strings.ToLower(item)
			if item != "" && !strings.HasPrefix(lower, "turn") && !strings.HasPrefix(lower, "source") {
				return item
			}
		}
	case "genui":
		var value map[string]any
		if json.Unmarshal([]byte(strings.Join(data, "\ue202")), &value) == nil {
			if widget, ok := value["math_block_widget_always_prefetch_v2"].(map[string]any); ok {
				if content, ok := widget["content"].(string); ok && strings.TrimSpace(content) != "" {
					return "$$\n" + strings.TrimSpace(content) + "\n$$"
				}
			}
		}
	}
	return ""
}

func genUITagEnd(text string) (end int, name string, closeTag, dil, complete bool) {
	if text == "<" || text == "</" {
		return 0, "", false, true, false
	}
	if len(text) < 2 || text[0] != '<' {
		return 0, "", false, false, false
	}
	position := 1
	if text[position] == '/' {
		closeTag = true
		position++
	}
	start := position
	for position < len(text) && ((text[position] >= 'a' && text[position] <= 'z') || (text[position] >= 'A' && text[position] <= 'Z') || (text[position] >= '0' && text[position] <= '9') || strings.ContainsRune("-_.:", rune(text[position]))) {
		position++
	}
	if position == start {
		return 0, "", false, false, false
	}
	rawName := text[start:position]
	name = strings.ToLower(rawName)
	dil = genUITags[name] || strings.Contains(rawName, "-") || (len(rawName) > 1 && rawName[0] >= 'A' && rawName[0] <= 'Z' && rawName != strings.ToUpper(rawName)) || genUIMixedCaseName(rawName)
	if !dil {
		for tag := range genUITags {
			if strings.HasPrefix(tag, name) {
				return 0, name, closeTag, true, false
			}
		}
		return 0, name, closeTag, false, false
	}
	quote := byte(0)
	depth := 0
	for index := position; index < len(text); index++ {
		ch := text[index]
		if quote != 0 {
			if ch == '\\' {
				index++
			} else if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
		} else if ch == '\n' && depth == 0 {
			// A known component with a broken attribute list is still
			// frontend markup. Mark it as DIL so the caller drops it instead
			// of exposing the remainder of the JavaScript expression.
			return 0, name, closeTag, dil, false
		} else if ch == '{' || ch == '(' || ch == '[' {
			depth++
		} else if ch == '}' || ch == ')' || ch == ']' {
			if depth > 0 {
				depth--
			}
		} else if ch == '>' && depth == 0 {
			return index + 1, name, closeTag, true, true
		}
	}
	if strings.HasPrefix("box row column grid stack card section list text title badge icon divider spacer progress markdown button checkbox radio textarea input slider select option link image img asyncimage cite elicitation elicitationsgroup followup command table table-row table-cell math equation formula latex chart callout pressable caption figcaption figure form field label note legend footnote hint tip", name) {
		return 0, name, closeTag, true, false
	}
	return 0, name, closeTag, true, false
}

func genUIMixedCaseName(name string) bool {
	if len(name) < 3 {
		return false
	}
	for index := 1; index < len(name); index++ {
		if name[index] >= 'A' && name[index] <= 'Z' {
			return true
		}
	}
	return false
}

func genUITagText(raw, name string) string {
	if strings.HasPrefix(raw, "</") {
		if name == "caption" {
			return "*\n\n"
		}
		return ""
	}
	attributes := map[string]string{}
	for _, match := range genUIAttributePattern.FindAllStringSubmatch(raw, -1) {
		attributes[strings.ToLower(match[1])] = html.UnescapeString(match[2])
	}
	if name == "caption" {
		return "\n\n*"
	}
	if name == "cite" || name == "citation" || name == "source" || name == "sources" {
		return ""
	}
	keys := []string{"message", "title"}
	if strings.HasSuffix(strings.TrimSpace(raw), "/>") {
		keys = []string{"label", "caption", "alt", "value", "content", "message", "title", "text"}
	}
	for _, key := range keys {
		if value := strings.TrimSpace(attributes[key]); value != "" {
			if (name == "math" || name == "equation" || name == "formula" || name == "latex") && (key == "value" || key == "content") {
				return "$$\n" + strings.ReplaceAll(value, "\\\\", "\\") + "\n$$"
			}
			return value
		}
	}
	return ""
}

func genUIDirectiveEnd(text string) (end int, directive, complete bool) {
	if len(text) < 2 || text[0] != '{' || !strings.ContainsRune("@#/:", rune(text[1])) {
		return 0, false, false
	}
	if !genUIDirectivePrefix(text) {
		return 0, false, false
	}
	quote := byte(0)
	depth := 1
	for index := 1; index < len(text); index++ {
		ch := text[index]
		if quote != 0 {
			if ch == '\\' {
				index++
			} else if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
		} else if ch == '{' {
			depth++
		} else if ch == '}' {
			depth--
			if depth == 0 {
				return index + 1, true, true
			}
		}
	}
	return 0, true, false
}

var genUIDirectiveNames = []string{"body", "html", "const", "debug", "render", "attach", "spread", "style", "each", "if", "await", "key", "snippet", "else", "then", "catch", "finally"}

func genUIDirectivePrefix(text string) bool {
	if len(text) < 2 {
		return true
	}
	body := strings.TrimSpace(text[1:])
	if len(body) > 0 && strings.ContainsRune("@#/", rune(body[0])) {
		body = strings.TrimSpace(body[1:])
	}
	if len(body) > 0 && body[0] == ':' {
		body = strings.TrimSpace(body[1:])
	}
	if body == "" {
		return true
	}
	for _, name := range genUIDirectiveNames {
		if strings.HasPrefix(name, strings.ToLower(body)) || strings.HasPrefix(strings.ToLower(body), name+" ") || strings.HasPrefix(strings.ToLower(body), name+"}") {
			return true
		}
	}
	return false
}

func likelyGenUIExpression(value string) bool {
	if value == "" {
		return false
	}
	first := value[0]
	return (first >= 'A' && first <= 'Z') || (first >= 'a' && first <= 'z') || first == '_' || first == '$'
}

func bareEntityText(text string, eof bool) (string, int, bool) {
	end := strings.IndexByte(text, ']')
	if end < 0 {
		if !eof && len(text) < 400 && (text == "[" || strings.HasPrefix(text, "[\"")) {
			return "", 0, true
		}
		return "", 0, false
	}
	var value []any
	if json.Unmarshal([]byte(text[:end+1]), &value) != nil || len(value) < 2 {
		return "", 0, false
	}
	typeName, okType := value[0].(string)
	label, okLabel := value[1].(string)
	if !okType || !okLabel || !genUIEntityTypes[strings.ToLower(typeName)] {
		return "", 0, false
	}
	return strings.TrimSpace(label), end + 1, true
}

var literalEachPattern = regexp.MustCompile(`(?s)^\{#each\s+(\[.*\])\s+as\s+([A-Za-z_$][\w$]*)(?:\s*,\s*([A-Za-z_$][\w$]*))?\s*\}$`)
var objectKeyPattern = regexp.MustCompile(`([\[{,]\s*)([A-Za-z_$][\w$]*)\s*:`)
var eachDirectivePattern = regexp.MustCompile(`\{\s*([#/])\s*each\b`)
var eachExpressionPattern = regexp.MustCompile(`\{([^{}\n]*)\}`)
var genUIListWidgetPattern = regexp.MustCompile(`(?i)<(?:pressable|button|row|list-item|li)\b`)
var genUIIndexExpressionPattern = regexp.MustCompile(`(?i)\b(?:i|idx|index)\s*\+\s*1\b`)

func parseLiteralEach(raw string) ([]any, string, string, bool) {
	match := literalEachPattern.FindStringSubmatch(raw)
	if match == nil {
		return nil, "", "", false
	}
	source := objectKeyPattern.ReplaceAllString(match[1], `$1"$2":`)
	var items []any
	if json.Unmarshal([]byte(source), &items) != nil {
		return nil, "", "", false
	}
	return items, match[2], match[3], true
}

func eachBlockEnd(text string, bodyStart int) int {
	depth := 1
	for match := eachDirectivePattern.FindStringSubmatchIndex(text[bodyStart:]); match != nil; {
		start := bodyStart + match[0]
		end, _, complete := genUIDirectiveEnd(text[start:])
		if !complete {
			return 0
		}
		if text[bodyStart+match[2]] == '#' {
			depth++
		} else {
			depth--
		}
		if depth == 0 {
			return start + end
		}
		bodyStart = start + end
		match = eachDirectivePattern.FindStringSubmatchIndex(text[bodyStart:])
	}
	return 0
}

func expandLiteralEach(body string, items []any, alias, indexAlias string, budget int) (string, bool) {
	if budget <= 0 || len(body)*len(items) > budget {
		return "", false
	}
	rows := make([]string, 0, len(items))
	length := 0
	for index, item := range items {
		row := eachExpressionPattern.ReplaceAllStringFunc(body, func(raw string) string {
			match := eachExpressionPattern.FindStringSubmatch(raw)
			if match == nil {
				return raw
			}
			replacement, known := eachExpressionValue(match[1], item, index, alias, indexAlias)
			if !known {
				return raw
			}
			return replacement
		})
		length += len(row) + 1
		if length > budget {
			return "", false
		}
		rows = append(rows, row)
	}
	return strings.Join(rows, "\n"), true
}

func eachExpressionValue(expression string, item any, index int, alias, indexAlias string) (string, bool) {
	value := strings.TrimSpace(expression)
	if indexAlias != "" && (value == indexAlias || value == indexAlias+" + 1") {
		if value == indexAlias+" + 1" {
			return strconv.Itoa(index + 1), true
		}
		return strconv.Itoa(index), true
	}
	if strings.Contains(value, "padStart") && strings.Contains(strings.ReplaceAll(value, " ", ""), "+1") {
		width := 0
		fmt.Sscanf(value[strings.Index(value, "padStart")+len("padStart"):], "(%d", &width)
		result := strconv.Itoa(index + 1)
		if width > 0 && len(result) < width {
			result = strings.Repeat("0", width-len(result)) + result
		}
		return result, true
	}
	if value == alias {
		return fmt.Sprint(item), true
	}
	prefix := alias + "."
	if strings.HasPrefix(value, prefix) {
		current := item
		for _, key := range strings.Split(strings.TrimPrefix(value, prefix), ".") {
			object, ok := current.(map[string]any)
			if !ok {
				return "", true
			}
			var exists bool
			current, exists = object[key]
			if !exists {
				return "", true
			}
		}
		if current == nil {
			return "", true
		}
		return fmt.Sprint(current), true
	}
	return "", false
}

func genUIInlineExpression(expression string) bool {
	value := strings.TrimSpace(expression)
	if value == "" {
		return false
	}
	if genUIIndexExpressionPattern.MatchString(value) {
		return true
	}
	for _, name := range []string{"String(", "Number(", "Boolean(", "Math."} {
		if strings.HasPrefix(value, name) {
			return true
		}
	}
	return false
}

func hasPunctuationPrefix(text string) bool {
	if text == "" {
		return false
	}
	first, _ := utf8.DecodeRuneInString(text)
	return strings.ContainsRune(".,;:!?，。；：！？、", first)
}

func SanitizeText(text string) string {
	sanitizer := NewGenUISanitizer()
	return tidyGenUIBlankLines(sanitizer.Feed(text) + sanitizer.Flush())
}

func tidyGenUIBlankLines(text string) string {
	if !strings.Contains(text, "\n\n\n") {
		return text
	}
	lines := strings.Split(text, "\n")
	filtered := make([]string, 0, len(lines))
	fence, blankRun := false, 0
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fence = !fence
		}
		if !fence && strings.TrimSpace(line) == "" {
			blankRun++
			if blankRun > 1 {
				continue
			}
		} else {
			blankRun = 0
		}
		filtered = append(filtered, line)
	}
	return strings.Join(filtered, "\n")
}
