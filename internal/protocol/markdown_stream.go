package protocol

import "strings"

// MarkdownEmphasisStreamFilter keeps an unfinished bold span out of append-only
// streams. Some clients render incomplete Markdown literally and cannot replace
// the already displayed asterisks when the closing marker arrives.
type MarkdownEmphasisStreamFilter struct {
	buf          string
	pending      strings.Builder
	marker       string
	inFence      bool
	codeTicks    int
	backslashRun int
}

func NewMarkdownEmphasisStreamFilter() *MarkdownEmphasisStreamFilter {
	return &MarkdownEmphasisStreamFilter{}
}

func (f *MarkdownEmphasisStreamFilter) Feed(chunk string) string {
	f.buf += chunk
	return f.drain(false)
}

func (f *MarkdownEmphasisStreamFilter) Flush() string {
	result := f.drain(true)
	result += f.pending.String()
	f.buf = ""
	f.pending.Reset()
	f.marker = ""
	f.inFence = false
	f.codeTicks = 0
	f.backslashRun = 0
	return result
}

func (f *MarkdownEmphasisStreamFilter) drain(eof bool) string {
	var out strings.Builder
	for len(f.buf) > 0 {
		if f.buf[0] == '`' {
			run := 1
			for run < len(f.buf) && f.buf[run] == '`' {
				run++
			}
			if run == len(f.buf) && !eof {
				break
			}
			value := f.buf[:run]
			f.write(&out, value)
			f.buf = f.buf[run:]
			if f.inFence {
				if run >= 3 {
					f.inFence = false
				}
			} else if f.codeTicks > 0 {
				if run == f.codeTicks {
					f.codeTicks = 0
				}
			} else if run >= 3 {
				f.inFence = true
			} else {
				f.codeTicks = run
			}
			continue
		}
		if f.buf[0] == '*' && !f.inFence && f.codeTicks == 0 {
			run := 1
			for run < len(f.buf) && f.buf[run] == '*' {
				run++
			}
			if run == len(f.buf) && !eof && run <= 3 {
				break
			}
			value := f.buf[:run]
			escaped := f.backslashRun%2 == 1
			f.backslashRun = 0
			f.buf = f.buf[run:]
			if !escaped && (run == 2 || run == 3) {
				if f.marker == "" {
					f.marker = value
					f.pending.WriteString(value)
				} else if value == f.marker {
					f.pending.WriteString(value)
					out.WriteString(f.pending.String())
					f.pending.Reset()
					f.marker = ""
				} else {
					f.write(&out, value)
				}
			} else {
				f.write(&out, value)
			}
			continue
		}
		f.write(&out, f.buf[:1])
		f.buf = f.buf[1:]
	}
	return out.String()
}

func (f *MarkdownEmphasisStreamFilter) write(out *strings.Builder, value string) {
	if f.marker != "" {
		f.pending.WriteString(value)
	} else {
		out.WriteString(value)
	}
	for index := len(value) - 1; index >= 0 && value[index] == '\\'; index-- {
		f.backslashRun++
	}
	if value != "" && value[len(value)-1] != '\\' {
		f.backslashRun = 0
	}
}
