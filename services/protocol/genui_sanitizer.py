"""GenUI/DIL markup sanitizer.

Strips ChatGPT GenUI / DIL (Declarative Interface Language) markup that the
remote chatgpt backend sometimes embeds in assistant replies, e.g.

    {@body const [x,setX] = DIL.useState([])}
    <box border radius="xl">
      <text ...>Question?</text>
      {#each ["a","b"] as item}
        <checkbox ...>{item}</checkbox>
      {/each}
      <button onClick={() => GenUI.issueNewTurn("...")}>Go</button>
    </box>

and Unicode-PUA control sequences like ``\ue200genui\ue202ER2l\ue201`` and
``\ue200entity\ue202["product","Elevit","孕期复合维生素"]\ue201``.

Design notes:
- Streaming-friendly: ``DilSanitizer.feed(chunk)`` returns only text that can
  safely be shown now, holding back partial tag/directive/PUA/backtick
  sequences until they complete (with a size cap so malformed markup fails
  open).
- Fenced code blocks (``` ... ```) are passed through untouched.
- DIL container tags are removed but their inner content is kept; interactive
  widgets have no usable rendering in Open WebUI, so only inner text is kept.
- PUA control sequences are *not* pure markup: an ``entity`` sequence replaces
  the entity's name in the text stream and a ``genui`` math widget carries the
  only copy of the formula. Their readable payload is re-emitted (entity name /
  ``$$latex$$`` block); ``cite`` / ``image_group`` payloads are dropped. A PUA
  sequence that never closes is dropped, never leaked raw.
"""

import re

if __package__:
    from . import genui_payloads as payloads, genui_templates as templates
else:  # standalone stdin filter
    import genui_payloads as payloads
    import genui_templates as templates

MAX_HOLD = 8000  # maximum length of a partial construct
MAX_EXPANSION = 128_000  # total generated list markup per reply

# Known DIL component tag names. Anything not in this set is treated as
# ordinary inline HTML and left alone.
_DIL_TAGS = frozenset(
    'box row column grid stack card section list text title badge icon '
    'divider spacer progress markdown button checkbox radio textarea input '
    'slider select option link image img asyncimage cite elicitation '
    'elicitationsgroup followup command table table-row table-cell '
    'math equation formula latex chart callout pressable '
    'caption figcaption figure form field label note legend footnote '
    'hint tip'.split()
)
# 注意: '<' 与标签名之间不能有空格 —— '< Var(e|noise)'、'< K(n)' 这类
# 数学比较式曾被当成组件标签, 一路吞到下一个 '>' 为止(整段正文消失)。
_TAG_OPEN_RE = re.compile(r'</?([A-Za-z][A-Za-z0-9]*(?:[-_.:][A-Za-z0-9]+)*)')
_TAG_PREFIX_RE = re.compile(r'</?\s*[A-Za-z]{0,24}$')  # partial tag at buf end


