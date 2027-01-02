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
	mathMode        string
	swallowIndent   bool
	pendingSpace    string
	expansionBudget int
	expansionBlocks int
	literalBindings map[string][]any
}

const genUIMaxHold = 8000
const genUIMaxExpansion = 128_000
const genUIMaxExpandedLists = 16

var (
	genUIAttributePattern       = regexp.MustCompile(`([A-Za-z_:][-\w:.]*)\s*=\s*["']([^"']*)["']`)
	genUIAttributePrefixPattern = regexp.MustCompile(`(?i)^\s*(?:query|aspectratio|maxwidth|maxheight|on(?:click|change|submit)|value|label|name|href|ref|title)\s*=.*$`)
	genUIAttributeLinePattern   = regexp.MustCompile(`(?i)^\s*(?:query|aspectratio|maxwidth|maxheight|on(?:click|change|submit)|value|label|name|href|ref|title)\s*=.*(?:/>|\})\s*$`)
	genUILooseAttributePrefix   = regexp.MustCompile(`(?i)\b(?:query|aspectratio|maxwidth|maxheight|on(?:click|change|submit)|value|label|name|href|ref|title|color|size|direction|gap|align|radius|padding|width|height|background|theme|border|classname)\s*=.*$`)
	genUILooseAttributePattern  = regexp.MustCompile(`(?i)(?:query|aspectratio|maxwidth|maxheight|on(?:click|change|submit)|value|label|name|href|ref|title|color|size|direction|gap|align|radius|padding|width|height|background|theme|border|classname)\s*=\s*(?:"[^"]*"|'[^']*'|\{[^}]*\})(?:\s+[A-Za-z_:][-\w:.]*\s*=\s*(?:"[^"]*"|'[^']*'|\{[^}]*\}))*\s*/?>`)
	genUIImagePromptLine        = regexp.MustCompile(`(?i)^.*(?:query\s*=.*aspectratio\s*=.*maxwidth\s*=|aspectratio\s*=.*maxwidth\s*=).*\/?>\s*$`)
	genUIOrphanHandlerTail      = regexp.MustCompile(`(?i)[A-Za-z_$][\w$]*\s*\+\s*"(?:\\.|[^"\\])*"\s*\)\s*\}\s*>[^\n]*`)
	genUIStreamMarkerPattern    = regexp.MustCompile(`(?i)<\s*/?\s*(?:box|row|column|grid|card|section|list|text|title|badge|icon|radio|select|option|button|followup|caption|cite|citation|source|sources|pressable|field|label|visual_element_id|escape)\b|\{@(?:body|const)\b|\{#each\b|\b(?:query|aspectratio|maxwidth|maxheight|on(?:click|change|submit)|classname|color|direction|radius|padding)\s*=`)
	genUIOrphanComponentEnd     = regexp.MustCompile(`([\p{Han}\p{N}])(?:text|badge|row|box|card|column|radio|select|option|button|followup)\s*>`)
	genUIEntityLabelPattern     = regexp.MustCompile(`"((?:[^"\\]|\\.)*)"\s*,\s*"((?:[^"\\]|\\.)*)"`)
	genUIEntityTokenPattern     = regexp.MustCompile(`(?i)^turn\d+[A-Za-z]*(\d+)$`)
	genUIEntityNames            []string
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
	for _, name := range strings.Fields(`box row column grid stack card section list text title badge icon divider spacer progress markdown button checkbox radio textarea input slider select option link image img asyncimage cite elicitation elicitationsgroup followup command table table-row table-cell math equation formula latex chart callout pressable caption figcaption figure form field label note legend footnote hint tip visual_element_id escape`) {
		genUITags[name] = true
	}
	for name := range genUIEntityTypes {
		genUIEntityNames = append(genUIEntityNames, name)
	}
}

func NewGenUISanitizer() *GenUISanitizer {
	return &GenUISanitizer{expansionBudget: genUIMaxExpansion, literalBindings: make(map[string][]any)}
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
	s.mathMode = ""
	s.swallowIndent = false
	s.pendingSpace = ""
	s.expansionBudget = genUIMaxExpansion
	s.expansionBlocks = 0
	clear(s.literalBindings)
	return result
}

