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

import ast
import json
import re

# Known DIL component tag names. Anything not in this set is treated as
# ordinary inline HTML and left alone.
_DIL_TAGS = frozenset(
    'box row column grid stack card section list text title badge icon '
    'divider spacer progress markdown button checkbox radio textarea input '
    'slider select option link image img asyncimage cite elicitation '
    'elicitationsgroup followup command table table-row table-cell '
    'math equation formula latex chart callout pressable '
    # 018: 图表/表单类小写组件(patch 015 的白名单漏掉, 曾把标签原文漏到正文里)
    'caption figcaption figure form field label note legend footnote '
    'hint tip'.split()
)
# 注意: '<' 与标签名之间不能有空格 —— '< Var(e|noise)'、'< K(n)' 这类
# 数学比较式曾被当成组件标签, 一路吞到下一个 '>' 为止(整段正文消失)。
_TAG_OPEN_RE = re.compile(r'</?([A-Za-z][A-Za-z0-9]*(?:[-_.:][A-Za-z0-9]+)*)')
_TAG_PREFIX_RE = re.compile(r'</?\s*[A-Za-z]{0,24}$')  # partial tag at buf end
# 只认真实的 GenUI/Svelte 指令关键字。曾经用 '{[@#/]' 一条通配, 结果把
# LaTeX/集合写法 'A = {# Orb (α∘σ²) = 2}' 当指令删掉。
_DIRECTIVE_RE = re.compile(
    r'\{[@#/]:?\s*(?:body|html|const|debug|render|attach|spread|style|'
    r'each|if|await|key|snippet|else|then|catch|finally)\b')
# A directive keyword may be split across streaming chunks. Hold a short
# brace-plus-word prefix so `{#e` cannot leak before the next chunk proves that
# it is `{#each ...}`.
_DIRECTIVE_PREFIX_RE = re.compile(r'\{[@#/]:?\s*[A-Za-z]{0,24}$')
# Svelte/DIL template expressions inside a block. The old `{word}` check
# missed property references such as `{x.n}`, which then leaked into replies.
_TEMPLATE_EXPR_RE = re.compile(
    r'\{\s*[A-Za-z_$][\w$]*(?:\s*(?:\.|\?\.)\s*[A-Za-z_$][\w$]*)+\s*\}'
)
_TEMPLATE_EXPR_PREFIX_RE = re.compile(
    r'\{\s*[A-Za-z_$][\w$]*(?:\s*(?:\.|\?\.)?\s*[A-Za-z_$][\w$]*)?'
    r'\s*(?:\.|\?\.)?\s*$'
)
# GenUI formatting expressions can appear before the first component tag, for
# example ``{String(i+1).padStart(2,"0")}``, or inside a repeated row as
# ``{i+1}``. The expression cannot be rendered by a plain Markdown client.
# Keep the expression single-line and brace-free so ordinary prose/LaTeX is
# not consumed across a paragraph.
_GENUI_EXPR_RE = re.compile(r'\{\s*[A-Za-z_$][^{}\n]*\}')
_GENUI_INLINE_EXPR_RE = re.compile(
    r'\{\s*[A-Za-z_$][^{}\n]*(?:[().+\-*/?:]|=>)[^{}\n]*\}'
)
_GENUI_INLINE_EXPR_PREFIX_RE = re.compile(
    r'\{\s*[A-Za-z_$][^{}\n]*$'
)
_INDEX_EXPR_RE = re.compile(r'\b(?:i|idx|index)\s*\+\s*1\b', re.IGNORECASE)


def _is_index_expression(raw):
    """Whether a template expression is a generated list index."""
    inner = raw.strip()[1:-1]
    return bool(
        _INDEX_EXPR_RE.search(inner)
        or re.search(r'\b(?:i|idx|index)\b', inner, re.IGNORECASE)
        and re.search(r'\b(?:String|Number)\s*\(', inner)
    )


def _is_genui_inline_expression(raw):
    """Recognize generated index formatting without eating ordinary prose."""
    inner = raw.strip()[1:-1].strip()
    return _is_index_expression(raw) or bool(
        re.match(r'^(?:String|Number|Boolean|Math)\s*\(', inner)
        and re.search(r'[.)]', inner)
    )


