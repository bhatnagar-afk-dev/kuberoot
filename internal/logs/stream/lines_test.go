package stream

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func readAll(t *testing.T, in string) []string {
	t.Helper()
	lr := newLineReader(strings.NewReader(in))
	var out []string
	for {
		raw, cut, ok, err := lr.next()
		if ok {
			_, text := parse(raw, cut)
			out = append(out, text)
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatal(err)
			}
			return out
		}
	}
}

func TestSplitLines(t *testing.T) {
	got := readAll(t, "a\nb\r\n\nlast without newline")
	want := []string{"a", "b", "", "last without newline"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("lines = %q", got)
	}
	if got := readAll(t, ""); len(got) != 0 {
		t.Fatalf("empty input gave %q", got)
	}
}

func TestLongLine(t *testing.T) {
	long := strings.Repeat("x", MaxLine+prefixRoom+5000)
	got := readAll(t, long+"\nnext\n")
	if len(got) != 2 || got[1] != "next" {
		t.Fatalf("got %d lines", len(got))
	}
	want := strings.Repeat("x", MaxLine) + "… [5040 bytes truncated]"
	if got[0] != want {
		t.Fatalf("long line = %d bytes ending %q", len(got[0]), got[0][len(got[0])-30:])
	}

	// A cut inside a multi-byte character drops the whole character.
	multi := strings.Repeat("x", MaxLine-1) + "é" + "tail"
	_, text := parse([]byte(multi), 0)
	if !strings.HasPrefix(text, strings.Repeat("x", MaxLine-1)+"…") || !strings.HasSuffix(text, "[6 bytes truncated]") {
		t.Fatalf("cut = %q", text[MaxLine-5:])
	}
}

func TestParse(t *testing.T) {
	ts := "2026-12-25T10:00:00.123456789Z"
	for _, tc := range []struct {
		in, text string
		time     bool
	}{
		{ts + " hello", "hello", true},
		{ts + " \x1b[31mred\x1b[0m and \x1b]0;title\x07plain", "red and plain", true},
		{ts + " bad \xff utf8", "bad \uFFFD utf8", true},
		{ts + " cr\r", "cr", true},
		{"no timestamp here", "no timestamp here", false},
		{ts, ts, false}, // no space: not a prefix
	} {
		got, text := parse([]byte(tc.in), 0)
		if text != tc.text || got.IsZero() == tc.time {
			t.Errorf("parse(%q) = %v %q", tc.in, got, text)
		}
		if tc.time && !got.Equal(time.Date(2026, 12, 25, 10, 0, 0, 123456789, time.UTC)) {
			t.Errorf("time = %v", got)
		}
	}
}
