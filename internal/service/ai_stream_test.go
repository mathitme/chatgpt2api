package service

import (
	"fmt"
	"strings"
	"testing"
)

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

func TestSearchStreamVisibleDeltaKeepsChunkAfterCitationRewrite(t *testing.T) {
	clean := "前文 [来源][turn0search0]"
	raw := "前文 <Cite refs={[\"turn0search0\"]}/> 后续正文"
	next, delta := searchStreamVisibleDelta(raw, clean, " 后续正文")
	if next == "" || delta != " 后续正文" {
		t.Fatalf("search stream delta = %q / %q", next, delta)
	}
}

func TestGenUIStreamDeduperDropsRepeatedLongLine(t *testing.T) {
	line := "This complete explanation is repeated after its rendered GenUI fallback and should only appear once."
	deduper := newGenUIStreamDeduper()
	deduper.Enable(line + "\n")

	got := deduper.Feed(line[:19])
	got += deduper.Feed(line[19:] + "\n")
	got += deduper.Feed("A fresh paragraph follows.")
	got += deduper.Flush()
	if want := "A fresh paragraph follows."; got != want {
		t.Fatalf("GenUI dedupe = %q, want %q", got, want)
	}
}

func TestGenUIStreamDeduperKeepsDifferentLine(t *testing.T) {
	line := "This complete explanation is repeated after its rendered GenUI fallback and should only appear once."
	different := line + " The ending differs."
	deduper := newGenUIStreamDeduper()
	deduper.Enable(line + "\n")

	got := deduper.Feed(different + "\n")
	if want := different + "\n"; got != want {
		t.Fatalf("GenUI dedupe = %q, want %q", got, want)
	}
}

func TestGenUIStreamDeduperIsInactiveUntilEnabled(t *testing.T) {
	deduper := newGenUIStreamDeduper()
	input := "a repeated line stays untouched while GenUI is absent\n"
	if got := deduper.Feed(input); got != input {
		t.Fatalf("inactive GenUI dedupe = %q, want %q", got, input)
	}
}

func TestGenUIStreamDeduperKeepsRepeatedCodeLines(t *testing.T) {
	line := "This complete explanation is repeated after its rendered GenUI fallback and should only appear once."
	code := "```text\n" + line + "\n```\n"
	deduper := newGenUIStreamDeduper()
	deduper.Enable(code)
	if got := deduper.Feed(code); got != code {
		t.Fatalf("GenUI dedupe changed fenced code: %q", got)
	}
}

func TestDedupeInternalRepeatedOverlap(t *testing.T) {
	text := "前文说明这一段需要保留。\n\n这是被重复插入的完整段落，应该只保留一次。 这是被重复插入的完整段落，应该只保留一次。\n\n后续内容。"
	want := "前文说明这一段需要保留。\n\n这是被重复插入的完整段落，应该只保留一次。\n\n后续内容。"
	if got := dedupeInternalRepeatedOverlap(text); got != want {
		t.Fatalf("internal overlap dedupe = %q, want %q", got, want)
	}
}

func TestDedupeInternalRepeatedLongSnapshotSection(t *testing.T) {
	var section strings.Builder
	for index := 0; index < 180; index++ {
		section.WriteString(fmt.Sprintf("第%03d阶段证据记录包含不同编号和完整事实。", index))
	}
	paragraph := section.String()
	input := "前文。\n\n" + paragraph + "\n\n" + paragraph + "\n\n后文。"
	want := "前文。\n\n" + paragraph + "\n\n后文。"
	if got := dedupeInternalRepeatedOverlap(input); got != want {
		t.Fatalf("long internal overlap length = %d, want %d", len(got), len(want))
	}
}

func TestDedupeAdjacentLongParagraphs(t *testing.T) {
	paragraph := "这是一段在上游流中重复出现的较长说明，应该只保留一个版本。"
	input := paragraph + "\n\n" + paragraph + "\n\n后续说明。"
	want := paragraph + "\n\n后续说明。"
	if got := dedupeAdjacentParagraphs(input); got != want {
		t.Fatalf("adjacent paragraph dedupe = %q, want %q", got, want)
	}
}
