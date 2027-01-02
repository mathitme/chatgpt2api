package protocol

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSanitizeHistoricalGenUIReply(t *testing.T) {
	text := `<box gap={2} align="center"> <box border radius="lg" padding={3} width="100%" align="center" gap={1}> <title size="lg">整个表示空间 \(V\)</title> <text color="secondary" size="sm">群的所有变换都作用在这个空间上</text> <box background="#DCEAFE" radius="md" padding={3} width="85%" align="center" theme="light" gap={1}> <title color="#174EA6" size="md">不变子空间 \(W\)</title> <text color="secondary" size="sm">单独拿出来，仍然是一个表示</text> </box> <text color="secondary" size="sm">\(W\) 是 \(V\) 的真子空间</text> </box> </box> ## 2. 可约…`
	want := `  整个表示空间 \(V\) 群的所有变换都作用在这个空间上  不变子空间 \(W\) 单独拿出来，仍然是一个表示  \(W\) 是 \(V\) 的真子空间   ## 2. 可约…`
	if got := SanitizeText(text); got != want {
		t.Fatalf("SanitizeText() = %q, want %q", got, want)
	}
}

func TestSanitizeGenUIListAndChart(t *testing.T) {
	list := `{#each [{name:"甲"},{name:"乙"}] as x, i}<pressable onClick={()=>select(x)} border={{size:1}}>{String(i+1).padStart(2,"0")}. {x.name}</pressable>{/each}尾`
	if got, want := SanitizeText(list), "01. 甲\n02. 乙尾"; got != want {
		t.Fatalf("list = %q, want %q", got, want)
	}
	chart := `{#each [{n:"甲",v:1}] as x}{x.n}{x.v}{/each} 后文`
	if got, want := SanitizeText(chart), " 后文"; got != want {
		t.Fatalf("chart = %q, want %q", got, want)
	}
}

func TestSanitizeGenUIAnnotationsAndMarkdownCode(t *testing.T) {
	text := "Repo: \ue200url\ue202basketikun/chatgpt2api\ue202https://github.com/basketikun/chatgpt2api\ue201 details \ue200cite\ue202turn0search0\ue201.`" +
		`{#each ["A","B"] as x}<button>{x}</button>{/each}` + "\n```html\n<box><text>keep</text></box>\n```"
	want := "Repo: [basketikun/chatgpt2api](https://github.com/basketikun/chatgpt2api) details [来源][turn0search0].`" +
		`{#each ["A","B"] as x}<button>{x}</button>{/each}` + "\n```html\n<box><text>keep</text></box>\n```"
	if got := SanitizeText(text); got != want {
		t.Fatalf("annotations and code = %q, want %q", got, want)
	}
}

func TestSanitizeGenUIEntitiesAndWidgets(t *testing.T) {
	text := "The character is from \ue200entity\ue202Invincible\ue201, details \ue200cite\ue202turn0search0\ue201. " +
		`<FollowUp label="继续回答"/><math block value="h_n=q_n\\times r_n"/>` +
		` ["people","Ada Lovelace","mathematician"]`
	want := "The character is from Invincible, details [来源][turn0search0]. 继续回答$$\nh_n=q_n\\times r_n\n$$ Ada Lovelace"
	if got := SanitizeText(text); got != want {
		t.Fatalf("entities/widgets = %q, want %q", got, want)
	}
}

func TestSanitizeKeepsLinksAndReadableBarePayloads(t *testing.T) {
	text := `<a href="https://example.com/article">原文链接</a> ` +
		"\ue200url\ue202新闻来源\ue202https://example.com/news\ue201 " +
		`{"selections":[["turn0product0","产品甲"],["turn0product1","产品乙"]]} ` +
		`["people","Ada Lovelace","数学家"]`
	want := `<a href="https://example.com/article">原文链接</a> [新闻来源](https://example.com/news) - 产品甲` +
		"\n- 产品乙 Ada Lovelace"
	if got := SanitizeText(text); got != want {
		t.Fatalf("links and payloads = %q, want %q", got, want)
	}
}

func TestSanitizeDILIndentAndEntityObject(t *testing.T) {
	text := "<box>\n    <text>标题</text>\n    <text>正文</text>\n</box> " +
		"\ue200entity\ue202{\"name\":\"Ada Lovelace\"}\ue201"
	want := "\n标题\n正文\n Ada Lovelace"
	if got := SanitizeText(text); got != want {
		t.Fatalf("indent and entity object = %q, want %q", got, want)
	}
}

func TestSanitizeLooseGenUIFragments(t *testing.T) {
	text := `12月25 color="warning">等待基本面验证
中长期 color="subtle"/>
financial district banks commercial buildings" aspectRatio="1:1" maxWidth="104px"/>
risk+"请结合最新数据")}>提交，进一步分析
1.16万text>成交额
color="success">已获谷歌官方确认
ref="turn656313news18" title="Financial Times: AI model investigation"/>
</指 +0.23%`
	want := "12月25 等待基本面验证\n中长期\n\n1.16万成交额\n已获谷歌官方确认\n[Financial Times: AI model investigation][turn656313news18]\n+0.23%"
	if got := SanitizeText(text); got != want {
		t.Fatalf("loose GenUI fragments = %q, want %q", got, want)
	}
}

