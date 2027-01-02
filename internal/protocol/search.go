package protocol

import (
	"encoding/json"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

var searchAnnotationPattern = regexp.MustCompile("\ue200([^\ue201]*)\ue201")
var unfinishedSearchAnnotationPattern = regexp.MustCompile("\ue200[^\ue201]*$")
var searchPunctuationPattern = regexp.MustCompile(`\s+([.,;:!?。，；：！？、])`)
var digitsPattern = regexp.MustCompile(`^\d+$`)
var searchURLPattern = regexp.MustCompile(`https?://[^\s)>]+`)
var searchCitationMarkerPattern = regexp.MustCompile(`(?i)(?:<\s*(?:cite|citation|source|sources)\b|\brefs?\s*=\s*["']?turn\d+[a-z]*\d+)`)
var searchSourceReferencePattern = regexp.MustCompile(`(?i)^turn\d+[a-z]*\d+$`)
var searchSourceReferenceTokenPattern = regexp.MustCompile(`(?i)turn\d+[a-z]*\d+`)
var searchCitationTagPattern = regexp.MustCompile(`(?is)<\s*(?:cite|citation|source|sources|link)\b[^>]*?/?>`)
var searchLooseCitationPattern = regexp.MustCompile(`(?is)\brefs?\s*=\s*(?:"[^"]*"|'[^']*'|\{[^}]*\})(?:\s+title\s*=\s*(?:"[^"]*"|'[^']*'|\{[^}]*\}))?\s*/?>`)
var searchCitationTitlePattern = regexp.MustCompile(`(?is)\btitle\s*=\s*(?:"([^"]*)"|'([^']*)')`)
var searchTagAttributePattern = regexp.MustCompile(`(?is)\b([a-z_:][\w:.-]*)\s*=\s*(?:"([^"]*)"|'([^']*)')`)
var searchReferenceLinkPattern = regexp.MustCompile(`\[((?:\\.|[^\]])*)\]\[(turn\d+[a-z]*\d+)\]`)

type SearchSource struct {
	Reference string
	Title     string
	URL       string
}

func CleanSearchText(text string) string {
	text = searchAnnotationPattern.ReplaceAllStringFunc(text, func(annotation string) string {
		parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(annotation, "\ue200"), "\ue201"), "\ue202")
		kind := ""
		if len(parts) > 0 {
			kind = strings.ToLower(strings.TrimSpace(parts[0]))
			parts = parts[1:]
		}
		for index := range parts {
			parts[index] = strings.TrimSpace(parts[index])
		}
		if kind == "url" {
			label, link := "", ""
			if len(parts) > 0 {
				label = parts[0]
			}
			if len(parts) > 1 {
				link = parts[1]
			}
			if label != "" {
				if safeLink := cleanSearchURL(link); safeLink != "" {
					return markdownSearchLink(label, safeLink)
				}
				if searchSourceReferenceTokenPattern.MatchString(link) {
					return citationReferenceLinks(link, label)
				}
			}
			if label != "" {
				return label
			}
			return link
		}
		if kind == "cite" {
			return citationReferenceLinks(strings.Join(parts, "\ue202"), "")
		}
		for _, part := range parts {
			lower := strings.ToLower(part)
			if part != "" && !strings.HasPrefix(lower, "turn") && !strings.HasPrefix(lower, "source") && !digitsPattern.MatchString(part) {
				return part
			}
		}
		return ""
	})
	text = unfinishedSearchAnnotationPattern.ReplaceAllString(text, "")
	return strings.TrimSpace(searchPunctuationPattern.ReplaceAllString(text, "$1"))
}