def _braced_end(text, start):
    """Return the end of a JavaScript brace expression, or -1."""
    depth = 0
    quote = None
    i = start
    while i < len(text):
        ch = text[i]
        if quote:
            if ch == '\\':
                i += 2
                continue
            if ch == quote:
                quote = None
        elif ch in ('"', "'"):
            quote = ch
        elif ch == '{':
            depth += 1
        elif ch == '}':
            depth -= 1
            if depth == 0:
                return i + 1
        i += 1
    return -1


def _each_blocks(text):
    """Yield ``(start, end, opening, body)`` for balanced each blocks."""
    search_from = 0
    while True:
        opening_start = text.find('{#each', search_from)
        if opening_start < 0:
            return
        opening_end = _braced_end(text, opening_start)
        if opening_end < 0:
            return
        depth = 1
        cursor = opening_end
        closing_start = -1
        while depth:
            next_open = text.find('{#each', cursor)
            next_close = text.find('{/each', cursor)
            if next_close < 0:
                return
            if next_open >= 0 and next_open < next_close:
                token_end = _braced_end(text, next_open)
                if token_end < 0:
                    return
                depth += 1
                cursor = token_end
            else:
                closing_start = next_close
                token_end = _braced_end(text, next_close)
                if token_end < 0:
                    return
                depth -= 1
                cursor = token_end
        yield opening_start, cursor, text[opening_start:opening_end], text[opening_end:closing_start]
        search_from = cursor


def _literal_each_items(opening):
    """Parse the small literal arrays used by generated GenUI lists."""
    match = re.match(r'\{#each\s+(.*?)\s+as\s+([A-Za-z_$][\w$]*)(?:\s*,\s*([A-Za-z_$][\w$]*))?', opening, re.S)
    if not match:
        return None
    source = match.group(1).strip()
    if not source.startswith('[') or not source.endswith(']'):
        return None
    try:
        return ast.literal_eval(source)
    except (SyntaxError, ValueError):
        # GenUI commonly emits JavaScript object literals with unquoted keys.
        normalized = re.sub(r'([\[{,]\s*)([A-Za-z_$][\w$]*)\s*:', r"\1'\2':", source)
        try:
            return ast.literal_eval(normalized)
        except (SyntaxError, ValueError):
            return None


def _each_expression_value(expression, item, index, alias, index_alias):
    expression = expression.strip()
    if re.search(r'\b(?:String|Number)\s*\(', expression) and re.search(
        rf'\b{re.escape(index_alias or "i")}\s*\+\s*1\b', expression
    ):
        value = str(index + 1)
        width = re.search(r'padStart\s*\(\s*(\d+)', expression)
        return value.zfill(int(width.group(1))) if width else value
    if index_alias and re.fullmatch(rf'{re.escape(index_alias)}\s*\+\s*1', expression):
        return str(index + 1)
    if re.fullmatch(rf'{re.escape(index_alias or "i")}', expression):
        return str(index)
    prefix = re.match(rf'{re.escape(alias)}((?:\.[A-Za-z_$][\w$]*)*)$', expression)
    if not prefix:
        return ''
    value = item
    for key in prefix.group(1).split('.')[1:]:
        if isinstance(value, dict):
            value = value.get(key, '')
        else:
            value = ''
    if isinstance(value, (dict, list)):
        return ''
    return str(value) if value is not None else ''


def _expand_each_lists(text):
    """Expand literal GenUI lists so their readable rows survive sanitizing."""
    while True:
        block = next(_each_blocks(text), None)
        if not block:
            return text
        start, end, opening, body = block
        items = _literal_each_items(opening)
        # Data visualizations use the same each syntax but have no readable
        # list rows. Only expand blocks that actually render list-like widgets.
        if not isinstance(items, (list, tuple)) or not re.search(
            r'<(?:pressable|button|row|list-item|li)\b', body, re.I
        ):
            return text
        match = re.match(r'\{#each\s+.*?\s+as\s+([A-Za-z_$][\w$]*)(?:\s*,\s*([A-Za-z_$][\w$]*))?', opening, re.S)
        if not match:
            return text
        alias, index_alias = match.group(1), match.group(2)

        def replace_expression(expression_match):
            expression = expression_match.group(1)
            value = _each_expression_value(
                expression, item, item_index, alias, index_alias
            )
            # Leave component attribute expressions intact. The tag scanner
            # will consume them; replacing them here would damage nested
            # objects such as ``border={{size: 1}}``.
            known = (
                re.match(rf'^{re.escape(alias)}(?:\.|$)', expression.strip())
                or re.match(r'^(?:i|idx|index)\s*(?:\+|$)', expression.strip())
                or (index_alias and re.match(rf'^{re.escape(index_alias)}(?:\s|\+|$)', expression.strip()))
                or re.match(r'^(?:String|Number)\s*\(', expression.strip())
            )
            return value if known else expression_match.group(0)

        rows = []
        for item_index, item in enumerate(items):
            row = re.sub(r'\{([^{}\n]*)\}', replace_expression, body)
            rows.append(row)
        text = text[:start] + '\n'.join(rows) + text[end:]

