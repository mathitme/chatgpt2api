"""Parse DIL template directives and render small literal lists.

The caller consumes each opening directive once. Only the body can be
expanded. Its closing directive is still processed by the stream scanner.
"""

from __future__ import annotations

import ast
import re
from dataclasses import dataclass

# 只认真实的 GenUI/Svelte 指令关键字。曾经用 '{[@#/]' 一条通配, 结果把
# LaTeX/集合写法 'A = {# Orb (α∘σ²) = 2}' 当指令删掉。
DIRECTIVE_RE = re.compile(
    r'\{[@#/]:?\s*(?:body|html|const|debug|render|attach|spread|style|'
    r'each|if|await|key|snippet|else|then|catch|finally)\b')
# A directive keyword may be split across streaming chunks. Hold a short
# brace-plus-word prefix so `{#e` cannot leak before the next chunk proves that
# it is `{#each ...}`.
DIRECTIVE_PREFIX_RE = re.compile(r'\{[@#/]:?\s*[A-Za-z]{0,24}$')
# Svelte/DIL template expressions inside a block. The old `{word}` check
# missed property references such as `{x.n}`, which then leaked into replies.
_TEMPLATE_EXPR_RE = re.compile(
    r'\{\s*[A-Za-z_$][\w$]*(?:\s*(?:\.|\?\.)\s*[A-Za-z_$][\w$]*)+\s*\}'
)
# GenUI formatting expressions can appear before the first component tag, for
# example ``{String(i+1).padStart(2,"0")}``, or inside a repeated row as
# ``{i+1}``. The expression cannot be rendered by a plain Markdown client.
# Keep the expression single-line and brace-free so ordinary prose/LaTeX is
# not consumed across a paragraph.
_GENUI_EXPR_RE = re.compile(r'\{\s*[A-Za-z_$][^{}\n]*\}')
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


def orphan_each_end(text, i):
    """Find a leaked object-array tail without its opening marker."""
    pos = i
    while pos < len(text) and text[pos] == '{':
        pos = _braced_end(text, pos)
        if pos < 0:
            return -1
        while pos < len(text) and text[pos].isspace():
            pos += 1
        if pos < len(text) and text[pos] == ',':
            pos += 1
            while pos < len(text) and text[pos].isspace():
                pos += 1
            continue
        tail = re.match(r'\]\s+as\s+[A-Za-z_$][\w$]*\s*\}', text[pos:])
        if not tail:
            return -1
        pos += tail.end()
        while True:
            while pos < len(text) and text[pos].isspace():
                pos += 1
            expr = _TEMPLATE_EXPR_RE.match(text, pos)
            if not expr:
                return pos
            pos = expr.end()
    return -1


_LITERAL_EACH = re.compile(
    r'\{#each\s+(\[.*\])\s+as\s+([A-Za-z_$][\w$]*)(?:\s*,\s*([A-Za-z_$][\w$]*))?', re.S
)
_EACH_MARKER = re.compile(r'\{([#/])\s*each\b')
_LIST_WIDGET = re.compile(r'<(?:pressable|button|row|list-item|li)\b', re.I)


@dataclass
class LiteralEach:
    items: list
    alias: str
    index_alias: str | None

    @classmethod
    def parse(cls, opening):
        match = _LITERAL_EACH.match(opening)
        if not match:
            return None
        source, alias, index_alias = match.groups()
        try:
            items = ast.literal_eval(source)
        except (SyntaxError, ValueError, RecursionError):
            # GenUI often uses JavaScript objects with unquoted keys.
            source = re.sub(r'([\[{,]\s*)([A-Za-z_$][\w$]*)\s*:', r"\1'\2':", source)
            try:
                items = ast.literal_eval(source)
            except (SyntaxError, ValueError, RecursionError):
                return None
        if isinstance(items, list):
            return cls(items, alias, index_alias)
        return None

    def expand(self, body, budget):
        """Return the original template body for charts or excessive expansion."""
        if not _LIST_WIDGET.search(body) or len(body) * len(self.items) > budget:
            return body
        rows = []
        for index, item in enumerate(self.items):
            def replace(match):
                value = _each_expression_value(match[1], item, index, self.alias, self.index_alias)
                # Keep unknown expressions intact, especially tag attributes
                # containing JavaScript object literals.
                return match[0] if value is None else value

            row = re.sub(r'\{([^{}\n]*)\}', replace, body)
            budget -= len(row) + 1
            if budget < 0:
                return body
            rows.append(row)
        return '\n'.join(rows)


def each_body_end(text):
    """Locate the start of the matching close, skipping nested directives."""
    if '{/' not in text:
        return -1
    depth = 1
    cursor = 0
    while marker := _EACH_MARKER.search(text, cursor):
        cursor = _braced_end(text, marker.start())
        if cursor < 0:
            break
        depth += 1 if marker[1] == '#' else -1
        if not depth:
            return marker.start()
    return -1


def _each_expression_value(expression, item, index, alias, index_alias):
    expression = expression.strip()
    if re.search(r'\b(?:String|Number)\s*\(', expression) and re.search(
        rf'\b{re.escape(index_alias or "i")}\s*\+\s*1\b', expression
    ):
        value = str(index + 1)
        width = re.search(r'padStart\s*\(\s*(\d+)', expression)
        return value.zfill(int(width[1])) if width and len(width[1]) <= 2 else value
    if index_alias and re.fullmatch(rf'{re.escape(index_alias)}\s*\+\s*1', expression):
        return str(index + 1)
    if re.fullmatch(rf'{re.escape(index_alias or "i")}', expression):
        return str(index)
    prefix = re.match(rf'{re.escape(alias)}((?:\.[A-Za-z_$][\w$]*)*)$', expression)
    if not prefix:
        return None
    value = item
    for key in prefix.group(1).split('.')[1:]:
        if isinstance(value, dict):
            value = value.get(key, '')
        else:
            value = ''
    if isinstance(value, (dict, list)):
        return ''
    return str(value) if value is not None else ''


def expression_end(text, i, *, in_template, in_component, prev, at_eof):
    """Return (next position, is_index), or (i, False) for a partial expression."""
    expr = _GENUI_EXPR_RE.match(text, i)
    if expr and _is_genui_inline_expression(expr[0]):
        return expr.end(), _is_index_expression(expr[0])
    if not at_eof and _GENUI_INLINE_EXPR_PREFIX_RE.match(text, i):
        return i, False
    if expr and (in_template or in_component):
        end = expr.end()
        if in_template or (
            (not prev or prev.isspace())
            and (end == len(text) or text[end] in ' \t\n<{')
        ):
            while end < len(text) and text[end] in ' \t':
                end += 1
            return end, False
    if not at_eof and i + 1 == len(text):
        return i, False
    return None