// PreserveSearchCitationMarkers turns citation-only markup into Markdown
// reference links. Definitions are added after the streamed text completes.
func PreserveSearchCitationMarkers(text string) string {
	text = searchAnnotationPattern.ReplaceAllStringFunc(text, func(annotation string) string {
		body := strings.TrimSuffix(strings.TrimPrefix(annotation, "\ue200"), "\ue201")
		parts := strings.Split(body, "\ue202")
		if len(parts) == 0 || !strings.EqualFold(strings.TrimSpace(parts[0]), "cite") {
			return annotation
		}
		return citationReferenceLinks(body, "")
	})
	text = searchCitationTagPattern.ReplaceAllStringFunc(text, func(tag string) string {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(tag)), "<link") {
			title := citationTitle(tag)
			if reference := searchSourceReferenceTokenPattern.FindString(tag); reference != "" {
				return citationReferenceLinks(reference, title)
			}
			if link := cleanSearchURL(searchTagAttribute(tag, "href")); link != "" {
				if title == "" {
					title = link
				}
				return markdownSearchLink(title, link)
			}
			return tag
		}
		if !searchSourceReferenceTokenPattern.MatchString(tag) {
			return tag
		}
		return citationReferenceLinks(tag, citationTitle(tag))
	})
	return searchLooseCitationPattern.ReplaceAllStringFunc(text, func(marker string) string {
		if !searchSourceReferenceTokenPattern.MatchString(marker) {
			return marker
		}
		return citationReferenceLinks(marker, citationTitle(marker))
	})
}

func searchTagAttribute(tag, name string) string {
	for _, match := range searchTagAttributePattern.FindAllStringSubmatch(tag, -1) {
		if !strings.EqualFold(match[1], name) {
			continue
		}
		if match[2] != "" {
			return match[2]
		}
		return match[3]
	}
	return ""
}