func (s *GenUISanitizer) drain(eof bool) string {
	// Upstream text deltas can end in the middle of a UTF-8 rune. Keep that
	// suffix buffered so Feed never emits invalid bytes that downstream JSON
	// encoding would turn into visible replacement characters.
	heldUTF8 := ""
	if !eof {
		if tail := incompleteUTF8Suffix(s.buf); tail > 0 {
			heldUTF8 = s.buf[len(s.buf)-tail:]
			s.buf = s.buf[:len(s.buf)-tail]
		}
	}
	var out strings.Builder
	for len(s.buf) > 0 {
		if s.mathMode != "" {
			if end := strings.Index(s.buf, s.mathMode); end >= 0 {
				out.WriteString(s.buf[:end+len(s.mathMode)])
				s.buf = s.buf[end+len(s.mathMode):]
				s.mathMode = ""
				continue
			}
			if eof {
				out.WriteString(s.buf)
				s.buf = ""
				continue
			}
			keep := len(s.mathMode) - 1
			if len(s.buf) > keep {
				end := utf8PrefixBoundary(s.buf, len(s.buf)-keep)
				out.WriteString(s.buf[:end])
				s.buf = s.buf[end:]
			}
			break
		}
		if !s.inFence && !s.inCode {
			for _, opening := range []struct{ open, close string }{{`\[`, `\]`}, {`\(`, `\)`}, {`$$`, `$$`}} {
				if strings.HasPrefix(s.buf, opening.open) {
					out.WriteString(opening.open)
					s.buf = s.buf[len(opening.open):]
					s.mathMode = opening.close
					break
				}
			}
			if s.mathMode != "" {
				continue
			}
		}
		if s.swallowIndent {
			if !s.inFence && (s.buf[0] == ' ' || s.buf[0] == '\t') {
				s.buf = s.buf[1:]
				continue
			}
			s.swallowIndent = false
		}
		lineEnd := strings.IndexByte(s.buf, '\n')
		line := s.buf
		if lineEnd >= 0 {
			line = s.buf[:lineEnd]
		}
		if !eof && lineEnd < 0 && !s.inFence && !s.inCode && hasOrphanCJKClose(line) {
			break
		}
		if !eof && lineEnd < 0 && !s.inFence && !s.inCode && genUIAttributePrefixPattern.MatchString(line) {
			break
		}
		if !eof && lineEnd < 0 && !s.inFence && !s.inCode && genUILooseAttributePrefix.MatchString(line) {
			break
		}
		if !s.inFence && !s.inCode && (lineEnd >= 0 || eof) {
			if genUIImagePromptLine.MatchString(line) {
				if lineEnd >= 0 {
					s.writeText(&out, "\n")
					s.buf = s.buf[lineEnd+1:]
				} else {
					s.buf = ""
				}
				continue
			}
			cleaned := stripLooseGenUIFragments(line)
			if cleaned != line {
				s.writeText(&out, cleaned)
				if lineEnd >= 0 {
					s.writeText(&out, "\n")
					s.buf = s.buf[lineEnd+1:]
				} else {
					s.buf = ""
				}
				continue
			}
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
				end := utf8PrefixBoundary(s.buf, len(s.buf)-keep)
				out.WriteString(s.buf[:end])
				s.buf = s.buf[end:]
			}
			break
		}
		// Process markup in source order. Searching for PUA, tags, directives,
		// and code fences in separate passes can jump over an earlier token
		// (for example a `{#each ...}` before a later `<button>`), leaking the
		// directive as plain output. PUA keeps its own whitespace handling.
		nextIndex, nextMarker := len(s.buf), ""
		for _, marker := range []string{"\ue200", "`", "<", "{", `\[`, `\(`, "$$"} {
			if index := strings.Index(s.buf, marker); index >= 0 && index < nextIndex {
				nextIndex, nextMarker = index, marker
			}
		}
		if nextIndex > 0 && nextIndex < len(s.buf) && nextMarker != "\ue200" {
			s.writeText(&out, s.buf[:nextIndex])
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
					// Drop an incomplete known component at EOF. Keep an ordinary
					// mathematical comparison such as <Ce^{...}, which is not a
					// frontend component despite looking like a mixed-case tag.
					if knownGenUITagPrefix(name) || strings.Contains(name, "-") {
						s.buf = ""
					} else {
						out.WriteString(s.buf)
						s.buf = ""
					}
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
			if genUIBarePayloadPrefix(s.buf) {
				if !eof {
					if end := genUIBalancedEnd(s.buf, 2000); end < 0 && len(s.buf) <= 2000 {
						break
					}
				}
				if end := genUIBalancedEnd(s.buf, 2000); end > 0 {
					if replacement, matched := genUIBarePayloadText(s.buf[:end]); matched {
						out.WriteString(replacement)
						s.buf = s.buf[end:]
						continue
					}
				}
			}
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
				if name, items, ok := parseLiteralConst(raw); ok {
					s.literalBindings[name] = items
				}
				if strings.HasPrefix(strings.ToLower(body), "#each") {
					items, alias, indexAlias, ok := parseLiteralEach(raw)
					if !ok {
						items, alias, indexAlias, ok = parseBoundEach(raw, s.literalBindings)
					}
					if ok {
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
		if s.buf[0] == '\n' {
			out.WriteByte('\n')
			s.buf = s.buf[1:]
			if s.dilDepth > 0 {
				s.swallowIndent = true
			}
			continue
		}

		// Bare entity payloads occasionally arrive after the PUA wrapper was
		// stripped by the upstream. Replace only narrow known signatures.
		if strings.HasPrefix(s.buf, "[") {
			if genUIBarePayloadPrefix(s.buf) && !eof {
				if end := genUIBalancedEnd(s.buf, 2000); end < 0 && len(s.buf) <= 2000 {
					break
				}
			}
			if end := genUIBalancedEnd(s.buf, 2000); end > 0 {
				if replacement, matched := genUIBarePayloadText(s.buf[:end]); matched {
					out.WriteString(replacement)
					s.buf = s.buf[end:]
					continue
				}
			}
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
	if heldUTF8 != "" {
		s.buf += heldUTF8
	}
	return out.String()
}

func incompleteUTF8Suffix(text string) int {
	start := len(text) - (utf8.UTFMax - 1)
	if start < 0 {
		start = 0
	}
	for index := start; index < len(text); index++ {
		if utf8.RuneStart(text[index]) && !utf8.FullRuneInString(text[index:]) {
			return len(text) - index
		}
	}
	return 0
}

func utf8PrefixBoundary(text string, end int) int {
	if end > len(text) {
		end = len(text)
	}
	for end > 0 && end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	return end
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
		payload := strings.Join(data, "\ue202")
		var value any
		if json.Unmarshal([]byte(payload), &value) == nil {
			switch item := value.(type) {
			case []any:
				if len(item) > 1 {
					if label, ok := item[1].(string); ok {
						return strings.TrimSpace(label)
					}
				}
			case map[string]any:
				for _, key := range []string{"name", "title", "text"} {
					if label, ok := item[key].(string); ok && strings.TrimSpace(label) != "" {
						return strings.TrimSpace(label)
					}
				}
			}
		}
		if match := genUIEntityLabelPattern.FindStringSubmatch(payload); len(match) > 2 {
			var label string
			if json.Unmarshal([]byte(`"`+match[2]+`"`), &label) == nil {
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
		if label != "" {
			if safeLink := cleanSearchURL(link); safeLink != "" {
				return markdownSearchLink(label, safeLink)
			}
		}
		if label != "" {
			return label
		}
		return link
	case "cite":
		return citationReferenceLinks(strings.Join(data, "\ue202"), "")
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

func stripLooseGenUIFragments(line string) string {
	if strings.Contains(line, "<") {
		cleaned := stripOrphanCJKClose(line)
		if cleaned != line {
			return strings.TrimLeft(cleaned, " \t")
		}
		return line
	}
	line = PreserveSearchCitationMarkers(line)
	line = genUIOrphanHandlerTail.ReplaceAllString(line, "")
	line = genUILooseAttributePattern.ReplaceAllString(line, "")
	line = genUIOrphanComponentEnd.ReplaceAllString(line, "$1")
	return strings.TrimRight(line, " \t")
}

func stripOrphanCJKClose(line string) string {
	for index := 0; index < len(line); {
		if strings.HasPrefix(line[index:], "</") {
			rest := line[index+2:]
			r, size := utf8.DecodeRuneInString(rest)
			if size > 0 && isCJKComponentRune(r) {
				end, count := index+2+size, 1
				for end < len(line) && count < 8 {
					r, size = utf8.DecodeRuneInString(line[end:])
					if unicode.IsSpace(r) {
						break
					}
					end += size
					if r == '>' {
						break
					}
					count++
				}
				line = line[:index] + line[end:]
				continue
			}
		}
		_, size := utf8.DecodeRuneInString(line[index:])
		if size <= 0 {
			break
		}
		index += size
	}
	return line
}

func hasOrphanCJKClose(line string) bool {
	for index := 0; index+2 < len(line); index++ {
		if !strings.HasPrefix(line[index:], "</") {
			continue
		}
		r, _ := utf8.DecodeRuneInString(line[index+2:])
		if isCJKComponentRune(r) {
			return true
		}
	}
	return false
}

func isCJKComponentRune(r rune) bool {
	return r >= 0x3400 && r <= 0x4DBF || r >= 0x4E00 && r <= 0x9FFF || r >= 0xF900 && r <= 0xFAFF || r >= 0x20000 && r <= 0x2FA1F
}

func genUIBarePayloadPrefix(text string) bool {
	text = strings.ToLower(strings.TrimLeft(text, " \t"))
	if text == "" {
		return false
	}
	if text[0] == '[' {
		position := 1
		for position < len(text) && (text[position] == ' ' || text[position] == '\t') {
			position++
		}
		if position == len(text) {
			return true
		}
		if text[position] != '"' {
			return false
		}
		start := position + 1
		remaining := text[start:]
		if strings.HasPrefix("turn", remaining) || strings.HasPrefix(remaining, "turn") {
			return true
		}
		for _, candidate := range genUIEntityNames {
			if strings.HasPrefix(candidate, remaining) || strings.HasPrefix(remaining, candidate) {
				return true
			}
		}
		return false
	}
	if text[0] != '{' {
		return false
	}
	position := 1
	for position < len(text) && (text[position] == ' ' || text[position] == '\t') {
		position++
	}
	if position == len(text) {
		return true
	}
	if text[position] != '"' {
		return false
	}
	start := position + 1
	for _, candidate := range []string{"selections", "query", "layout"} {
		remaining := text[start:]
		if strings.HasPrefix(candidate, remaining) || strings.HasPrefix(remaining, candidate) {
			return true
		}
	}
	return false
}

func (s *GenUISanitizer) writeText(out *strings.Builder, text string) {
	for index := 0; index < len(text); index++ {
		ch := text[index]
		if s.swallowIndent && !s.inFence {
			if ch == ' ' || ch == '\t' {
				continue
			}
			s.swallowIndent = false
		}
		out.WriteByte(ch)
		if ch == '\n' && s.dilDepth > 0 {
			s.swallowIndent = true
		}
	}
}

// genUIBalancedEnd returns the end-exclusive offset of one balanced JSON-like
// array/object. It only runs after a narrow GenUI payload prefix is recognized.
func genUIBalancedEnd(text string, limit int) int {
	if len(text) == 0 || (text[0] != '[' && text[0] != '{') {
		return -1
	}
	depth := 0
	quote := byte(0)
	end := len(text)
	if limit > 0 && end > limit {
		end = limit
	}
	for index := 0; index < end; index++ {
		ch := text[index]
		if quote != 0 {
			if ch == '\\' {
				index++
			} else if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
		} else if ch == '[' || ch == '{' {
			depth++
		} else if ch == ']' || ch == '}' {
			depth--
			if depth == 0 {
				return index + 1
			}
			if depth < 0 {
				return -1
			}
		}
	}
	return -1
}

func genUIBarePayloadText(raw string) (string, bool) {
	var value any
	if json.Unmarshal([]byte(raw), &value) != nil {
		return "", false
	}
	switch item := value.(type) {
	case []any:
		if len(item) >= 2 {
			if typeName, ok := item[0].(string); ok {
				if genUIEntityTypes[strings.ToLower(typeName)] {
					if label, ok := item[1].(string); ok {
						return strings.TrimSpace(label), true
					}
				}
				if match := genUIEntityTokenPattern.FindStringSubmatch(typeName); match != nil {
					title, _ := item[1].(string)
					title = strings.TrimSpace(title)
					if title == "" {
						return "", true
					}
					description := ""
					for _, extra := range item[2:] {
						if object, ok := extra.(map[string]any); ok {
							if text, ok := object["description"].(string); ok {
								description = strings.TrimSpace(text)
								break
							}
						}
					}
					result := "**" + title + "**"
					if description != "" {
						result += "\n\n" + description
					}
					return result, true
				}
			}
		}
	case map[string]any:
		if rawSelections, exists := item["selections"]; exists {
			selections, _ := rawSelections.([]any)
			lines := []string{}
			for _, rawPair := range selections {
				pair, ok := rawPair.([]any)
				if !ok || len(pair) < 2 {
					continue
				}
				name, ok := pair[1].(string)
				if ok && strings.TrimSpace(name) != "" {
					lines = append(lines, "- "+strings.TrimSpace(name))
				}
			}
			if len(lines) > 0 {
				return strings.Join(lines, "\n"), true
			}
			return "", false
		}
		if query, exists := item["query"]; exists {
			allowed := map[string]bool{"layout": true, "aspect_ratio": true, "query": true, "num_per_query": true, "render_as": true}
			for key := range item {
				if !allowed[key] {
					return "", false
				}
			}
			queries, ok := query.([]any)
			if ok {
				for _, rawQuery := range queries {
					if _, ok := rawQuery.(string); !ok {
						return "", false
					}
				}
				return "", true
			}
		}
	}
	return "", false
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
		if position == len(text) {
			for tag := range genUITags {
				if strings.HasPrefix(tag, name) {
					return 0, name, closeTag, true, false
				}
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
	if strings.HasPrefix("box row column grid stack card section list text title badge icon divider spacer progress markdown button checkbox radio textarea input slider select option link image img asyncimage cite elicitation elicitationsgroup followup command table table-row table-cell math equation formula latex chart callout pressable caption figcaption figure form field label note legend footnote hint tip visual_element_id escape", name) {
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

func knownGenUITagPrefix(name string) bool {
	if genUITags[name] {
		return true
	}
	for tag := range genUITags {
		if strings.HasPrefix(tag, name) || strings.HasPrefix(name, tag) {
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
	if name == "link" {
		title := strings.TrimSpace(attributes["title"])
		if reference := searchSourceReferenceTokenPattern.FindString(raw); reference != "" {
			return citationReferenceLinks(reference, title)
		}
		if link := cleanSearchURL(attributes["href"]); link != "" {
			if title == "" {
				title = link
			}
			return markdownSearchLink(title, link)
		}
	}
	if name == "caption" {
		return "\n\n*"
	}
	if name == "cite" || name == "citation" || name == "source" || name == "sources" {
		if !searchSourceReferenceTokenPattern.MatchString(raw) {
			return ""
		}
		return citationReferenceLinks(raw, attributes["title"])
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
var boundEachPattern = regexp.MustCompile(`^\{#each\s+([A-Za-z_$][\w$]*)\s+as\s+([A-Za-z_$][\w$]*)(?:\s*,\s*([A-Za-z_$][\w$]*))?\s*\}$`)
var literalConstPattern = regexp.MustCompile(`(?s)^\{@body\s+const\s+([A-Za-z_$][\w$]*)\s*=\s*(\[.*\])\s*\}$`)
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

func parseBoundEach(raw string, bindings map[string][]any) ([]any, string, string, bool) {
	match := boundEachPattern.FindStringSubmatch(raw)
	if match == nil {
		return nil, "", "", false
	}
	items, ok := bindings[match[1]]
	return items, match[2], match[3], ok
}

func parseLiteralConst(raw string) (string, []any, bool) {
	match := literalConstPattern.FindStringSubmatch(raw)
	if match == nil {
		return "", nil, false
	}
	source := objectKeyPattern.ReplaceAllString(match[2], `$1"$2":`)
	var items []any
	if json.Unmarshal([]byte(source), &items) != nil {
		return "", nil, false
	}
	return match[1], items, true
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
	compact := strings.ReplaceAll(value, " ", "")
	if indexAlias != "" && (value == indexAlias || value == indexAlias+" + 1") {
		if value == indexAlias+" + 1" {
			return strconv.Itoa(index + 1), true
		}
		return strconv.Itoa(index), true
	}
	if indexAlias != "" && (compact == indexAlias || compact == indexAlias+"+1") {
		if compact == indexAlias+"+1" {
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

// HasGenUIMarkup identifies replies where component fallbacks can repeat
// readable text after the component tags are removed.
func HasGenUIMarkup(text string) bool {
	return genUIStreamMarkerPattern.MatchString(text)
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
