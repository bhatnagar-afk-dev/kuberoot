package stream

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"
)

// MaxLine is the longest line kept, in bytes; longer lines are cut and end
// with a note saying how much was cut.
const MaxLine = 16 << 10

// prefixRoom is room for the timestamp the kubelet puts before each line
// ("2006-01-02T15:04:05.999999999Z ").
const prefixRoom = 40

// lineReader splits a log into lines without ever holding more than one
// line, cut to MaxLine, in memory.
type lineReader struct {
	r   *bufio.Reader
	buf []byte
}

func newLineReader(r io.Reader) *lineReader {
	return &lineReader{r: bufio.NewReaderSize(r, 64<<10)}
}

// buffered reports whether another line may be ready without blocking.
func (lr *lineReader) buffered() bool { return lr.r.Buffered() > 0 }

// next returns the next line without its line ending, and how many bytes of
// it were not kept. ok is false when nothing was read; err is the reason
// reading stopped (io.EOF at the end).
func (lr *lineReader) next() (line []byte, cut int, ok bool, err error) {
	lr.buf = lr.buf[:0]
	limit := MaxLine + prefixRoom
	total := 0
	for {
		chunk, rerr := lr.r.ReadSlice('\n')
		total += len(chunk)
		if room := limit - len(lr.buf); room > 0 {
			lr.buf = append(lr.buf, chunk[:min(room, len(chunk))]...)
		}
		if errors.Is(rerr, bufio.ErrBufferFull) {
			continue
		}
		if rerr != nil && total == 0 {
			return nil, 0, false, rerr
		}
		// Drop the '\n' from what was read and, unless the line was cut
		// before it, from what was kept. parse removes a '\r'.
		end := 0
		if rerr == nil {
			end = 1
		}
		kept := len(lr.buf)
		if kept == total {
			kept -= end
		}
		return lr.buf[:kept], total - end - kept, true, rerr
	}
}

// parse splits off the kubelet's timestamp and cleans the text: invalid
// UTF-8 is replaced, ANSI escape sequences and a trailing '\r' are removed,
// and text longer than MaxLine is cut with a note.
func parse(raw []byte, cut int) (time.Time, string) {
	var t time.Time
	if i := bytes.IndexByte(raw, ' '); i > 0 && i <= prefixRoom {
		if ts, err := time.Parse(time.RFC3339Nano, string(raw[:i])); err == nil {
			t, raw = ts, raw[i+1:]
		}
	}
	if len(raw) > MaxLine {
		cut += len(raw) - MaxLine
		raw = raw[:MaxLine]
	}
	if cut > 0 && len(raw) > 0 {
		// Do not leave half a character at the end.
		j := len(raw) - 1
		for j > 0 && j > len(raw)-utf8.UTFMax && !utf8.RuneStart(raw[j]) {
			j--
		}
		if !utf8.FullRune(raw[j:]) {
			cut += len(raw) - j
			raw = raw[:j]
		}
	}
	raw = bytes.TrimSuffix(raw, []byte{'\r'})
	text := stripANSI(raw)
	if !utf8.ValidString(text) {
		text = strings.ToValidUTF8(text, "\uFFFD")
	}
	if cut > 0 {
		text += fmt.Sprintf("… [%d bytes truncated]", cut)
	}
	return t, text
}

// stripANSI removes ANSI escape sequences (colours, cursor moves, titles),
// so search matches what is shown.
func stripANSI(b []byte) string {
	i := bytes.IndexByte(b, 0x1b)
	if i < 0 {
		return string(b)
	}
	var out strings.Builder
	out.Grow(len(b))
	for i >= 0 {
		out.Write(b[:i])
		b = skipEscape(b[i:])
		i = bytes.IndexByte(b, 0x1b)
	}
	out.Write(b)
	return out.String()
}

// skipEscape returns b after the escape sequence it starts with.
func skipEscape(b []byte) []byte {
	if len(b) < 2 {
		return nil
	}
	switch b[1] {
	case '[': // CSI: parameters, then a final byte in 0x40–0x7e
		for j := 2; j < len(b); j++ {
			if b[j] >= 0x40 && b[j] <= 0x7e {
				return b[j+1:]
			}
		}
		return nil
	case ']': // OSC: ends with BEL or ESC \
		for j := 2; j < len(b); j++ {
			if b[j] == 0x07 {
				return b[j+1:]
			}
			if b[j] == 0x1b && j+1 < len(b) && b[j+1] == '\\' {
				return b[j+2:]
			}
		}
		return nil
	default: // two-byte sequences
		return b[2:]
	}
}