func TestSanitizeInlineGenUICitationTag(t *testing.T) {
	text := `已确认。<cite refs={["turn656313news18"]} title="金融时报"/>后续分析。`
	want := `已确认。[金融时报][turn656313news18]后续分析。`
	if got := SanitizeText(text); got != want {
		t.Fatalf("citation tag = %q, want %q", got, want)
	}
}

func TestSanitizeInlineGenUILinkCitation(t *testing.T) {
	text := `据官方公告 <Link ref="turn0search0" title="谷歌安全公告"/>，事件已确认。`
	want := `据官方公告 [谷歌安全公告][turn0search0]，事件已确认。`
	if got := SanitizeText(text); got != want {
		t.Fatalf("link citation = %q, want %q", got, want)
	}
	text = `直接链接 <Link href="https://example.com/report" title="原始报告"/>。`
	want = `直接链接 [原始报告](https://example.com/report)。`
	if got := SanitizeText(text); got != want {
		t.Fatalf("link URL = %q, want %q", got, want)
	}
}

func TestSanitizeVisualElementIDMarkup(t *testing.T) {
	text := `更多销售订单<visual_element_id="e1"><escape></escape>以及后续说明</visual_element_id>。`
	if got, want := SanitizeText(text), "更多销售订单以及后续说明。"; got != want {
		t.Fatalf("visual element markup = %q, want %q", got, want)
	}
	if !HasGenUIMarkup(text) {
		t.Fatal("visual element markup was not recognized")
	}
	escapeText := `前缀<escape>保留文本</escape>后缀`
	if !HasGenUIMarkup(escapeText) {
		t.Fatal("escape markup was not recognized")
	}
	if got, want := SanitizeText(escapeText), "前缀保留文本后缀"; got != want {
		t.Fatalf("escape markup = %q, want %q", got, want)
	}
}

func TestHasGenUIMarkup(t *testing.T) {
	for _, text := range []string{
		`<badge color="success">已确认</badge>`,
		`{@body const [horizon,setHorizon] = DIL.useState("中线")}`,
		`query="image prompt" aspectRatio="1:1" maxWidth="104px"/>`,
	} {
		if !HasGenUIMarkup(text) {
			t.Errorf("HasGenUIMarkup(%q) = false, want true", text)
		}
	}
	if HasGenUIMarkup("普通 Markdown 里提到了 color 和 button 两个词。") {
		t.Fatal("ordinary prose was detected as GenUI markup")
	}
}

func TestGenUISanitizerHandlesSplitTokens(t *testing.T) {
	sanitizer := NewGenUISanitizer()
	chunks := []string{"前文{#ea", `ch ["甲","乙"] as x}<button>{x}</button>{/each}尾<te`, `xt title="继续"/>`}
	var got string
	for _, chunk := range chunks {
		got += sanitizer.Feed(chunk)
	}
	got += sanitizer.Flush()
	if want := "前文甲\n乙尾继续"; got != want {
		t.Fatalf("streamed text = %q, want %q", got, want)
	}
}

func TestGenUISanitizerPreservesSplitUTF8(t *testing.T) {
	input := "更多销售订单以及后续说明"
	sanitizer := NewGenUISanitizer()
	var got strings.Builder
	for index := 0; index < len(input); index++ {
		chunk := sanitizer.Feed(input[index : index+1])
		if !utf8.ValidString(chunk) {
			t.Fatalf("Feed emitted invalid UTF-8 after byte %d: %q", index, chunk)
		}
		got.WriteString(chunk)
	}
	tail := sanitizer.Flush()
	if !utf8.ValidString(tail) {
		t.Fatalf("Flush emitted invalid UTF-8: %q", tail)
	}
	got.WriteString(tail)
	if got.String() != input {
		t.Fatalf("streamed text = %q, want %q", got.String(), input)
	}
}

func TestGenUISanitizerPreservesUTF8AtHeldMarkerBoundary(t *testing.T) {
	cases := []struct {
		name   string
		chunks []string
	}{
		{name: "code fence", chunks: []string{"```text\n更多商品选择", "\n```"}},
		{name: "math block", chunks: []string{"\\[\n更多商品选择", "\n\\]"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sanitizer := NewGenUISanitizer()
			var got strings.Builder
			for _, chunk := range tc.chunks {
				delta := sanitizer.Feed(chunk)
				if !utf8.ValidString(delta) {
					t.Fatalf("Feed emitted invalid UTF-8: %q", delta)
				}
				got.WriteString(delta)
			}
			tail := sanitizer.Flush()
			if !utf8.ValidString(tail) {
				t.Fatalf("Flush emitted invalid UTF-8: %q", tail)
			}
			got.WriteString(tail)
			want := strings.Join(tc.chunks, "")
			if got.String() != want {
				t.Fatalf("streamed text = %q, want %q", got.String(), want)
			}
		})
	}
}