MAX_HOLD = 8000  # fail-open cap for never-closing constructs

_PUA_SEP = '\ue202'
_MATH_WIDGET_KEY = 'math_block_widget_always_prefetch_v2'
_MATH_TAGS = frozenset(('math', 'equation', 'formula', 'latex'))
_ATTR_RE = re.compile(r'([A-Za-z_:][-\w:.]*)\s*=\s*"([^"]*)"')
# 属性的可见文字优先级: GenUI 组件常把正文放在属性里而非 inner text
_ATTR_TEXT_KEYS = ('label', 'caption', 'alt', 'value', 'content', 'message', 'title', 'text')
_ATTR_HEAD_KEYS = ('message', 'title')  # 非自闭标签只取标题/提示语, 避免与 inner text 重复
_TAG_NAME_RE = re.compile(r'</?\s*([A-Za-z][\w:.-]*)')
_JSON_ESC_RE = re.compile(r'\\(.)')

# 裸载荷: 上游有时把 entity 的 PUA 外壳吞掉, 只剩 ["type","名字","说明"] 明文。
# 只在"已知实体类型 + 3 个字符串"这种很窄的形态上动手, 免得误伤普通数组/JSON。
_ENTITY_TYPES = frozenset('''
people company stock software database book product brand journal organization
academic_paper academic_field disease medication drug medicine mobile_phone
dataset vehicle machine_learning_model ai_model paper historical_event food
city exam athlete article mathematical_object math_conjecture topological_space
point_of_interest medical_device clinical_study bacteria virus sports_event
place movie game person location event object technology app film tv_show
known_celebrity mathematician knot computer_vision_model other'''.split())
# 2 元素(payload 只有类型+名字)与 3 元素(类型+名字+说明)都存在
_BARE_ENTITY_RE = re.compile(
    r'\[\s*"([a-z][a-z0-9_]{0,40})"\s*,\s*"((?:[^"\\]|\\.)*)"\s*'
    r'(?:,\s*"(?:[^"\\]|\\.)*"\s*)?\]')
_BARE_HOLD_MAX = 400  # 未闭合 '[' 最多 hold 这么多字符, 超了就当普通文本放行

# --- 引用标 (patch 018) ---------------------------------------------------
# 上游只用 turn token 指代来源: <Cite refs={["turn0search1",...]}/> 或 PUA
# \ue200cite\ue202turn0search1\ue201。**URL 不在文本流里**(ChatGPT 在服务端把
# token 解析成来源卡片), 所以这里能保留的只有序号。裸 token(上游自己把 PUA
# 外壳吞掉时会明文漏出)统一转成 [n] 标记, 至少能看出这句有出处。
EMIT_CITE_MARKERS = True
_CITE_TAGS = frozenset(('cite', 'cites', 'citation', 'citations', 'source', 'sources'))
_CITE_TOKEN_RE = re.compile(r'turn\d+[A-Za-z]*(\d+)')
# 跨 chunk 的部分 token('t','tu','turn','turn0sea'): 先 hold, 别把前半截放出去
_CITE_TAIL_RE = re.compile(r't(?:u(?:r(?:n(?:\d+[A-Za-z]{0,12}\d*)?)?)?)?\Z')

# --- 裸 widget 载荷 (patch 018) -------------------------------------------
# 上游把 PUA 外壳吞掉后, 会把组件载荷当明文留在流里, 例如
#   ["turn0search1","Canon SELPHY CP1500",{"render_as":"hero","description":"…"}]
#   {"query":["soap bar"],"aspect_ratio":"16:9"}
#   {"selections":[["turn0product0","RTX 4060 Ti 16GB"], …]}
# 这些是纯结构数据, 正文里看着就是代码汤。按严格签名还原成可读文字/丢弃。
_PAYLOAD_HOLD_MAX = 2000  # widget 载荷最长 hold 这么多字符, 超了当普通文本放行
_BARE_MAX_KEYS = frozenset(('layout', 'aspect_ratio', 'query', 'num_per_query',
                            'render_as', 'num_per_query'))


