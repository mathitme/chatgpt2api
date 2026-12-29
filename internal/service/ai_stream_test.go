package service

import "testing"

func TestDedupeVisibleDeltaRemovesOverlappingSnapshot(t *testing.T) {
	previous := "判断A股最近几周的表现，最重要的不是看指数涨了还是跌了，而是要看三个问题："
	delta := "要看三个问题：上涨有没有持续性"
	if got, want := dedupeVisibleDelta(previous, delta), "上涨有没有持续性"; got != want {
		t.Fatalf("dedupeVisibleDelta() = %q, want %q", got, want)
	}
}

func TestDedupeVisibleDeltaKeepsShortNaturalOverlap(t *testing.T) {
	if got, want := dedupeVisibleDelta("上一段结尾abc", "abc和后续内容"), "abc和后续内容"; got != want {
		t.Fatalf("dedupeVisibleDelta() = %q, want %q", got, want)
	}
}
