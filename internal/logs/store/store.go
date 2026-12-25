// Package store keeps a stream's received lines on disk, so the UI only holds
// the lines near the screen (proposal 0003, "Line store").
//
// Lines are appended as records to segment files. When the store grows past
// its size cap, the oldest segment is deleted. An in-memory index holds the
// file offset of every 256th line of each segment, so reading any page is
// one seek and a short scan.
package store

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"kuberoot.in/kuberoot/internal/logs"
)

// Defaults.
const (
	DefaultSegmentBytes = 8 << 20
	DefaultMaxBytes     = 100 << 20
	indexEvery          = 256
)

// ErrClosed is returned after Close.
var ErrClosed = errors.New("line store is closed")

// Options tune a Store.
type Options struct {
	SegmentBytes int64 // a segment is closed once it reaches this size; default 8 MiB
	MaxBytes     int64 // the size cap; default 100 MiB
}

func (o Options) withDefaults() Options {
	if o.SegmentBytes <= 0 {
		o.SegmentBytes = DefaultSegmentBytes
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = DefaultMaxBytes
	}
	return o
}

// Record is a line to append.
type Record struct {
	Source int
	Time   time.Time
	Text   string
}

// Store is one stream's lines on disk. Lines get consecutive sequence
// numbers from 0. It is safe for concurrent use.
type Store struct {
	dir  string
	opts Options

	mu      sync.Mutex
	segs    []*segment // oldest first; the last one is written to
	next    uint64     // the seq of the next line, which is also the total
	bytes   int64
	markers []logs.Marker // sorted by Seq
	buf     []byte
	closed  bool
}

type segment struct {
	first uint64 // seq of its first line
	n     uint64 // lines in it
	path  string
	f     *os.File
	w     *bufio.Writer // nil once the segment is full
	size  int64         // bytes, including what w buffers
	index []int64       // offset of line first+i*indexEvery
}

// Open creates a store in dir, which must not exist yet.
func Open(dir string, opts Options) (*Store, error) {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, fmt.Errorf("line store: %w", err)
	}
	return &Store{dir: dir, opts: opts.withDefaults()}, nil
}

// Append stores lines with consecutive seqs and returns the seq of the
// first.
func (s *Store) Append(recs []Record) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, ErrClosed
	}
	first := s.next
	for _, r := range recs {
		seg, err := s.active()
		if err != nil {
			return first, err
		}
		if seg.n%indexEvery == 0 {
			seg.index = append(seg.index, seg.size)
		}
		s.buf = encode(s.buf[:0], r)
		if _, err := seg.w.Write(s.buf); err != nil {
			return first, fmt.Errorf("line store: %w", err)
		}
		seg.size += int64(len(s.buf))
		s.bytes += int64(len(s.buf))
		seg.n++
		s.next++
	}
	return first, s.enforceCap()
}

// Mark records a marker before the next line and returns it.
func (s *Store) Mark(source int, kind string) logs.Marker {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := logs.Marker{Seq: s.next, Source: source, Kind: kind}
	if !s.closed {
		s.markers = append(s.markers, m)
	}
	return m
}

// Bounds returns the oldest stored seq and the number of lines appended.
func (s *Store) Bounds() (first, total uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.firstLocked(), s.next
}

func (s *Store) firstLocked() uint64 {
	if len(s.segs) == 0 {
		return s.next
	}
	return s.segs[0].first
}

// Read returns up to |count| lines: from seq from onwards if count > 0, or
// ending at from (inclusive) if count < 0. Seqs outside the store are
// clamped to it.
func (s *Store) Read(from uint64, count int) (logs.Page, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return logs.Page{}, ErrClosed
	}
	first, total := s.firstLocked(), s.next
	var start, end uint64 // [start, end)
	switch {
	case count > 0:
		start = max(from, first)
		end = min(start+uint64(count), total)
	case count < 0:
		if from < first {
			return logs.Page{Lines: []logs.Line{}, AtStart: true, AtEnd: first >= total}, nil
		}
		end = min(from+1, total)
		start = first
		if n := uint64(-count); end-first > n {
			start = end - n
		}
	default:
		start, end = total, total
	}
	start = min(start, end)
	page := logs.Page{Lines: make([]logs.Line, 0, end-start), AtStart: start <= first, AtEnd: end >= total}
	if err := s.readLocked(start, end, &page.Lines); err != nil {
		return logs.Page{}, err
	}
	for _, m := range s.markers {
		if m.Seq >= start && (m.Seq < end || (page.AtEnd && m.Seq == end)) {
			page.Markers = append(page.Markers, m)
		}
	}
	return page, nil
}