def _balanced_end(text, i, limit=_PAYLOAD_HOLD_MAX):
    """从 text[i] 的 '['/'{' 起找配对的闭合位置; 找不到返回 -1。"""
    open_ch = text[i]
    close_ch = ']' if open_ch == '[' else '}'
    depth = 0
    quote = None
    k = i
    n = min(len(text), i + limit)
    while k < n:
        ch = text[k]
        if quote:
            if ch == '\\':
                k += 2
                continue
            if ch == quote:
                quote = None
        elif ch in '"\'':
            quote = ch
        elif ch in '[{':
            depth += 1
        elif ch in ']}':
            depth -= 1
            if depth == 0:
                return k if ch == close_ch else -1
        k += 1
    return -1


def _orphan_each_end(text, i):
    """Find a leaked ``each`` object-array tail without its opening marker."""
    n = len(text)
    pos = i
    while pos < n and text[pos] == '{':
        depth = 0
        quote = None
        k = pos
        while k < n:
            ch = text[k]
            if quote:
                if ch == '\\':
                    k += 2
                    continue
                if ch == quote:
                    quote = None
            elif ch in ('"', "'"):
                quote = ch
            elif ch == '{':
                depth += 1
            elif ch == '}':
                depth -= 1
                if depth == 0:
                    k += 1
                    break
            k += 1
        if depth or quote:
            return -1
        pos = k
        while pos < n and text[pos].isspace():
            pos += 1
        if pos < n and text[pos] == ',':
            pos += 1
            while pos < n and text[pos].isspace():
                pos += 1
            continue
        tail = re.match(r'\]\s+as\s+[A-Za-z_$][\w$]*\s*\}', text[pos:])
        return pos + tail.end() if tail else -1
    return -1


def bare_payload_text(raw):
    """裸 widget 载荷 -> 可读 Markdown。不像载荷就返回 None(保持原样)。

    只认很窄的签名, 免得把用户要的 JSON 示例/正文里的数组也吃掉。
    """
    s = raw.strip()
    if not s or s[0] not in '[{':
        return None
    try:
        data = json.loads(s)
    except Exception:
        return None

    if isinstance(data, list):
        # 卡片/商品卡: ["turn0search1", "标题", {"render_as":…, "description":…}]
        if (len(data) >= 2 and isinstance(data[0], str)
                and _CITE_TOKEN_RE.fullmatch(data[0])):
            title = data[1].strip() if isinstance(data[1], str) else ''
            desc = ''
            for extra in data[2:]:
                if isinstance(extra, dict) and isinstance(extra.get('description'), str):
                    desc = extra['description'].strip()
                    break
            if not title:
                return ''
            return '**' + title + '**' + (('\n\n' + desc) if desc else '')
        return None

    if isinstance(data, dict):
        # 商品选择器: {"selections":[["turn0product0","RTX 4060 Ti 16GB"], …]}
        if 'selections' in data:
            names = []
            for pair in data.get('selections') or []:
                if isinstance(pair, list) and len(pair) >= 2 and isinstance(pair[1], str):
                    name = pair[1].strip()
                    if name:
                        names.append(name)
            return '\n'.join('- ' + x for x in names) if names else None
        # 纯图片检索参数: {"layout":…,"query":[…],"aspect_ratio":…} — 无可读文字
        keys = set(data)
        if 'query' in keys and keys <= _BARE_MAX_KEYS:
            q = data.get('query')
            if isinstance(q, list) and all(isinstance(x, str) for x in q):
                return ''
    return None


# 只有这些前缀才可能是载荷, 避免在每个 '{'/'[' 上做 JSON 尝试
_BARE_SIG_STARTS = tuple('["' + t for t in sorted(_ENTITY_TYPES)) + (
    '[', '[\"turn', '{"selections"', '{"query"', '{"layout"',
)


def _is_bare_sig_prefix(s):
    """s 是否是某个载荷签名的前缀(跨 chunk 时先 hold, 否则前半截漏出去就回不来了)。"""
    return any(sig.startswith(s) for sig in _BARE_SIG_STARTS)


_BARE_SIG_RE = re.compile(
    r'\[(?:"turn\d|\s*"(?:' + '|'.join(sorted(_ENTITY_TYPES)) + r')")'
    r'|\{"(?:selections|query|layout)"')


def _unescape_once(text):
    """JSON 二次转义的 LaTeX: ``\\\\frac`` -> ``\\frac``."""
    return _JSON_ESC_RE.sub(r'\1', text)