class DilSanitizer:
    """Stateful streaming sanitizer. Feed chunks, take returned safe text."""

    def __init__(self):
        self._reset()

    def _reset(self):
        self.buf = ''
        self.state = 'TEXT'      # TEXT | TAG | DIRECTIVE
        self.tag_depth = 0       # bracket depth inside a tag
        self.tag_quote = None    # active quote char inside a tag
        self.dir_depth = 0       # brace depth inside a directive
        self.dir_quote = None     # active quote inside a directive
        self._directive_buf = ''  # directive text held for block bookkeeping
        self.template_depth = 0   # {#each}/{#if}/... blocks containing refs
        self.in_fence = False
        self.in_code = False     # 行内 `code`: 里面的东西一律不动
        # dynamically learned tag names: PascalCase 组件(GenUI 命名规范)或启发式
        # 判定为 DIL 的未知小写标签, 记录后其闭合标签也会被消耗——一劳永逸地
        # 覆盖未来可能出现的新组件名, 不依赖静态白名单
        self._extra_tags = set()
        # DIL 块深度: >0 时行内孤立的模板引用(如 {item})也一并丢弃
        self.dil_depth = 0
        # 换行后吞缩进: DIL 块内部换行时, 下一行的前导空格属于结构缩进,
        # 删标签后若保留会变成 Markdown 代码块(4+空格), 导致 **加粗** 与
        # \[公式\] 无法渲染——必须一并吞掉 (跨 chunk 用持久标志)
        self._swallow_indent = False
        self._swallow_expr_spacing = False
        self._tag_buf = ''     # 正在跨 chunk 解析的标签原文(取属性文字用)
        self._tail = ''        # 最近输出字符, 用于模板引用判定
        self._tag_is_close = False  # 当前 TAG 是否为闭合标签
        self._pending_each = None
        self._expansion_budget = MAX_EXPANSION

    def _scan_text(self, text, at_eof):
        out = []
        i = 0
        n = len(text)
        while i < n:
            ch = text[i]
            if self._swallow_expr_spacing and ch in ' \t.':
                i += 1
                continue
            self._swallow_expr_spacing = False
            # DIL 结构缩进吞除: 换行后且仍在 DIL 块内 → 跳过行首空格/Tab
            # (in_fence 内不吞: 围栏代码需保留原缩进)
            if self._swallow_indent and not self.in_fence:
                if ch in ' \t':
                    i += 1
                    continue
                self._swallow_indent = False  # 遇到非缩进字符, 恢复正常处理
            if self.in_code:
                out.append(ch)
                if ch == '`':
                    self.in_code = False
                i += 1
                continue
            if self.in_fence:
                if ch == '`':
                    run = 1
                    while i + run < n and text[i + run] == '`':
                        run += 1
                    if i + run >= n:
                        return ''.join(out), text[i:]  # may extend; hold back
                    out.append('`' * run)
                    if run >= 3:
                        self.in_fence = False
                    i += run
                else:
                    out.append(ch)
                    i += 1
                continue

            if ch == '`':
                run = 1
                while i + run < n and text[i + run] == '`':
                    run += 1
                if i + run >= n:
                    return ''.join(out), text[i:]
                out.append('`' * run)
                if run >= 3:
                    self.in_fence = True
                elif run == 1:
                    self.in_code = True
                i += run
                continue
            if ch == '\n':
                out.append(ch)
                i += 1
                # DIL 块内部的换行: 吞掉下一行的结构缩进 (修复删标签后
                # 4 空格缩进变成 Markdown 代码块的问题)
                if self.dil_depth > 0 or self.template_depth > 0:
                    self._swallow_indent = True
                continue
            if ch in ' \t\ue200':
                value, end = payloads.scan_annotation(text, i, at_eof, MAX_HOLD)
                if end == i:
                    return ''.join(out), text[i:]
                out.append(value)
                i = end
                continue
            if ch == '<':
                m = _TAG_OPEN_RE.match(text, i)
                if m:
                    raw_name = m.group(1)
                    name = raw_name.lower()
                    # 只在"明显不是数学/正文里的 '<'"时才当组件:
                    # 数学比较式 (\mu_i<h_i, X<Y) 里 '<' 后面跟的是变量名,
                    # 早期版本把这种也当组件吃掉过整段文本。
                    pascal = (len(raw_name) >= 2 and raw_name[0].isupper()
                              and not raw_name.isupper())
                    is_dil = (
                        name in _DIL_TAGS
                        or name in self._extra_tags
                        or pascal              # PascalCase = DIL 组件
                        or '-' in raw_name     # 自定义元素 <table-row>
                    )
                    if is_dil:
                        # 通过启发式命中的未知组件: 记录名字, 其闭合标签一并消耗
                        if name not in _DIL_TAGS:
                            self._extra_tags.add(name)
                        self.state = 'TAG'
                        self.tag_depth = 0
                        self.tag_quote = None
                        self._tag_is_close = text[i + 1] == '/'
                        # 保留已消费的 '<name' 片段: 取属性文字时要用标签名
                        self._tag_buf = text[i:m.end()]
                        return ''.join(out), text[m.end():]
                    if m.end() >= n and any(
                        t != name and t.startswith(name) for t in _DIL_TAGS
                    ):
                        # buffer ends on a partial DIL tag name; hold back
                        return ''.join(out), text[i:]
                else:
                    # no complete tag-name token; if remainder looks like a
                    # partial tag opening, hold it back for the next chunk
                    if _TAG_PREFIX_RE.match(text[i:]):
                        return ''.join(out), text[i:]
                out.append(ch)
                i += 1
                continue
            if ch in 't[{':
                prev = out[-1][-1:] if out else self._tail
            if ch == 't':
                end = payloads.scan_cite(text, i, out, prev, at_eof)
                if end == i:
                    return ''.join(out), text[i:]
                if end is not None:
                    i = end
                    continue
            if ch in '[{':
                bare = payloads.scan_bare(text, i, prev, at_eof)
                if bare is not None:
                    value, end = bare
                    if end == i:
                        return ''.join(out), text[i:]
                    out.append(value)
                    i = end
                    continue
            if ch == '{':
                orphan_end = templates.orphan_each_end(text, i)
                if orphan_end != -1:
                    if out and out[-1] == ',':
                        out.pop()
                        while out and out[-1].isspace():
                            out.pop()
                    i = orphan_end
                    continue
                if templates.DIRECTIVE_RE.match(text, i):
                    self.state = 'DIRECTIVE'
                    self.dir_depth = 1
                    self.dir_quote = None
                    self._directive_buf = text[i:i + 2]
                    return ''.join(out), text[i + 2:]
                if not at_eof and templates.DIRECTIVE_PREFIX_RE.match(text, i):
                    return ''.join(out), text[i:]
                expr = templates.expression_end(
                    text, i, in_template=self.template_depth > 0,
                    in_component=self.dil_depth > 0, prev=prev, at_eof=at_eof,
                )
                if expr is not None:
                    end, self._swallow_expr_spacing = expr
                    if end == i:
                        return ''.join(out), text[i:]
                    i = end
                    continue
            out.append(ch)
            i += 1
        return ''.join(out), ''

    def _scan_tag(self, text):
        i = 0
        n = len(text)
        while i < n:
            ch = text[i]
            if self.tag_quote:
                if ch == '\\':
                    if i + 1 == n:
                        break
                    i += 2
                    continue
                if ch == self.tag_quote:
                    self.tag_quote = None
                i += 1
                continue
            if ch in ('"', "'"):
                self.tag_quote = ch
            elif ch in ('{', '(', '['):
                self.tag_depth += 1
            elif ch in ('}', ')', ']'):
                if self.tag_depth > 0:
                    self.tag_depth -= 1
            elif ch == '\n' and not self.tag_quote and self.tag_depth == 0:
                # 组件标签不会跨行。跨行说明这里的 '<' 根本不是标签 ——
                # 典型是 LaTeX 比较式 '$n<Ce^{-\\alpha n}$' 被当成 <Ce ...>,
                # 一路吞到很远处的 '>' 为止(整段正文消失)。原样吐回去。
                self.state = 'TEXT'
                literal = self._tag_buf + text[:i + 1]
                self._tag_buf = ''
                return literal, text[i + 1:]
            elif ch == '>' and self.tag_depth == 0:
                self.state = 'TEXT'
                raw = self._tag_buf + text[:i + 1]
                self._tag_buf = ''
                # 维护 DIL 块深度: 闭合-1, 不自闭的开标签 +1
                self_close = raw.endswith('/>')
                if self._tag_is_close:
                    self.dil_depth = max(0, self.dil_depth - 1)
                elif not self_close:
                    self.dil_depth += 1
                return payloads.tag_display_text(raw), text[i + 1:]
            i += 1
        self._tag_buf += text[:i]
        return '', text[i:]

    def _finish_directive(self, raw):
        """Update template-block depth after consuming one directive."""
        body = raw[1:-1].strip()
        if re.match(r'#[ ]*(?:each|if|await|key|snippet)\b', body):
            self.template_depth += 1
        elif re.match(r'/[ ]*(?:each|if|await|key|snippet)\b', body):
            self.template_depth = max(0, self.template_depth - 1)
        if len(raw) <= MAX_HOLD:
            self._pending_each = templates.LiteralEach.parse(raw)

    def _scan_directive(self, text):
        i = 0
        n = len(text)
        while i < n:
            ch = text[i]
            if self.dir_quote:
                if ch == '\\':
                    if i + 1 == n:
                        break
                    i += 2
                    continue
                if ch == self.dir_quote:
                    self.dir_quote = None
            elif ch in ('"', "'"):
                self.dir_quote = ch
            elif ch == '{':
                self.dir_depth += 1
            elif ch == '}':
                self.dir_depth -= 1
                if self.dir_depth <= 0:
                    raw = self._directive_buf + text[:i + 1]
                    self._directive_buf = ''
                    self.dir_quote = None
                    self.state = 'TEXT'
                    self._finish_directive(raw)
                    return text[i + 1:]
            i += 1
        self._directive_buf += text[:i]
        return text[i:]

    def _prepare_each(self, at_eof):
        """Wait for a body only while it could still be a small literal list."""
        end = templates.each_body_end(self.buf[:MAX_HOLD])
        if end < 0 and len(self.buf) < MAX_HOLD and not at_eof:
            return False
        # The opener has already been consumed. Keep the real close so that
        # the normal scanner restores template depth before any following text.
        # For incomplete blocks, scan the held body as an ordinary template.
        if end >= 0:
            body = self.buf[:end]
            expanded = self._pending_each.expand(body, self._expansion_budget)
            if expanded != body:
                self._expansion_budget -= len(expanded)
                self.buf = expanded + self.buf[end:]
        self._pending_each = None
        return True

    def _drain(self, at_eof):
        """One scanner loop for both streaming chunks and the final flush."""
        safe = []
        while self.buf:
            if self._pending_each is not None and not self._prepare_each(at_eof):
                break
            before = len(self.buf)
            if self.state == 'TEXT':
                emit, self.buf = self._scan_text(self.buf, at_eof)
            elif self.state == 'TAG':
                emit, self.buf = self._scan_tag(self.buf)
            else:
                self.buf = self._scan_directive(self.buf)
                emit = ''
            if emit:
                safe.append(emit)
                self._tail = emit[-1]
            # A partial token needs another chunk. Never retry the same input.
            if len(self.buf) == before:
                break

        if len(self._tag_buf) > MAX_HOLD:
            safe.append(self._tag_buf)
            self._tag_buf = ''
            self.state = 'TEXT'
        if len(self._directive_buf) > MAX_HOLD:
            self._directive_buf = ''
            self.state = 'TEXT'
        if len(self.buf) > MAX_HOLD:
            safe.append(self.buf)
            self.buf = ''
        return ''.join(safe)

    def feed(self, chunk):
        """Feed a raw chunk and return text safe to display now."""
        self.buf += chunk
        return self._drain(at_eof=False)

    def flush(self):
        """Finish a reply, preserving ordinary text and incomplete comparisons."""
        out = self._drain(at_eof=True)
        if self.state == 'TAG':
            out += self._tag_buf
        if self.state != 'DIRECTIVE':
            out += self.buf
        self._reset()
        return out


def tidy_blank_lines(text):
    """压缩空行: 围栏代码外最多保留一个空行。

    删标签会留下结构性空行(GenUI 的 <box>/<row> 一层层嵌套), 正文里本来
    只有一行的内容会变成隔了三四行, 读起来很散。只在完整文本上做(流式
    阶段拿不到全局), 围栏代码块内不动。
    """
    if not isinstance(text, str) or '\n\n\n' not in text:
        return text
    out = []
    fence = False
    run = 0
    for line in text.split('\n'):
        if line.lstrip().startswith('```'):
            fence = not fence
        if not fence and not line.strip():
            run += 1
            if run > 1:  # 段落之间最多留一个空行(Markdown 语义等价, 观感更紧凑)
                continue
        else:
            run = 0
        out.append(line)
    return '\n'.join(out)


def sanitize_text(text):
    """Sanitize a complete (non-streaming) text."""
    text = str(text or "")
    s = DilSanitizer()
    return tidy_blank_lines(s.feed(text) + s.flush())


if __name__ == '__main__':
    import sys
    data = sys.stdin.read()
    sys.stdout.write(sanitize_text(data))