func (s *Store) readLocked(start, end uint64, out *[]logs.Line) error {
	if start >= end {
		return nil
	}
	i := sort.Search(len(s.segs), func(i int) bool { return s.segs[i].first+s.segs[i].n > start })
	for seq := start; seq < end && i < len(s.segs); i++ {
		seg := s.segs[i]
		if seg.w != nil {
			if err := seg.w.Flush(); err != nil {
				return fmt.Errorf("line store: %w", err)
			}
		}
		rel := seq - seg.first
		at := rel / indexEvery
		off := seg.index[at]
		r := bufio.NewReaderSize(io.NewSectionReader(seg.f, off, seg.size-off), 64<<10)
		for skip := rel - at*indexEvery; skip > 0; skip-- {
			if _, err := decode(r, true); err != nil {
				return fmt.Errorf("line store: read %s: %w", seg.path, err)
			}
		}
		for ; seq < end && seq < seg.first+seg.n; seq++ {
			rec, err := decode(r, false)
			if err != nil {
				return fmt.Errorf("line store: read %s: %w", seg.path, err)
			}
			*out = append(*out, logs.Line{Seq: seq, Source: rec.Source, Time: rec.Time, Text: rec.Text})
		}
	}
	return nil
}

// active returns the segment to write to, starting a new one when the last
// is full.
func (s *Store) active() (*segment, error) {
	if n := len(s.segs); n > 0 && s.segs[n-1].w != nil {
		last := s.segs[n-1]
		if last.size < s.opts.SegmentBytes {
			return last, nil
		}
		if err := last.w.Flush(); err != nil {
			return nil, fmt.Errorf("line store: %w", err)
		}
		last.w = nil
	}
	path := filepath.Join(s.dir, fmt.Sprintf("%020d.seg", s.next))
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("line store: %w", err)
	}
	seg := &segment{first: s.next, path: path, f: f, w: bufio.NewWriterSize(f, 64<<10)}
	s.segs = append(s.segs, seg)
	return seg, nil
}

// enforceCap deletes the oldest segments while the store is over its cap.
// The segment being written is never deleted.
func (s *Store) enforceCap() error {
	var errs []error
	for s.bytes > s.opts.MaxBytes && len(s.segs) > 1 {
		old := s.segs[0]
		s.segs = s.segs[1:]
		s.bytes -= old.size
		errs = append(errs, old.f.Close(), os.Remove(old.path))
	}
	first := s.firstLocked()
	n := 0
	for n < len(s.markers) && s.markers[n].Seq < first {
		n++
	}
	s.markers = s.markers[n:]
	return errors.Join(errs...)
}

// Close deletes the store's files and directory.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	var errs []error
	for _, seg := range s.segs {
		errs = append(errs, seg.f.Close())
	}
	s.segs, s.markers = nil, nil
	errs = append(errs, os.RemoveAll(s.dir))
	return errors.Join(errs...)
}

// zeroTime encodes a line without a timestamp.
const zeroTime = math.MinInt64

// encode appends r as: uvarint source, varint unix nanoseconds, uvarint
// length, text.
func encode(b []byte, r Record) []byte {
	b = binary.AppendUvarint(b, uint64(max(r.Source, 0))) //nolint:gosec // not negative
	t := int64(zeroTime)
	if !r.Time.IsZero() {
		t = r.Time.UnixNano()
	}
	b = binary.AppendVarint(b, t)
	b = binary.AppendUvarint(b, uint64(len(r.Text)))
	return append(b, r.Text...)
}

// maxRecordText bounds a record's text when decoding; stream cuts lines far
// shorter.
const maxRecordText = 1 << 20

var errCorrupt = errors.New("corrupt record")

// decode reads one record; with skip, it discards the text.
func decode(r *bufio.Reader, skip bool) (Record, error) {
	src, err := binary.ReadUvarint(r)
	if err != nil {
		return Record{}, unexpected(err)
	}
	t, err := binary.ReadVarint(r)
	if err != nil {
		return Record{}, unexpected(err)
	}
	n, err := binary.ReadUvarint(r)
	if err != nil {
		return Record{}, unexpected(err)
	}
	if src > math.MaxInt32 || n > maxRecordText {
		return Record{}, errCorrupt
	}
	rec := Record{Source: int(src)}
	if t != zeroTime {
		rec.Time = time.Unix(0, t).UTC()
	}
	if skip {
		_, err = r.Discard(int(n))
		return rec, unexpected(err)
	}
	text := make([]byte, n)
	if _, err := io.ReadFull(r, text); err != nil {
		return Record{}, unexpected(err)
	}
	rec.Text = string(text)
	return rec, nil
}

func unexpected(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}