def _cite_markers(raw):
    """``<Cite refs={["turn0search1","turn0search2"]}/>`` -> ``[1][2]``."""
    if not EMIT_CITE_MARKERS or not isinstance(raw, str):
        return ''
    out = []
    for m in _CITE_TOKEN_RE.finditer(raw):
        idx = int(m.group(1)) + 1
        if not out or out[-1] != idx:
            out.append(idx)
    return ''.join(f'[{i}]' for i in out)


def tag_display_text(raw):
    """文字写在属性里的组件标签 -> 可见文字(否则返回 '')。

    上游 GenUI 有时不给 inner text, 只给属性:
    ``<math block value="h_n=q_n\\\\times r_n"/>``、``<FollowUp label="…"/>``。
    这类标签删掉就什么都没了, 所以把属性里的可见文字捞出来。
    """
    if not isinstance(raw, str):
        return ''
    closing = raw.rstrip().endswith('/>')
    attrs = {k.lower(): v for k, v in _ATTR_RE.findall(raw)}
    m = _TAG_NAME_RE.match(raw)
    name = m.group(1).lower() if m else ''
    if name in _CITE_TAGS:
        # 引用组件: 文字是渲染出来的来源卡片, 只有 refs 里的 turn token 可留
        return _cite_markers(raw)
    keys = _ATTR_TEXT_KEYS if closing else _ATTR_HEAD_KEYS
    for key in keys:
        val = attrs.get(key)
        if not val or not val.strip():
            continue
        val = val.strip()
        if name in _MATH_TAGS and key in ('value', 'content'):
            return '$$\n' + _unescape_once(val) + '\n$$'
        return val
    return ''


def pua_display_text(payload):
    """Visible text carried by a PUA control sequence payload.

    ``\ue200 <kind> \ue202 <payload> \ue201`` sequences are *not* pure markup:
    for ``entity`` the payload contains the words the ChatGPT UI renders as a
    chip (``["people","Jason Cantarella","American mathematician"]``) — the
    entity token *replaces* the name in the text stream, so dropping the whole
    sequence deletes real text (symptom: ``- `` bullets with nothing after the
    dash). For ``genui`` math widgets the payload is the only copy of the
    formula. So: emit the readable part, drop the rest.

    - ``entity``:   emit second JSON element (the display name)
    - ``genui`` math widget: emit the LaTeX in a ``$$`` block
    - ``cite`` / ``image_group`` / anything else: nothing displayable
    """
    kind, _, rest = payload.partition(_PUA_SEP)
    kind = kind.strip()
    if kind == 'entity':
        try:
            data = json.loads(rest)
        except Exception:
            m = re.search(r'"((?:[^"\\]|\\.)*)"\s*,\s*"((?:[^"\\]|\\.)*)"', rest)
            if m:
                return m.group(2).strip()
            # Older upstream responses carried the already-rendered entity
            # label directly instead of JSON.
            return rest.strip()
        if isinstance(data, list) and len(data) >= 2 and isinstance(data[1], str):
            return data[1].strip()
        if isinstance(data, dict):
            for key in ('name', 'title', 'text'):
                if isinstance(data.get(key), str):
                    return data[key].strip()
        return ''
    if kind == 'url':
        parts = [part.strip() for part in rest.split(_PUA_SEP)]
        label = parts[0] if parts else ''
        url = parts[1] if len(parts) > 1 else ''
        if label and url.startswith(('http://', 'https://')):
            return f'{label} ({url})'
        return label or url
    if kind == 'cite':
        for part in rest.split(_PUA_SEP):
            value = part.strip()
            if value and not re.fullmatch(r'turn\d+\w*', value, re.IGNORECASE) and not value.lower().startswith(('source', 'sources')):
                return value
        return ''
    if kind == 'genui':
        try:
            data = json.loads(rest)
        except Exception:
            return ''
        widget = data.get(_MATH_WIDGET_KEY) if isinstance(data, dict) else None
        latex = widget.get('content') if isinstance(widget, dict) else None
        if isinstance(latex, str) and latex.strip():
            return '$$\n' + latex.strip() + '\n$$'
    return ''


