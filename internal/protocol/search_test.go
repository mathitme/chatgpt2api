package protocol

import "testing"

func TestCleanSearchText(t *testing.T) {
	input := "答案 \ue200url\ue202来源\ue202https://example.com\ue201 。"
	got := CleanSearchText(input)
	if got != "答案 [来源](https://example.com)。" {
		t.Fatalf("clean text = %q", got)
	}
	annotations := SearchAnnotations(got)
	if len(annotations) != 1 || annotations[0]["url"] != "https://example.com" || annotations[0]["start_index"] != 8 {
		t.Fatalf("annotations = %#v", annotations)
	}
}

func TestExtractSearchSourcesFromConversationMetadata(t *testing.T) {
	payload := map[string]any{
		"mapping": map[string]any{
			"message": map[string]any{
				"metadata": map[string]any{
					"citations": []any{
						map[string]any{"title": "Official release", "url": "https://example.com/release"},
						map[string]any{"metadata": map[string]any{"title": "Policy notice", "url": "https://example.gov/policy"}},
						map[string]any{"title": "duplicate", "url": "https://example.com/release"},
						map[string]any{"title": "not a URL", "url": "javascript:alert(1)"},
					},
				},
			},
		},
	}
	sources := ExtractSearchSources(payload)
	if len(sources) != 2 || sources[0].Title != "Official release" || sources[1].Title != "Policy notice" {
		t.Fatalf("sources = %#v", sources)
	}
	got := SearchSourceLinks(sources, "正文没有链接", "")
	want := "\n\n来源：\n- [Official release](https://example.com/release)\n- [Policy notice](https://example.gov/policy)"
	if got != want {
		t.Fatalf("source links = %q, want %q", got, want)
	}
}

func TestSearchSourceLinksAvoidsDuplicateMarkdownLinks(t *testing.T) {
	sources := []SearchSource{{Title: "Release", URL: "https://example.com/release"}}
	if got := SearchSourceLinks(sources, "[Release](https://example.com/release)", ""); got != "" {
		t.Fatalf("duplicate source link = %q", got)
	}
}

func TestSearchSourceLinksMatchesTurnReference(t *testing.T) {
	payload := map[string]any{"citations": []any{
		map[string]any{"id": "turn656313news18", "metadata": map[string]any{
			"title":         "Financial Times: AI model investigation",
			"canonical_url": "https://example.com/financial-times",
		}},
		map[string]any{"id": "turn656313news19", "metadata": map[string]any{
			"title": "Unreferenced article", "url": "https://example.com/unreferenced",
		}},
	}}
	sources := ExtractSearchSources(payload)
	if len(sources) != 2 || sources[0].Reference != "turn656313news18" {
		t.Fatalf("sources = %#v", sources)
	}
	got := SearchSourceLinks(sources, "答复", `ref="turn656313news18" title="Financial Times"/>`)
	want := "\n\n来源：\n- [Financial Times: AI model investigation](https://example.com/financial-times)"
	if got != want {
		t.Fatalf("matched source links = %q, want %q", got, want)
	}
}

func TestSearchSourcesCoverReferences(t *testing.T) {
	text := `第一条 [来源][turn0search0]，第二条 <Link ref="turn0search1"/>。`
	complete := []SearchSource{
		{Reference: "turn0search0", URL: "https://example.com/first"},
		{Reference: "turn0search1", URL: "https://example.com/second"},
	}
	if !SearchSourcesCoverReferences(text, complete) {
		t.Fatal("complete source references were reported as missing")
	}
	if SearchSourcesCoverReferences(text, complete[:1]) {
		t.Fatal("missing source reference was reported as complete")
	}
	if SearchSourcesCoverReferences("a direct URL https://example.com", complete) {
		t.Fatal("text without citation references was reported as complete")
	}
}