func TestGenUISanitizerPreservesMathAndPlainBraces(t *testing.T) {
	text := `$X<Y$ and {name} and {x.y} plus <Ce^{-\alpha n}`
	if got := SanitizeText(text); got != text {
		t.Fatalf("ordinary math/prose changed: %q", got)
	}
}

func TestGenUISanitizerDropsIncompleteKnownComponent(t *testing.T) {
	for text, want := range map[string]string{
		"正文 <Link ref=\"turn0search0\" title=\"来源":       "正文 ",
		"正文 <Link ref=\"turn0search0\" title=\"来源\n后续正文": "正文 后续正文",
	} {
		if got := SanitizeText(text); got != want {
			t.Fatalf("incomplete component = %q, want %q", got, want)
		}
	}
}

func TestGenUISanitizerPreservesLatexInsideGenUIBlocks(t *testing.T) {
	sanitizer := NewGenUISanitizer()
	var got strings.Builder
	for _, chunk := range []string{"<box>\n\\[\nP_{\\text{un", "knot}}(n)\\approx e^{-n/n_0}\n\\]\n\\[\nR_K(n)=\\frac{\\lambda_K(n)}{n}\n\\]\n</box>"} {
		got.WriteString(sanitizer.Feed(chunk))
	}
	got.WriteString(sanitizer.Flush())
	if !strings.Contains(got.String(), `P_{\text{unknot}}(n)`) || !strings.Contains(got.String(), `R_K(n)=\frac{\lambda_K(n)}{n}`) {
		t.Fatalf("latex inside GenUI block = %q", got.String())
	}
}

func TestGenUISanitizerExpandsBoundGenUIEach(t *testing.T) {
	text := `{@body const topics = [{name:"AI Agent",desc:"软件任务执行"},{name:"具身智能",desc:"物理世界操作"}]}<box>{#each topics as t,i}<pressable><text>{i+1}. {t.name}</text><text>{t.desc}</text></pressable>{/each}</box>`
	got := SanitizeText(text)
	if !strings.Contains(got, "1. AI Agent") || !strings.Contains(got, "软件任务执行") || !strings.Contains(got, "2. 具身智能") || !strings.Contains(got, "物理世界操作") {
		t.Fatalf("bound each output = %q", got)
	}
}

func TestSanitizeMalformedMixedCaseGenUIControls(t *testing.T) {
	text := `{@body const [horizon,setHorizon] = DIL.useState("3—12个月")}
{@body const [position,setPosition] = DIL.useState("目前有仓位，约五成")}
<radioHorizon] = DIL.useState("3—12个月")}
<radioGroup direction="col" value={horizon} onChange={setHorizon}>
短线，几天到几周
中线，3—12个月
长线，1年以上
</radioGroup>
query="Chinese commercial bank modern building financial district" aspectRatio="1:1" maxWidth="104px"/>
后续正文`
	got := SanitizeText(text)
	for _, want := range []string{"短线，几天到几周", "中线，3—12个月", "长线，1年以上", "后续正文"} {
		if !strings.Contains(got, want) {
			t.Errorf("sanitized output %q is missing %q", got, want)
		}
	}
	for _, leaked := range []string{"DIL.useState", "radioHorizon", "radioGroup", "query=", "aspectRatio", "maxWidth"} {
		if strings.Contains(got, leaked) {
			t.Errorf("sanitized output leaked %q: %q", leaked, got)
		}
	}
}

func TestGenUIDirectiveRecognition(t *testing.T) {
	for _, value := range []string{
		`{@body const [horizon,setHorizon] = DIL.useState("3—12个月")}`,
		`{#each [{name:"甲"},{name:"乙"}] as x, i}`,
	} {
		end, directive, complete := genUIDirectiveEnd(value)
		if !directive || !complete || end != len(value) {
			t.Errorf("genUIDirectiveEnd(%q) = (%d, %t, %t)", value, end, directive, complete)
		}
	}
}

func TestStreamedMalformedMixedCaseGenUIControls(t *testing.T) {
	chunks := []string{
		`前文 {@bo`, `dy const [horizon,setHorizon] = DIL.useState("3—12个月")}<radio`,
		`Group direction="col" value={horizon} onChange={setHorizon}>`,
		"\n短线，几天到几周\n中线，3—12个月\n长线，1年以上\n</radioGroup>\n",
		`query="bank building" aspectRatio="1:1" maxWidth="104px"/>`, "\n后续正文",
	}
	sanitizer := NewGenUISanitizer()
	var got strings.Builder
	for _, chunk := range chunks {
		got.WriteString(sanitizer.Feed(chunk))
	}
	got.WriteString(sanitizer.Flush())
	for _, leaked := range []string{"DIL.useState", "radioGroup", "query=", "aspectRatio", "maxWidth"} {
		if strings.Contains(got.String(), leaked) {
			t.Errorf("streamed sanitizer leaked %q: %q", leaked, got.String())
		}
	}
	if !strings.Contains(got.String(), "后续正文") {
		t.Fatalf("streamed sanitizer lost following prose: %q", got.String())
	}
}