class DilSanitizer:
    """Stateful streaming sanitizer. Feed chunks, take returned safe text."""

    def __init__(self):
        self.buf = ''
        self.state = 'TEXT'      # TEXT | TAG | PUA | DIRECTIVE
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
        # Literal each blocks are buffered during streaming so their readable
        # items can be expanded before template expressions are discarded.
        self._each_capture = None
        self._each_capture_depth = 0

    # -- scanners ---------------------------------------------------------

    def _scan_each_capture(self, text, at_eof=False):
        """Buffer a literal each block until its closing directive arrives."""
        self._each_capture += text
        block = next(_each_blocks(self._each_capture), None)
        if not block:
            return '', ''
        start, end, _opening, _body = block
        if start:
            # The capture always starts at an each directive. Keep unrelated
            # prefix text safe in case a malformed upstream patch got here.
            return '', ''
        captured = self._each_capture[:end]
        remainder = self._each_capture[end:]
        self._each_capture = None
        self._each_capture_depth = 0
        self.template_depth = max(0, self.template_depth - 1)
        expanded = _expand_each_lists(captured)
        return self._scan_text(expanded + remainder, at_eof=at_eof)

    def _scan_text(self, text, at_eof=False):
        if self._each_capture is not None:
            return self._scan_each_capture(text, at_eof)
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
            if ch == '\ue200':
                self.state = 'PUA'
                return ''.join(out), text[i + 1:]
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
            if ch == 't' and EMIT_CITE_MARKERS:
                # 裸 cite token(上游吞掉 PUA 外壳后明文漏出) -> [n]
                m4 = _CITE_TOKEN_RE.match(text, i)
                prev_ch = out[-1] if out else (self._tail[-1:] or '')
                if m4 and (prev_ch.isascii() and prev_ch.isalnum()):
                    m4 = None  # 'return0search1' 这种: token 前面必须是词边界
                if m4:
                    end = m4.end()
                    if end >= n and not at_eof:
                        return ''.join(out), text[i:]  # 序号可能还没收完
                    if end < n and text[end].isascii() and text[end].isalnum():
                        # 还在 token 中间(正则回溯出的半个 token, 如 'turn856448s')
                        return ''.join(out), text[i:]
                    marker = '[' + str(int(m4.group(1)) + 1) + ']'
                    # 上游常自带一层方括号: '[turn856448search5]' —— 直接替换
                    # 会变成 '[[6]]', 所以把能配对的外层括号一起吃掉的
                    lead = 0
                    j = len(out) - 1
                    while j >= 0 and out[j] == '[':
                        lead += 1
                        j -= 1
                    tail = 0
                    k = end
                    while k < n and text[k] == ']':
                        tail += 1
                        k += 1
                    eat = min(lead, tail)
                    for _ in range(eat):
                        out.pop()
                    out.append(marker)
                    i = end + eat
                    continue
                if _CITE_TAIL_RE.match(text, i):
                    return ''.join(out), text[i:]  # 跨 chunk 的部分 token
                out.append(ch)
                i += 1
                continue
            if ch == '[' or ch == '{':
                # 裸 widget 载荷: 只在签名匹配时尝试, 命中则整段替换/丢弃
                if not _BARE_SIG_RE.match(text, i) and not at_eof:
                    if _is_bare_sig_prefix(text[i:]):
                        return ''.join(out), text[i:]  # 签名还没收完
                if _BARE_SIG_RE.match(text, i):
                    end = _balanced_end(text, i)
                    if end == -1:
                        if len(text) - i <= _PAYLOAD_HOLD_MAX and not at_eof:
                            return ''.join(out), text[i:]  # 等载荷收完
                    else:
                        rep = bare_payload_text(text[i:end + 1])
                        if rep is not None:
                            out.append(rep)
                            i = end + 1
                            continue
            if ch == '[':
                m3 = _BARE_ENTITY_RE.match(text, i)
                if m3 and (m3.group(1) in _ENTITY_TYPES or '_' in m3.group(1)):
                    name = _unescape_once(m3.group(2)).strip()
                    if name:
                        out.append(name)
                        i = m3.end()
                        continue
                tail = text[i:]
                if len(tail) <= _BARE_HOLD_MAX and ']' not in tail and '\n' not in tail:
                    # 可能是跨 chunk 的 entity 载荷 —— 等闭合的 ']' 再判断。
                    # 逐个字符喂进来时 '[' / '["' / '["peo' 都会走到这里, 必须
                    # 一起 hold, 否则前半段先漏出去、后半段就再也拼不回来了。
                    # 有长度上限, 真遇到不配对的 '[' 也只是延迟最多 400 字符。
                    prev = (out[-1] if out else self._tail[-1:]) or ''
                    if prev != '\\':  # 别拦 LaTeX 的 \[ 显示公式
                        return ''.join(out), tail
            if ch == '{':
                # 某些增量响应丢了 `{#each` 的开头，只留下对象数组尾巴
                # `,{n:...}] as x}`；把这段结构代码和其模板引用一起吃掉。
                orphan_end = _orphan_each_end(text, i)
                if orphan_end != -1:
                    if out and out[-1] == ',':
                        out.pop()
                        while out and out[-1] in ' \t':
                            out.pop()
                    i = orphan_end
                    while True:
                        whitespace = re.match(r'\s*', text[i:])
                        i += whitespace.end()
                        expr = _TEMPLATE_EXPR_RE.match(text[i:])
                        if not expr:
                            break
                        i += expr.end()
                    continue
                if _DIRECTIVE_RE.match(text, i):
                    self.state = 'DIRECTIVE'
                    # The opening `{` and `#`/`/` have been consumed here, so
                    # start at depth one. This prevents an object literal in
                    # `{#each [{n: ...}] as x}` from ending the directive early.
                    self.dir_depth = 1
                    self.dir_quote = None
                    self._directive_buf = text[i:i + 2]
                    return ''.join(out), text[i + 2:]
                if not at_eof and _DIRECTIVE_PREFIX_RE.match(text[i:]):
                    return ''.join(out), text[i:]
                # Formatting/index expressions can be emitted before a
                # component or at top level. They are implementation details,
                # so remove them even when no enclosing each block survives.
                inline_expr = _GENUI_INLINE_EXPR_RE.match(text, i)
                if inline_expr and _is_genui_inline_expression(inline_expr.group(0)):
                    is_index = _is_index_expression(inline_expr.group(0))
                    i = inline_expr.end()
                    if is_index:
                        while i < n and text[i] in ' \t.':
                            i += 1
                        self._swallow_expr_spacing = True
                    continue
                if not at_eof and _GENUI_INLINE_EXPR_PREFIX_RE.match(text[i:]):
                    return ''.join(out), text[i:]
                if self.dil_depth > 0 or self.template_depth > 0:
                    # DIL/template blocks contain rendering expressions, not
                    # user prose. Cover both `{item}`, `{i+1}`, and chart
                    # fields such as `{x.n}` / `{x.v}`; adjacent expressions
                    # are valid too.
                    m2 = _GENUI_EXPR_RE.match(text[i:])
                    if not m2:
                        m2 = _TEMPLATE_EXPR_RE.match(text[i:])
                    if not m2:
                        m2 = re.match(r'\{\s*[A-Za-z_$][\w$]*\s*\}', text[i:])
                    if m2:
                        # The regex already includes the closing brace. A
                        # complete expression at the end of a chunk is safe to
                        # consume; only the separate prefix rule below needs to
                        # wait for another chunk.
                        prev = (out[-1] if out else self._tail[-1:]) or ''
                        end = i + m2.end()
                        nxt = text[end] if end < n else ''
                        if self.template_depth > 0 or (
                            (not prev or prev in ' \t\n')
                            and (not nxt or nxt in ' \t\n<{')
                        ):
                            is_index = _is_index_expression(m2.group(0))
                            i = end
                            if is_index:
                                while i < n and text[i] in ' \t.':
                                    i += 1
                                self._swallow_expr_spacing = True
                            elif nxt in ' \t':
                                j = i
                                while j < n and text[j] in ' \t':
                                    j += 1
                                i = j
                            continue
                    if self.template_depth > 0 and not at_eof:
                        # A property expression can itself be split as
                        # `{x`, `{x.`, `{x.n}` across deltas. Hold its prefix;
                        # otherwise the prefix is already visible when `}`
                        # arrives and cannot be retracted.
                        if _TEMPLATE_EXPR_PREFIX_RE.match(text[i:]):
                            return ''.join(out), text[i:]
                if i + 1 >= n:
                    return ''.join(out), text[i:]  # lone '{' at buffer end
                out.append(ch)
                i += 1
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
                    i = min(i + 2, n)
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
                self_close = i > 0 and text[i - 1] == '/'
                if self._tag_is_close:
                    self.dil_depth = max(0, self.dil_depth - 1)
                elif not self_close:
                    self.dil_depth += 1
                return self._tag_emit(raw, self._tag_is_close, self_close), text[i + 1:]
            i += 1
        self._tag_buf += text[:i]
        return '', ''

    def _tag_emit(self, raw, is_close, self_close):
        """组件标签 -> 要写进正文的 Markdown(默认空字符串)."""
        m = _TAG_NAME_RE.match(raw)
        name = m.group(1).lower() if m else ''
        if name == 'caption' and not self_close:
            # 图注/表注/小字注释: ChatGPT 里是一行居中的次要说明文字,
            # Markdown 没有居中语义, 用斜体独立段落最接近
            return '*\n\n' if is_close else '\n\n*'
        if is_close:
            return ''
        return tag_display_text(raw)

    def _finish_directive(self, raw):
        """Update template-block depth after consuming one directive."""
        body = raw[1:-1].strip() if raw.startswith('{') and raw.endswith('}') else raw.strip()
        if re.match(r'#[ ]*(?:each|if|await|key|snippet)\b', body):
            self.template_depth += 1
        elif re.match(r'/[ ]*(?:each|if|await|key|snippet)\b', body):
            self.template_depth = max(0, self.template_depth - 1)
        if re.match(r'#[ ]*each\b', body) and isinstance(_literal_each_items(raw), (list, tuple)):
            self._each_capture = raw
            self._each_capture_depth = 1

    def _scan_directive(self, text):
        i = 0
        n = len(text)
        while i < n:
            ch = text[i]
            if self.dir_quote:
                if ch == '\\':
                    i = min(i + 2, n)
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
        return ''

    def _scan_pua(self, text):
        # NOTE: unlike TAG/DIRECTIVE the payload must survive across chunks —
        # it carries the text we want to re-emit (entity name / math block),
        # so hold the whole buffer until the closing \ue201 arrives.
        i = text.find('\ue201')
        if i == -1:
            return '', text
        self.state = 'TEXT'
        return pua_display_text(text[:i]), text[i + 1:]

    # -- public API ------------------------------------------------------

    def feed(self, chunk):
        """Feed a raw chunk; return text safe to display now."""
        self.buf += chunk
        safe = []
        while self.buf:
            before = len(self.buf)
            if self.state == 'TEXT':
                emit, self.buf = self._scan_text(self.buf)
                safe.append(emit)
            elif self.state == 'TAG':
                emit, self.buf = self._scan_tag(self.buf)
                safe.append(emit)
            elif self.state == 'DIRECTIVE':
                self.buf = self._scan_directive(self.buf)
            elif self.state == 'PUA':
                emit, self.buf = self._scan_pua(self.buf)
                safe.append(emit)
            if len(self.buf) == before:
                break
        if len(self._tag_buf) > MAX_HOLD:
            # 一个迟迟不闭合的 '<': 当普通文本吐回去, 别把后面的正文吞掉
            safe.append(self._tag_buf)
            self._tag_buf = ''
            self.state = 'TEXT'
        if len(self.buf) > MAX_HOLD:
            # malformed markup: fail open — but never leak a raw PUA payload
            if self.state != 'PUA':
                safe.append(self.buf)
            self.buf = ''
            self.state = 'TEXT'
        out = ''.join(safe)
        if out:
            self._tail = (self._tail + out)[-2:]
        return out

    def flush(self):
        """Flush everything remaining (end of stream)."""
        # a PUA payload that never closed is pure control data: drop it;
        # 一个没闭合的 '<' 更可能是数学/正文, 原样吐回去
        if self.state == 'PUA':
            out = ''
        elif self.state == 'TAG':
            out = self._tag_buf + self.buf
        elif self.state == 'TEXT':
            # 重扫一遍: 结尾被 hold 的完整结构(如裸 cite token)要正常转换,
            # 真正拼不出来的残片再原样吐出
            emit, rest = self._scan_text(self.buf, at_eof=True)
            out = emit + rest
        else:
            out = self.buf
        self.buf = ''
        self.state = 'TEXT'
        self.in_fence = False
        self.in_code = False
        self._swallow_indent = False
        self._swallow_expr_spacing = False
        self._tag_buf = ''
        self._directive_buf = ''
        self.dir_quote = None
        if self._each_capture is not None:
            # An incomplete generated list has no reliable readable rows. Drop
            # its held UI structure at EOF instead of leaking template syntax.
            self._each_capture = None
            self._each_capture_depth = 0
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
    text = _expand_each_lists(str(text or ""))
    s = DilSanitizer()
    return tidy_blank_lines(s.feed(text) + s.flush())


if __name__ == '__main__':
    import sys
    data = sys.stdin.read()
    sys.stdout.write(sanitize_text(data))
