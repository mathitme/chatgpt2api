package protocol

import "testing"

func TestMarkdownEmphasisStreamFilterHoldsIncompleteBold(t *testing.T) {
	filter := NewMarkdownEmphasisStreamFilter()
	if got := filter.Feed("前文 **重要"); got != "前文 " {
		t.Fatalf("first delta = %q", got)
	}
	if got := filter.Feed("信息**，后文"); got != "**重要信息**，后文" {
		t.Fatalf("completed bold delta = %q", got)
	}
}

func TestMarkdownEmphasisStreamFilterPreservesCodeAsterisks(t *testing.T) {
	filter := NewMarkdownEmphasisStreamFilter()
	if got := filter.Feed("`**literal**` **bold**"); got != "`**literal**` " {
		t.Fatalf("code and incomplete bold = %q", got)
	}
	if got := filter.Flush(); got != "**bold**" {
		t.Fatalf("completed bold at EOF = %q", got)
	}
}

func TestMarkdownEmphasisStreamFilterFlushesUnclosedBold(t *testing.T) {
	filter := NewMarkdownEmphasisStreamFilter()
	if got := filter.Feed("**未完成"); got != "" {
		t.Fatalf("incomplete delta = %q", got)
	}
	if got := filter.Flush(); got != "**未完成" {
		t.Fatalf("flush = %q", got)
	}
}