// SearchCitationDefinitions emits an inline source list only for references
// present in the answer. It is kept for callers that need a standalone list;
// the main response path uses SearchSourceLinks after resolving body markers.
func SearchCitationDefinitions(sources []SearchSource, raw string) string {
	byReference := make(map[string]SearchSource, len(sources))
	for _, source := range sources {
		if source.Reference != "" {
			byReference[strings.ToLower(source.Reference)] = source
		}
	}
	lines := make([]string, 0, len(sources))
	seen := make(map[string]bool)
	for _, reference := range searchSourceReferenceTokenPattern.FindAllString(raw, -1) {
		key := strings.ToLower(reference)
		if seen[key] {
			continue
		}
		seen[key] = true
		source, ok := byReference[key]
		if !ok {
			continue
		}
		link := cleanSearchURL(source.URL)
		if link == "" {
			continue
		}
		title := strings.TrimSpace(source.Title)
		if title == "" {
			title = reference
		}
		title = strings.NewReplacer("\\", "\\\\", "[", "\\[", "]", "\\]", "\n", " ", "\r", " ").Replace(title)
		line := "- [" + title + "](" + markdownSearchDestination(link) + ")"
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n\n来源：\n" + strings.Join(lines, "\n")
}

// ResolveSearchCitationLinks converts reference style links into ordinary
// inline Markdown links. RikkaHub's renderer does not resolve reference
// definitions reliably, while [title](https://...) works in both clients.
func ResolveSearchCitationLinks(text string, sources []SearchSource) string {
	byReference := make(map[string]SearchSource, len(sources))
	for _, source := range sources {
		if source.Reference != "" {
			byReference[strings.ToLower(source.Reference)] = source
		}
	}
	return searchReferenceLinkPattern.ReplaceAllStringFunc(text, func(value string) string {
		match := searchReferenceLinkPattern.FindStringSubmatch(value)
		if len(match) != 3 {
			return value
		}
		source, ok := byReference[strings.ToLower(match[2])]
		if !ok {
			return value
		}
		link := cleanSearchURL(source.URL)
		if link == "" {
			return "[" + match[1] + "]"
		}
		label := match[1]
		if strings.TrimSpace(label) == "来源" && strings.TrimSpace(source.Title) != "" {
			label = source.Title
		}
		return "[" + label + "](" + markdownSearchDestination(link) + ")"
	})
}

// StripSearchCitationReferences keeps streamed answers flowing while source
// metadata is fetched. Keep the reference form so a definition block appended
// after completion can turn these labels into clickable links.
func StripSearchCitationReferences(text string) string {
	return text
}

func SplitSearchCitationReference(text string) (string, string, string, bool) {
	match := searchReferenceLinkPattern.FindStringIndex(text)
	if match == nil {
		return text, "", "", false
	}
	return text[:match[0]], text[match[0]:match[1]], text[match[1]:], true
}

func SearchCitationDefinitionBlock(sources []SearchSource, raw string) string {
	byReference := make(map[string]SearchSource, len(sources))
	for _, source := range sources {
		if source.Reference != "" {
			byReference[strings.ToLower(source.Reference)] = source
		}
	}
	lines := make([]string, 0)
	seen := make(map[string]bool)
	for _, reference := range searchSourceReferenceTokenPattern.FindAllString(raw, -1) {
		key := strings.ToLower(reference)
		if seen[key] {
			continue
		}
		source, ok := byReference[key]
		if !ok {
			continue
		}
		link := cleanSearchURL(source.URL)
		if link == "" {
			continue
		}
		lines = append(lines, "["+reference+"]: "+markdownSearchDestination(link))
		seen[key] = true
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n\n" + strings.Join(lines, "\n")
}

// SplitSearchCitationTail returns the prefix before the first unresolved
// reference link and the remainder to hold until source metadata is ready.
func SplitSearchCitationTail(text string) (string, string) {
	match := searchReferenceLinkPattern.FindStringIndex(text)
	if match == nil {
		return text, ""
	}
	return text[:match[0]], text[match[0]:]
}

func citationReferenceLinks(value, title string) string {
	references := searchSourceReferenceTokenPattern.FindAllString(value, -1)
	if len(references) == 0 {
		return ""
	}
	label := strings.TrimSpace(title)
	if label == "" {
		label = "来源"
	}
	label = strings.NewReplacer("\\", "\\\\", "[", "\\[", "]", "\\]", "\n", " ", "\r", " ").Replace(label)
	seen := make(map[string]bool)
	links := make([]string, 0, len(references))
	for _, reference := range references {
		key := strings.ToLower(reference)
		if seen[key] {
			continue
		}
		seen[key] = true
		links = append(links, "["+label+"]["+reference+"]")
	}
	return strings.Join(links, " ")
}

func citationTitle(value string) string {
	match := searchCitationTitlePattern.FindStringSubmatch(value)
	if len(match) < 3 {
		return ""
	}
	if match[1] != "" {
		return match[1]
	}
	return match[2]
}

// HasSearchCitationMarker reports whether the raw upstream text refers to
// source cards whose URLs live in conversation metadata rather than the text.
func HasSearchCitationMarker(text string) bool {
	return strings.Contains(text, "\ue200cite\ue202") || strings.Contains(text, "\ue200url\ue202") || searchCitationMarkerPattern.MatchString(text)
}

func HasSearchCitationReference(text string) bool {
	return searchSourceReferenceTokenPattern.MatchString(text)
}

func HasSearchSourcePayload(value any) bool {
	return hasSearchSourcePayload(value, 0)
}

func hasSearchSourcePayload(value any, depth int) bool {
	if depth > 8 {
		return false
	}
	switch item := value.(type) {
	case []any:
		for _, child := range item {
			if hasSearchSourcePayload(child, depth+1) {
				return true
			}
		}
	case map[string]any:
		for key, child := range item {
			switch key {
			case "search_result_groups", "content_references", "inline_cot_expandable_content", "ref_id":
				return true
			}
			if depth < 4 && hasSearchSourcePayload(child, depth+1) {
				return true
			}
		}
	}
	return false
}

// ExtractSearchSources finds source records in the upstream conversation
// response. ChatGPT keeps these URLs in message metadata while the text stream
// can contain only turn IDs such as turn0search1. It carries a turn ID across
// nested citation metadata so the reference remains associated with its URL.
func ExtractSearchSources(payload any) []SearchSource {
	result := []SearchSource{}
	seen := map[string]int{}
	var walk func(any, string, string)
	walk = func(value any, parentReference, parentTitle string) {
		switch item := value.(type) {
		case []any:
			for _, child := range item {
				walk(child, parentReference, parentTitle)
			}
		case map[string]any:
			metadata, _ := item["metadata"].(map[string]any)
			reference := searchSourceReference(item)
			if reference == "" {
				reference = parentReference
			}
			title := firstString(item, "title", "name", "source", "site_name", "display_title", "webpage_title", "headline")
			if title == "" {
				title = firstString(metadata, "title", "name", "source", "site_name", "display_title", "webpage_title", "headline")
			}
			if title == "" && reference != "" {
				title = parentTitle
			}
			link := firstString(item, "url", "link", "source_url", "sourceUrl", "href", "canonical_url", "canonicalUrl", "target_url", "webpage_url", "permalink", "uri")
			if link == "" {
				link = firstString(metadata, "url", "link", "source_url", "sourceUrl", "href", "canonical_url", "canonicalUrl", "target_url", "webpage_url", "permalink", "uri")
			}
			link = cleanSearchURL(link)
			if link != "" {
				if index, exists := seen[link]; exists {
					if result[index].Reference == "" {
						result[index].Reference = reference
					}
					if result[index].Title == "" {
						result[index].Title = strings.TrimSpace(title)
					}
				} else {
					seen[link] = len(result)
					result = append(result, SearchSource{Reference: reference, Title: strings.TrimSpace(title), URL: link})
				}
			}
			keys := make([]string, 0, len(item))
			for key := range item {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				childReference, childTitle := "", ""
				if reference != "" {
					childReference, childTitle = reference, title
				}
				walk(item[key], childReference, childTitle)
			}
		}
	}
	walk(payload, "", "")
	return result
}

// SearchSourceLinks formats metadata-backed sources as Markdown links so
// streaming clients can render them even when the upstream text only has refs.
func SearchSourceLinks(sources []SearchSource, text, raw string) string {
	references := searchSourceReferenceTokenPattern.FindAllString(raw, -1)
	if len(references) > 0 {
		byReference := map[string]SearchSource{}
		for _, source := range sources {
			if source.Reference != "" {
				byReference[strings.ToLower(source.Reference)] = source
			}
		}
		matched := make([]SearchSource, 0, len(references))
		seen := map[string]bool{}
		for _, reference := range references {
			if source, ok := byReference[strings.ToLower(reference)]; ok && !seen[source.URL] {
				matched = append(matched, source)
				seen[source.URL] = true
			}
		}
		sources = matched
	}
	lines := make([]string, 0, len(sources))
	for _, source := range sources {
		link := cleanSearchURL(source.URL)
		if link == "" || strings.Contains(text, "]("+link+")") || strings.Contains(text, "](<"+link+">)") {
			continue
		}
		title := strings.TrimSpace(source.Title)
		if title == "" {
			title = link
		}
		title = strings.NewReplacer("\\", "\\\\", "[", "\\[", "]", "\\]", "<", "&lt;", ">", "&gt;", "\n", " ", "\r", " ").Replace(title)
		lines = append(lines, "- ["+title+"]("+markdownSearchDestination(link)+")")
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n\n来源：\n" + strings.Join(lines, "\n")
}

// SearchSourcesCoverReferences reports whether every citation reference in the
// streamed text already has a URL. A metadata prefetch can use this to decide
// whether it can replace the complete post-stream conversation lookup.
func SearchSourcesCoverReferences(text string, sources []SearchSource) bool {
	references := searchSourceReferenceTokenPattern.FindAllString(text, -1)
	if len(references) == 0 {
		return false
	}
	available := make(map[string]bool, len(sources))
	for _, source := range sources {
		if source.Reference != "" && cleanSearchURL(source.URL) != "" {
			available[strings.ToLower(source.Reference)] = true
		}
	}
	for _, reference := range references {
		if !available[strings.ToLower(reference)] {
			return false
		}
	}
	return true
}

func markdownSearchLink(label, link string) string {
	label = strings.NewReplacer("\\", "\\\\", "[", "\\[", "]", "\\]", "<", "&lt;", ">", "&gt;", "\n", " ", "\r", " ").Replace(label)
	return "[" + label + "](" + markdownSearchDestination(cleanSearchURL(link)) + ")"
}

func markdownSearchDestination(value string) string {
	return strings.NewReplacer("\\", "%5C", " ", "%20", "<", "%3C", ">", "%3E").Replace(value)
}

func cleanSearchURL(value string) string {
	value = strings.TrimRight(strings.TrimSpace(value), ".,;，。；")
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" || (!strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https")) {
		return ""
	}
	return value
}

func firstString(values map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := values[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func searchSourceReference(values map[string]any) string {
	for _, key := range []string{"id", "ref", "reference", "citation_id", "citationId", "source_id", "sourceId", "turn_id", "turnId", "token"} {
		if value, ok := values[key].(string); ok && searchSourceReferencePattern.MatchString(strings.TrimSpace(value)) {
			return strings.TrimSpace(value)
		}
	}
	for _, key := range []string{"refs", "references", "citation_ids", "citationIds"} {
		if values, ok := values[key].([]any); ok {
			for _, raw := range values {
				if value, ok := raw.(string); ok && searchSourceReferencePattern.MatchString(strings.TrimSpace(value)) {
					return strings.TrimSpace(value)
				}
			}
		}
	}
	// Current ChatGPT search responses keep the reference in the annotation
	// text instead of an id field, for example:
	// \ue200url\ue202Title\ue202turn332226search0\ue201.
	for _, key := range []string{"matched_text", "prompt_text", "alt", "text"} {
		if value, ok := values[key].(string); ok {
			if reference := searchSourceReferenceTokenPattern.FindString(value); reference != "" {
				return reference
			}
		}
	}
	// Search result groups use ref_id={turn_index, ref_type, ref_index}.
	if value, ok := values["ref_id"].(map[string]any); ok {
		if reference := referenceFromSearchID(value); reference != "" {
			return reference
		}
	}
	return ""
}

func referenceFromSearchID(value map[string]any) string {
	turn, ok := integerString(value["turn_index"])
	if !ok {
		return ""
	}
	kind, ok := value["ref_type"].(string)
	if !ok || strings.TrimSpace(kind) == "" {
		return ""
	}
	index, ok := integerString(value["ref_index"])
	if !ok {
		return ""
	}
	return "turn" + turn + strings.TrimSpace(kind) + index
}

func integerString(value any) (string, bool) {
	switch number := value.(type) {
	case int:
		return strconv.Itoa(number), true
	case int64:
		return strconv.FormatInt(number, 10), true
	case float64:
		if number == float64(int64(number)) {
			return strconv.FormatInt(int64(number), 10), true
		}
	case json.Number:
		if parsed, err := strconv.ParseInt(string(number), 10, 64); err == nil {
			return strconv.FormatInt(parsed, 10), true
		}
	case string:
		if parsed, err := strconv.ParseInt(strings.TrimSpace(number), 10, 64); err == nil {
			return strconv.FormatInt(parsed, 10), true
		}
	}
	return "", false
}

func SearchAnnotations(text string) []map[string]any {
	result := []map[string]any{}
	for _, indexes := range searchURLPattern.FindAllStringIndex(text, -1) {
		link := cleanSearchURL(text[indexes[0]:indexes[1]])
		if link == "" {
			continue
		}
		result = append(result, map[string]any{"start_index": utf8.RuneCountInString(text[:indexes[0]]), "end_index": utf8.RuneCountInString(text[:indexes[0]+len(link)]), "url": link, "title": link})
	}
	return result
}
