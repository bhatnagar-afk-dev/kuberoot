package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"kuberoot.in/kuberoot/internal/logs"
)

func newStore(t *testing.T, opts Options) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "s"), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func lines(n, from int) []Record {
	recs := make([]Record, n)
	for i := range recs {
		recs[i] = Record{Source: (from + i) % 3, Time: time.Unix(1700000000, int64(from+i)).UTC(), Text: fmt.Sprintf("line %d", from+i)}
	}
	return recs
}

func appendN(t *testing.T, s *Store, n int) {
	t.Helper()
	_, total := s.Bounds()
	for done := 0; done < n; done += 100 {
		if _, err := s.Append(lines(min(100, n-done), int(total)+done)); err != nil {
			t.Fatal(err)
		}
	}
}

func seqs(p logs.Page) []uint64 {
	out := make([]uint64, len(p.Lines))
	for i, l := range p.Lines {
		out[i] = l.Seq
	}
	return out
}

func checkRun(t *testing.T, p logs.Page, from uint64, n int) {
	t.Helper()
	if len(p.Lines) != n {
		t.Fatalf("got %d lines, want %d", len(p.Lines), n)
	}
	for i, l := range p.Lines {
		want := from + uint64(i)
		if l.Seq != want || l.Text != fmt.Sprintf("line %d", want) || l.Source != int(want%3) || !l.Time.Equal(time.Unix(1700000000, int64(want))) {
			t.Fatalf("line %d = %+v, want seq %d", i, l, want)
		}
	}
}

func TestReadAcrossSegments(t *testing.T) {
	// Small segments: each holds a few hundred lines, so reads cross
	// segment and index boundaries.
	s := newStore(t, Options{SegmentBytes: 4 << 10, MaxBytes: 1 << 30})
	appendN(t, s, 5000)
	if len(s.segs) < 5 {
		t.Fatalf("only %d segments", len(s.segs))
	}
	first, total := s.Bounds()
	if first != 0 || total != 5000 {
		t.Fatalf("bounds = %d, %d", first, total)
	}
	for _, tc := range []struct {
		from  uint64
		count int
		start uint64
		n     int
		atS   bool
		atE   bool
	}{
		{0, 10, 0, 10, true, false},
		{255, 3, 255, 3, false, false},
		{1000, 2000, 1000, 2000, false, false},
		{4990, 100, 4990, 10, false, true},
		{6000, 10, 5000, 0, false, true},
		{2999, -2000, 1000, 2000, false, false},
		{5, -100, 0, 6, true, false},
		{10000, -3, 4997, 3, false, true},
		{100, 0, 5000, 0, false, true},
	} {
		p, err := s.Read(tc.from, tc.count)
		if err != nil {
			t.Fatal(err)
		}
		checkRun(t, p, tc.start, tc.n)
		if p.AtStart != tc.atS || p.AtEnd != tc.atE {
			t.Errorf("Read(%d, %d): atStart %v atEnd %v, want %v %v", tc.from, tc.count, p.AtStart, p.AtEnd, tc.atS, tc.atE)
		}
	}
}

func TestReadWhileWriting(t *testing.T) {
	s := newStore(t, Options{})
	for i := range 10 {
		appendN(t, s, 7)
		p, err := s.Read(0, 1000)
		if err != nil {
			t.Fatal(err)
		}
		checkRun(t, p, 0, 7*(i+1))
	}
}

func TestCapDropsOldestSegment(t *testing.T) {
	s := newStore(t, Options{SegmentBytes: 4 << 10, MaxBytes: 16 << 10})
	s.Mark(0, logs.MarkerRestarted) // before line 0: dropped with it
	appendN(t, s, 10)
	m := s.Mark(1, logs.MarkerResumed)
	appendN(t, s, 20000)
	first, total := s.Bounds()
	if total != 20010 || first == 0 {
		t.Fatalf("bounds = %d, %d; want first > 0", first, total)
	}
	if s.bytes > 16<<10+4<<10 {
		t.Errorf("store holds %d bytes", s.bytes)
	}
	files, _ := os.ReadDir(s.dir)
	if len(files) != len(s.segs) {
		t.Errorf("%d files for %d segments", len(files), len(s.segs))
	}
	if len(s.markers) != 0 {
		t.Errorf("markers before the first line kept: %+v (marker was %+v)", s.markers, m)
	}

	p, err := s.Read(0, 5)
	if err != nil {
		t.Fatal(err)
	}
	checkRun(t, p, first, 5)
	if !p.AtStart {
		t.Error("page at the first line is not AtStart")
	}
	p, err = s.Read(first-1, -5)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Lines) != 0 || !p.AtStart {
		t.Errorf("page before first = %+v", p)
	}
}

