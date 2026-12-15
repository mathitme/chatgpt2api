"""Display text for GenUI component attributes, annotations and bare widgets."""

import json
import re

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

# --- 引用标 ---------------------------------------------------
# 上游只用 turn token 指代来源: <Cite refs={["turn0search1",...]}/> 或 PUA
# \ue200cite\ue202turn0search1\ue201。**URL 不在文本流里**(ChatGPT 在服务端把
# token 解析成来源卡片), 所以这里能保留的只有序号。裸 token(上游自己把 PUA
# 外壳吞掉时会明文漏出)统一转成 [n] 标记, 至少能看出这句有出处。
EMIT_CITE_MARKERS = True
_CITE_TAGS = frozenset(('cite', 'cites', 'citation', 'citations', 'source', 'sources'))
_CITE_TOKEN_RE = re.compile(r'turn\d+[A-Za-z]*(\d+)')
# 跨 chunk 的部分 token('t','tu','turn','turn0sea'): 先 hold, 别把前半截放出去
_CITE_TAIL_RE = re.compile(r't(?:u(?:r(?:n(?:\d+[A-Za-z]{0,12}\d*)?)?)?)?\Z')

# --- 裸 widget 载荷 -------------------------------------------
# 上游把 PUA 外壳吞掉后, 会把组件载荷当明文留在流里, 例如
#   ["turn0search1","Canon SELPHY CP1500",{"render_as":"hero","description":"…"}]
#   {"query":["soap bar"],"aspect_ratio":"16:9"}
#   {"selections":[["turn0product0","RTX 4060 Ti 16GB"], …]}
# 这些是纯结构数据, 正文里看着就是代码汤。按严格签名还原成可读文字/丢弃。
_PAYLOAD_HOLD_MAX = 2000  # widget 载荷最长 hold 这么多字符, 超了当普通文本放行
_BARE_MAX_KEYS = frozenset(('layout', 'aspect_ratio', 'query', 'num_per_query',
                            'render_as'))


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
    self_close = raw.endswith('/>')
    is_close = raw.startswith('</')
    m = _TAG_NAME_RE.match(raw)
    name = m.group(1).lower() if m else ''
    if name == 'caption' and not self_close:
        return '*\n\n' if is_close else '\n\n*'
    if is_close:
        return ''
    if name in _CITE_TAGS:
        # 引用组件: 文字是渲染出来的来源卡片, 只有 refs 里的 turn token 可留
        return _cite_markers(raw)
    attrs = {k.lower(): v for k, v in _ATTR_RE.findall(raw)}
    keys = _ATTR_TEXT_KEYS if self_close else _ATTR_HEAD_KEYS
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


def scan_bare(text, i, prev, at_eof):
    """Return (replacement, end), (empty, i) to wait, or None for normal text."""
    if _BARE_SIG_RE.match(text, i):
        end = _balanced_end(text, i)
        if end == -1:
            if len(text) - i <= _PAYLOAD_HOLD_MAX and not at_eof:
                return '', i
        else:
            replacement = bare_payload_text(text[i:end + 1])
            if replacement is not None:
                return replacement, end + 1
    elif not at_eof and _is_bare_sig_prefix(text[i:]):
        return '', i
    if text[i] == '[':
        entity = _BARE_ENTITY_RE.match(text, i)
        if entity and (entity[1] in _ENTITY_TYPES or '_' in entity[1]):
            name = _unescape_once(entity[2]).strip()
            if name:
                return name, entity.end()
        if not at_eof and len(text) - i <= _BARE_HOLD_MAX and prev != '\\':
            tail = text[i:]
            if ']' not in tail and '\n' not in tail:
                return '', i
    return None


def scan_cite(text, i, out, prev, at_eof):
    """Convert a bare turn token, including optional enclosing brackets."""
    if not EMIT_CITE_MARKERS or (prev.isascii() and prev.isalnum()):
        return None
    match = _CITE_TOKEN_RE.match(text, i)
    if not match:
        return i if not at_eof and _CITE_TAIL_RE.match(text, i) else None
    end = match.end()
    if end == len(text) and not at_eof:
        return i
    if end < len(text) and text[end].isascii() and text[end].isalnum():
        return i if not at_eof and _CITE_TAIL_RE.match(text, i) else None
    while out and out[-1] == '[' and text.startswith(']', end):
        out.pop()
        end += 1
    out.append(f'[{int(match[1]) + 1}]')
    return end


def scan_annotation(text, i, at_eof, limit):
    """Keep a space before a chip unless it vanishes before punctuation."""
    start = i
    while start < len(text) and text[start] in ' \t':
        start += 1
    spaces = text[i:start]
    if start == len(text):
        return (spaces, start) if at_eof else ('', i)
    if text[start] != '\ue200':
        return spaces, start
    end = text.find('\ue201', start + 1)
    if end == -1:
        # Never print the raw contents of a broken control sequence.
        if at_eof or len(text) - i > limit:
            return spaces, len(text)
        return '', i
    label = pua_display_text(text[start + 1:end])
    if spaces and not label:
        if end + 1 == len(text) and not at_eof and len(text) - i <= limit:
            return '', i
        if end + 1 < len(text) and text[end + 1] in '.,;:!?，。；：！？':
            spaces = ''
    return spaces + label, end + 1
