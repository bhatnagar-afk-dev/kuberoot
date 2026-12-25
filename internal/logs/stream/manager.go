// Package stream runs log streams: a target's pods, through one reader per
// (pod, container), into a line store and batches for the UI (proposal
// 0003, "Log streams"). It depends on the interfaces in internal/logs only.
package stream

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"kuberoot.in/kuberoot/internal/logs"
	"kuberoot.in/kuberoot/internal/logs/store"
	"kuberoot.in/kuberoot/internal/redact"
	"kuberoot.in/kuberoot/internal/resources"
	"kuberoot.in/kuberoot/internal/resources/workload"
)

// ErrClosed is returned after Close.
var ErrClosed = errors.New("log streams are closed")

// Deps are what streams use. Stores creates each stream's line store.
type Deps struct {
	Conns   resources.Connections
	Opener  logs.Opener
	Pods    logs.PodWatcher
	Reader  logs.PodReader
	Matcher workload.PodMatcher
	Stores  func() (*store.Store, error)
}

// Options tune streams. Zero values take the proposal's defaults.
type Options struct {
	FlushEvery    time.Duration // batches go to the UI at most this often; default 100ms
	MaxBatch      int           // lines per batch; default 5,000
	MaxConnecting int           // sources connecting at once per stream; default 10
	RetryMin      time.Duration // first reconnect delay; default 1s
	RetryMax      time.Duration // default 30s
	MatchTimeout  time.Duration // reading the target; default 15s
}

func (o Options) withDefaults() Options {
	if o.FlushEvery <= 0 {
		o.FlushEvery = 100 * time.Millisecond
	}
	if o.MaxBatch <= 0 {
		o.MaxBatch = 5000
	}
	if o.MaxConnecting <= 0 {
		o.MaxConnecting = 10
	}
	if o.RetryMin <= 0 {
		o.RetryMin = time.Second
	}
	if o.RetryMax <= 0 {
		o.RetryMax = 30 * time.Second
	}
	if o.MatchTimeout <= 0 {
		o.MatchTimeout = 15 * time.Second
	}
	return o
}

// SinkFactory returns the sink for one stream.
type SinkFactory func(streamID string) logs.Sink

// Manager owns the open streams. It is safe for concurrent use.
type Manager struct {
	deps  Deps
	sinks SinkFactory
	opts  Options

	mu      sync.Mutex
	streams map[string]*stream
	closed  bool
}

// New returns a Manager.
func New(deps Deps, sinks SinkFactory, opts Options) *Manager {
	return &Manager{deps: deps, sinks: sinks, opts: opts.withDefaults(), streams: map[string]*stream{}}
}

// Start starts a stream; its lines and status go to the sink for
// req.StreamID. With req.Resume, it continues the stale stream with that ID.
func (m *Manager) Start(req logs.Request) error {
	if err := validate(req); err != nil {
		return err
	}
	if req.Resume {
		return m.resume(req)
	}
	m.mu.Lock()
	switch {
	case m.closed:
		m.mu.Unlock()
		return ErrClosed
	case m.streams[req.StreamID] != nil:
		m.mu.Unlock()
		return fmt.Errorf("stream %q is already open", req.StreamID)
	}
	st, err := m.deps.Stores()
	if err != nil {
		m.mu.Unlock()
		return err
	}
	s := newStream(req, m.deps, m.opts, m.sinks(req.StreamID), st)
	m.streams[req.StreamID] = s // so Stop finds it while it starts
	m.mu.Unlock()

	if err := m.begin(s); err != nil {
		m.remove(s)
		return err
	}
	return nil
}

func (m *Manager) resume(req logs.Request) error {
	m.mu.Lock()
	s := m.streams[req.StreamID]
	m.mu.Unlock()
	if s == nil {
		return fmt.Errorf("stream %q is not open", req.StreamID)
	}
	s.mu.Lock()
	running, phase := s.running, s.status.Phase
	s.mu.Unlock()
	if running || phase != logs.StreamStale {
		return fmt.Errorf("stream %q is not stale", req.StreamID)
	}
	s.waitRun()
	return m.begin(s)
}

// begin connects a stream to its target and starts a run. A Stop during
// begin wins: the run ends at once.
func (m *Manager) begin(s *stream) error {
	req := s.req
	sess, err := m.deps.Conns.Session(req.Target.ContextID)
	if err != nil {
		return errors.New(redact.String(err.Error()))
	}
	var mem workload.Membership
	if !isPod(req.Target.Type) {
		ctx, cancel := context.WithTimeout(sess.Ctx, m.opts.MatchTimeout)
		mem, err = m.deps.Matcher.Match(ctx, sess, req.Target)
		cancel()
		switch {
		case errors.Is(err, workload.ErrNoPods):
			return err
		case err != nil:
			return fmt.Errorf("read %s %s: %s", req.Target.Type.Kind, req.Target.Name, redact.String(err.Error()))
		}
	}
	if s.ctx.Err() != nil {
		if mem != nil {
			mem.Close()
		}
		return nil // stopped meanwhile
	}
	s.run(sess, mem)
	return nil
}

// Stop ends a stream and deletes its lines. Unknown IDs are ignored.
func (m *Manager) Stop(streamID string) {
	m.mu.Lock()
	s := m.streams[streamID]
	delete(m.streams, streamID)
	m.mu.Unlock()
	if s != nil {
		s.stop()
	}
}

func (m *Manager) remove(s *stream) {
	m.mu.Lock()
	if m.streams[s.id] == s {
		delete(m.streams, s.id)
	}
	m.mu.Unlock()
	s.stop()
}

// Lines reads stored lines of a stream; see store.Store.Read.
func (m *Manager) Lines(streamID string, view logs.View, fromSeq uint64, count int) (logs.Page, error) {
	if view != logs.ViewAll && view != "" {
		return logs.Page{}, fmt.Errorf("view %q is not supported", view)
	}
	m.mu.Lock()
	s := m.streams[streamID]
	m.mu.Unlock()
	if s == nil {
		return logs.Page{}, fmt.Errorf("stream %q is not open", streamID)
	}
	return s.store.Read(fromSeq, count)
}

// Close stops every stream; later calls to Start fail.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	open := slices.Collect(maps.Values(m.streams))
	clear(m.streams)
	m.mu.Unlock()
	for _, s := range open {
		s.stop()
	}
}

func validate(req logs.Request) error {
	switch {
	case req.StreamID == "":
		return errors.New("stream ID is empty")
	case req.Target.Name == "" || req.Target.Namespace == "":
		return errors.New("target has no name or namespace")
	case !isPod(req.Target.Type) && !workload.SelectsPods(req.Target.Type):
		return fmt.Errorf("%s has no logs", req.Target.Type.Kind)
	case req.TailLines < 0 || req.SinceSeconds < 0:
		return errors.New("tail lines and since must not be negative")
	}
	return nil
}

func isPod(t resources.ResourceType) bool {
	return t.Group == "" && t.Resource == "pods"
}