func TestMarkers(t *testing.T) {
	s := newStore(t, Options{})
	appendN(t, s, 10)
	m1 := s.Mark(2, logs.MarkerRestarted)
	appendN(t, s, 10)
	m2 := s.Mark(1, logs.MarkerResumed) // at the end, before any line
	if m1.Seq != 10 || m2.Seq != 20 {
		t.Fatalf("markers at %d, %d", m1.Seq, m2.Seq)
	}
	for _, tc := range []struct {
		from  uint64
		count int
		want  []logs.Marker
	}{
		{0, 10, nil},
		{0, 11, []logs.Marker{m1}},
		{10, 1, []logs.Marker{m1}},
		{11, 5, nil},
		{0, 100, []logs.Marker{m1, m2}}, // AtEnd: includes the marker after the last line
		{19, -5, []logs.Marker{m2}},
		{19, -10, []logs.Marker{m1, m2}},
	} {
		p, err := s.Read(tc.from, tc.count)
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(p.Markers) != fmt.Sprint(tc.want) {
			t.Errorf("Read(%d, %d) markers = %v, want %v", tc.from, tc.count, p.Markers, tc.want)
		}
	}
}

func TestZeroTimeAndLongText(t *testing.T) {
	s := newStore(t, Options{})
	long := strings.Repeat("x", 20000)
	if _, err := s.Append([]Record{{Source: 7, Text: long}, {Text: ""}}); err != nil {
		t.Fatal(err)
	}
	p, err := s.Read(0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Lines) != 2 || p.Lines[0].Text != long || p.Lines[0].Source != 7 || !p.Lines[0].Time.IsZero() || p.Lines[1].Text != "" {
		t.Fatalf("page = %v", seqs(p))
	}
}

func TestCloseRemovesFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	s, err := Open(dir, Options{SegmentBytes: 1 << 10})
	if err != nil {
		t.Fatal(err)
	}
	appendN(t, s, 500)
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(dir)
		if err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("dir mode = %v, %v", fi.Mode(), err)
		}
		fi, err = os.Stat(s.segs[0].path)
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("segment mode = %v, %v", fi.Mode(), err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dir still there: %v", err)
	}
	if _, err := s.Append(lines(1, 0)); !errors.Is(err, ErrClosed) {
		t.Errorf("Append after Close: %v", err)
	}
	if _, err := s.Read(0, 1); !errors.Is(err, ErrClosed) {
		t.Errorf("Read after Close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

func TestOpenRefusesExistingDir(t *testing.T) {
	if _, err := Open(t.TempDir(), Options{}); err == nil {
		t.Fatal("Open reused an existing directory")
	}
}

func TestRoot(t *testing.T) {
	base := t.TempDir()
	old := time.Now().Add(-2 * StaleAfter)

	// A crashed instance: stale heartbeat. A live one: fresh heartbeat. A
	// directory without a heartbeat, old and new.
	mk := func(name string, heartbeat bool, mtime time.Time) string {
		p := filepath.Join(base, name)
		if err := os.MkdirAll(filepath.Join(p, "1"), 0o700); err != nil {
			t.Fatal(err)
		}
		if heartbeat {
			if err := os.WriteFile(filepath.Join(p, heartbeatFile), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			_ = os.Chtimes(filepath.Join(p, heartbeatFile), mtime, mtime)
		}
		_ = os.Chtimes(p, mtime, mtime)
		return p
	}
	crashed := mk("crashed", true, old)
	live := mk("live", true, time.Now())
	oldBare := mk("oldbare", false, old)
	newBare := mk("newbare", false, time.Now())

	r, err := NewRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{crashed: false, live: true, oldBare: false, newBare: true} {
		_, err := os.Stat(p)
		if got := err == nil; got != want {
			t.Errorf("%s exists = %v, want %v", filepath.Base(p), got, want)
		}
	}

	s1, err := r.Open(Options{})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := r.Open(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(s1.dir) != r.Dir() || s1.dir == s2.dir {
		t.Errorf("store dirs %s, %s under %s", s1.dir, s2.dir, r.Dir())
	}
	if _, err := os.Stat(filepath.Join(r.Dir(), heartbeatFile)); err != nil {
		t.Errorf("no heartbeat: %v", err)
	}
	_ = s1.Close()
	_ = s2.Close()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.Dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("instance dir still there: %v", err)
	}
}

func BenchmarkAppend(b *testing.B) {
	s, err := Open(filepath.Join(b.TempDir(), "s"), Options{MaxBytes: 1 << 40})
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	recs := lines(1000, 0)
	for b.Loop() {
		if _, err := s.Append(recs); err != nil {
			b.Fatal(err)
		}
	}
}