func TestPreserveSearchCitationMarkers(t *testing.T) {
	for input, want := range map[string]string{
		"claim \ue200cite\ue202turn0search1\ue201":                                "claim [来源][turn0search1]",
		`claim <Cite refs={["turn656313news18"]} title="Financial Times"/>`:       `claim [Financial Times][turn656313news18]`,
		`claim <Link ref="turn656313news18" title="Financial Times"/>`:            `claim [Financial Times][turn656313news18]`,
		`claim <Link href="https://example.com/report" title="Official report"/>`: `claim [Official report](https://example.com/report)`,
		`claim ref="turn656313news19" title="Reuters"/>`:                          `claim [Reuters][turn656313news19]`,
	} {
		if got := PreserveSearchCitationMarkers(input); got != want {
			t.Errorf("PreserveSearchCitationMarkers(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestGenUILinkCitationResolvesInlineAndSkipsFallbackList(t *testing.T) {
	sources := []SearchSource{{
		Reference: "turn0search0",
		Title:     "Google security notice",
		URL:       "https://blog.google/security/incident",
	}}
	raw := `已确认事实见 <Link ref="turn0search0" title="Google security notice"/>。`
	marked := PreserveSearchCitationMarkers(raw)
	prefix, tail := SplitSearchCitationTail(marked)
	if prefix != "已确认事实见 " || tail != `[Google security notice][turn0search0]。` {
		t.Fatalf("citation split = %q / %q", prefix, tail)
	}
	resolved := ResolveSearchCitationLinks(prefix+tail, sources)
	if want := "已确认事实见 [Google security notice](https://blog.google/security/incident)。"; resolved != want {
		t.Fatalf("resolved citation = %q, want %q", resolved, want)
	}
	if got := SearchSourceLinks(sources, resolved, raw); got != "" {
		t.Fatalf("inline citation also produced fallback list: %q", got)
	}
}

func TestResolveSearchCitationLinksUsesSourceTitleForGenericLabel(t *testing.T) {
	sources := []SearchSource{{Reference: "turn0search0", Title: "Official release", URL: "https://example.com/release"}}
	got := ResolveSearchCitationLinks("见 [来源][turn0search0]。", sources)
	if want := "见 [Official release](https://example.com/release)。"; got != want {
		t.Fatalf("generic citation label = %q, want %q", got, want)
	}
}

func TestStripSearchCitationReferencesKeepsTitleStreaming(t *testing.T) {
	got := StripSearchCitationReferences("事实 [来源][turn0search0]，详情 [官方公告][turn0search1]。")
	if want := "事实 [来源][turn0search0]，详情 [官方公告][turn0search1]。"; got != want {
		t.Fatalf("stripped citation refs = %q, want %q", got, want)
	}
}

func TestSearchCitationDefinitions(t *testing.T) {
	sources := []SearchSource{{Reference: "turn0search0", URL: "https://example.com/release"}}
	if got, want := SearchCitationDefinitionBlock(sources, "[官方公告][turn0search0]"), "\n\n[turn0search0]: https://example.com/release"; got != want {
		t.Fatalf("citation definitions = %q, want %q", got, want)
	}
}

func TestSplitSearchCitationReference(t *testing.T) {
	prefix, reference, suffix, ok := SplitSearchCitationReference("前文 [标题][turn0search0] 后文")
	if !ok || prefix != "前文 " || reference != "[标题][turn0search0]" || suffix != " 后文" {
		t.Fatalf("split citation = %q / %q / %q / %v", prefix, reference, suffix, ok)
	}
}

func TestHasSearchSourcePayload(t *testing.T) {
	if !HasSearchSourcePayload(map[string]any{"v": map[string]any{"message": map[string]any{"metadata": map[string]any{"search_result_groups": []any{}}}}}) {
		t.Fatal("search result groups were not detected")
	}
	if HasSearchSourcePayload(map[string]any{"v": map[string]any{"message": map[string]any{"content": map[string]any{"parts": []any{"plain text"}}}}}) {
		t.Fatal("ordinary text event was detected as search metadata")
	}
}

func TestSearchCitationDefinitionsOnlyUseReferencedSources(t *testing.T) {
	sources := []SearchSource{
		{Reference: "turn0search1", Title: "Official release", URL: "https://example.com/release"},
		{Reference: "turn0search2", Title: "Other result", URL: "https://example.com/other"},
	}
	got := SearchCitationDefinitions(sources, `claim \ue200cite\ue202turn0search1\ue201`)
	want := "\n\n来源：\n- [Official release](https://example.com/release)"
	if got != want {
		t.Fatalf("citation definitions = %q, want %q", got, want)
	}
}

func TestExtractSearchSourcesFromContentReferencesAndSearchGroups(t *testing.T) {
	payload := map[string]any{
		"metadata": map[string]any{
			"content_references": []any{map[string]any{
				"type":         "url",
				"matched_text": "\ue200url\ue202Official\ue202turn332226search0\ue201",
				"item": map[string]any{
					"title": "Official", "url": "https://example.com/official",
				},
			}},
			"search_result_groups": []any{map[string]any{
				"entries": []any{map[string]any{
					"title": "Official", "url": "https://example.com/official",
					"ref_id": map[string]any{"turn_index": float64(332226), "ref_type": "search", "ref_index": float64(0)},
				}},
			}},
		},
	}
	sources := ExtractSearchSources(payload)
	if len(sources) != 1 || sources[0].Reference != "turn332226search0" || sources[0].URL != "https://example.com/official" {
		t.Fatalf("sources = %#v", sources)
	}
}

func TestResolveSearchCitationLinksUsesInlineMarkdown(t *testing.T) {
	sources := []SearchSource{{Reference: "turn0search1", Title: "Official", URL: "https://example.com/release"}}
	got := ResolveSearchCitationLinks("事实 [官方][turn0search1]", sources)
	if want := "事实 [官方](https://example.com/release)"; got != want {
		t.Fatalf("resolved citations = %q, want %q", got, want)
	}
}

func TestSplitSearchCitationTail(t *testing.T) {
	prefix, tail := SplitSearchCitationTail("正文。 [来源][turn0search1] 后续")
	if prefix != "正文。 " || tail != "[来源][turn0search1] 后续" {
		t.Fatalf("split = %q / %q", prefix, tail)
	}
}

func TestHasSearchCitationMarker(t *testing.T) {
	for _, text := range []string{
		"\ue200cite\ue202turn0search1\ue201",
		"\ue200url\ue202Official\ue202turn0search1\ue201",
		`<Cite refs={["turn656313news18"]}/>`,
		`ref="turn656313news18" title="Financial Times"/>`,
	} {
		if !HasSearchCitationMarker(text) {
			t.Errorf("citation marker not detected in %q", text)
		}
	}
	if !HasSearchCitationReference(`ref="turn656313news18"`) {
		t.Fatal("citation reference was not detected")
	}
	if HasSearchCitationReference("direct link https://example.com/report") {
		t.Fatal("direct URL was detected as a citation reference")
	}
}
