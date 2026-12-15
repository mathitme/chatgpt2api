"""Regression tests for chunk boundaries in generated assistant markup."""

import unittest

from services.protocol.genui_sanitizer import MAX_HOLD, DilSanitizer, sanitize_text

CHART = '{#each [{n:"甲",v:1}] as x}{x.n}{x.v}{/each}'
LIST = (
    '{#each [{name:"甲"},{name:"乙"}] as x, i}'
    '<pressable onClick={()=>select(x)} border={{size:1}}>'
    '{String(i+1).padStart(2,"0")}. {x.name}</pressable>{/each}'
)
ROWS = '01. 甲\n02. 乙'


def streamed(chunks):
    scanner = DilSanitizer()
    return ''.join(scanner.feed(chunk) for chunk in chunks) + scanner.flush()


class GenUIStreamTests(unittest.TestCase):
    def assert_chunks(self, text, expected):
        self.assertEqual(sanitize_text(text), expected)
        self.assertEqual(streamed(text), expected)
        for cut in range(1, len(text)):
            with self.subTest(cut=cut):
                self.assertEqual(streamed([text[:cut], text[cut:]]), expected)

    def test_chart_does_not_recapture_or_consume_following_text(self):
        self.assert_chunks('前文' + CHART + ' 后文 {name} test', '前文 后文 {name} test')
        self.assert_chunks(CHART + '<text>标题</text>尾巴<', '标题尾巴<')

    def test_adjacent_blocks_keep_order_and_template_scope(self):
        self.assert_chunks(CHART + LIST + CHART + '。', ROWS + '。')
        self.assert_chunks('{#if ok}' + CHART + '{internal}{/if} {literal}', ' {literal}')

    def test_list_does_not_hold_the_next_incomplete_token(self):
        scanner = DilSanitizer()
        self.assertEqual(scanner.feed('开头' + LIST + '正文<te'), '开头' + ROWS + '正文')
        self.assertEqual(scanner.feed('xt>末尾</text>'), '末尾')
        self.assertEqual(scanner.flush(), '')

    def test_list_and_partial_annotation(self):
        self.assert_chunks(LIST + ' \ue200entity\ue202["people","Ada"]\ue201。', ROWS + ' Ada。')
        self.assert_chunks(LIST + '\ue200unfinished', ROWS)
        self.assert_chunks('来源 \ue200cite\ue202turn0search0\ue201。', '来源。')

    def test_literal_quotes_split_after_backslash(self):
        self.assert_chunks(
            r'{#each ["A\"B","C"] as x}<button title="">{x}</button>{/each}尾',
            'A"B\nC尾',
        )

    def test_dynamic_and_nested_templates(self):
        self.assert_chunks('{#each entries as x}<row>{i+1}. {x.name}</row>{/each}尾', '尾')
        self.assert_chunks(
            '{#each ["A","B"] as x}<row>{x}{#each entries as y}{y}{/each}</row>{/each}尾',
            'A\nB尾',
        )

    def test_code_and_math_are_literal(self):
        text = '`' + LIST + '`\n```html\n' + LIST + '\n```\n$X<Y$ and {x.y}'
        self.assert_chunks(text, text)

    def test_unclosed_list_keeps_readable_text_and_drops_template_at_eof(self):
        scanner = DilSanitizer()
        self.assertEqual(scanner.feed('前文{#each [1] as item}<text>{item}</text>尾句'), '前文')
        self.assertEqual(scanner.flush(), '尾句')
        self.assertEqual(scanner.flush(), '')
        self.assertEqual(scanner.feed('{literal}'), '{literal}')

    def test_unclosed_list_cannot_hold_unbounded_prose(self):
        scanner = DilSanitizer()
        self.assertEqual(scanner.feed('{#each [1] as item}{item}'), '')
        prose = '文' * MAX_HOLD
        self.assertEqual(scanner.feed(prose), prose)
        self.assertEqual(scanner.feed('结尾{/each}' + LIST), '结尾' + ROWS)
        self.assertEqual(scanner.flush(), '')

    def test_large_padding_request_does_not_block_following_prose(self):
        text = '{#each ["A"] as x,i}<row>{String(i+1).padStart(999999999)} {x}</row>{/each}尾'
        self.assert_chunks(text, '1 A尾')

    def test_large_list_falls_back_to_template_without_blocking_next_list(self):
        opening = '{#each [' + ','.join(['"x"'] * 200) + '] as x}'
        label = '文' * 700
        self.assertEqual(
            streamed([opening, '<row>{x}' + label + '</row>{/each}', LIST]), label + ROWS
        )

    def test_caption_and_self_closing_attributes(self):
        self.assert_chunks('<caption>标题</caption><button label="继续"/>{x}', '\n\n*标题*\n\n继续{x}')
