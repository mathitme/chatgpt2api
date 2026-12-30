package service

import "strings"

const minRepeatedGenUILineBytes = 48

// genUIStreamDeduper removes complete long lines that reappear after a
// component fallback is rendered alongside its plain text. It only activates
// for replies that contain GenUI markup, and emits ordinary first occurrences
// as soon as their text no longer matches a previously seen line.
type genUIStreamDeduper struct {
	enabled  bool
	inFence  bool
	seen     map[string]struct{}
	line     strings.Builder
	pending  strings.Builder
	matching bool
}

func newGenUIStreamDeduper() *genUIStreamDeduper {
	return &genUIStreamDeduper{seen: make(map[string]struct{})}
}

func (d *genUIStreamDeduper) Enable(previous string) {
	if d.enabled {
		return
	}
	d.enabled = true
	inFence := false
	for _, line := range strings.Split(previous, "\n") {
		trimmed := strings.TrimSpace(line)
		fenceLine := strings.HasPrefix(trimmed, "```")
		if !inFence && !fenceLine {
			d.remember(line)
		}
		if fenceLine {
			inFence = !inFence
		}
	}
	d.inFence = inFence
}

func (d *genUIStreamDeduper) Feed(text string) string {
	if !d.enabled || text == "" {
		return text
	}
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if ch == '\n' {
			line := strings.TrimSpace(d.line.String())
			inFenceLine := d.inFence
			fenceLine := strings.HasPrefix(line, "```")
			if d.matching {
				if _, duplicate := d.seen[line]; duplicate && len(line) >= minRepeatedGenUILineBytes {
					d.pending.Reset()
				} else {
					out.WriteString(d.pending.String())
					out.WriteByte('\n')
				}
			} else {
				out.WriteByte('\n')
			}
			if !inFenceLine && !fenceLine {
				d.remember(line)
			}
			if fenceLine {
				d.inFence = !d.inFence
			}
			d.line.Reset()
			d.pending.Reset()
			d.matching = false
			continue
		}

		d.line.WriteByte(ch)
		if d.matching {
			d.pending.WriteByte(ch)
			if !d.matchesSeenPrefix(strings.TrimLeft(d.pending.String(), " \t")) {
				out.WriteString(d.pending.String())
				d.pending.Reset()
				d.matching = false
			}
			continue
		}

		if !d.inFence && d.line.Len() == 1 {
			prefix := strings.TrimLeft(d.line.String(), " \t")
			if d.matchesSeenPrefix(prefix) {
				d.pending.WriteByte(ch)
				d.matching = true
				continue
			}
		}
		out.WriteByte(ch)
	}
	return out.String()
}

func (d *genUIStreamDeduper) Flush() string {
	if !d.enabled || !d.matching {
		return ""
	}
	line := strings.TrimSpace(d.line.String())
	if _, duplicate := d.seen[line]; duplicate && len(line) >= minRepeatedGenUILineBytes {
		d.pending.Reset()
		d.matching = false
		return ""
	}
	text := d.pending.String()
	d.pending.Reset()
	d.matching = false
	return text
}

func (d *genUIStreamDeduper) matchesSeenPrefix(prefix string) bool {
	if prefix == "" {
		return len(d.seen) > 0
	}
	for line := range d.seen {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

func (d *genUIStreamDeduper) remember(line string) {
	line = strings.TrimSpace(line)
	if len(line) >= minRepeatedGenUILineBytes {
		d.seen[line] = struct{}{}
	}
}
