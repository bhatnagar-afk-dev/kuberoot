package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"kuberoot.in/kuberoot/internal/cluster"
	"kuberoot.in/kuberoot/internal/logs"
	"kuberoot.in/kuberoot/internal/logs/store"
	"kuberoot.in/kuberoot/internal/resources"
	"kuberoot.in/kuberoot/internal/resources/workload"
)

const wait = 5 * time.Second

var (
	podType    = resources.ResourceType{Version: "v1", Resource: "pods", Kind: "Pod", Namespaced: true}
	deployType = resources.ResourceType{Group: "apps", Version: "v1", Resource: "deployments", Kind: "Deployment", Namespaced: true}
	t0         = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
)

// --- fakes ---

type conns struct {
	mu  sync.Mutex
	ctx context.Context
}

func (c *conns) Session(string) (cluster.Session, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return cluster.Session{ContextID: "ctx", Ctx: c.ctx}, nil
}

func (c *conns) set(ctx context.Context) {
	c.mu.Lock()
	c.ctx = ctx
	c.mu.Unlock()
}

// call is one OpenLog call; the test writes the log to w.
type call struct {
	pod  string
	opts logs.LogOptions
	w    *io.PipeWriter
}

// line writes a log line with the kubelet's timestamp prefix.
func (c call) line(t *testing.T, at time.Time, text string) {
	t.Helper()
	if _, err := fmt.Fprintf(c.w, "%s %s\n", at.Format(time.RFC3339Nano), text); err != nil {
		t.Fatalf("write %s: %v", c.pod, err)
	}
}

type opener struct {
	calls   chan call
	err     func(pod string, opts logs.LogOptions) error // optional
	block   chan struct{}                                // optional: OpenLog waits on it
	active  atomic.Int32
	maxSeen atomic.Int32
}

func newOpener() *opener { return &opener{calls: make(chan call, 1000)} }

func (o *opener) OpenLog(ctx context.Context, _ cluster.Session, _, pod string, opts logs.LogOptions) (io.ReadCloser, error) {
	n := o.active.Add(1)
	for {
		m := o.maxSeen.Load()
		if n <= m || o.maxSeen.CompareAndSwap(m, n) {
			break
		}
	}
	defer o.active.Add(-1)
	if o.block != nil {
		select {
		case <-o.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if o.err != nil {
		if err := o.err(pod, opts); err != nil {
			return nil, err
		}
	}
	pr, pw := io.Pipe()
	context.AfterFunc(ctx, func() { pr.CloseWithError(ctx.Err()) })
	o.calls <- call{pod: pod, opts: opts, w: pw}
	return pr, nil
}

func (o *opener) next(t *testing.T) call {
	t.Helper()
	select {
	case c := <-o.calls:
		return c
	case <-time.After(wait):
		t.Fatal("no log was opened")
		return call{}
	}
}

func (o *opener) none(t *testing.T) {
	t.Helper()
	select {
	case c := <-o.calls:
		t.Fatalf("unexpected open of %s %+v", c.pod, c.opts)
	case <-time.After(150 * time.Millisecond):
	}
}

type watcher struct {
	mu  sync.Mutex
	h   logs.PodHandler
	sel logs.PodSelection
	got chan struct{}
}

func newWatcher() *watcher { return &watcher{got: make(chan struct{}, 10)} }

func (w *watcher) WatchPods(_ context.Context, _ cluster.Session, sel logs.PodSelection, h logs.PodHandler) error {
	w.mu.Lock()
	w.h, w.sel = h, sel
	w.mu.Unlock()
	w.got <- struct{}{}
	return nil
}

func (w *watcher) handler(t *testing.T) logs.PodHandler {
	t.Helper()
	select {
	case <-w.got:
	case <-time.After(wait):
		t.Fatal("pods were never watched")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.h
}

type membership struct {
	mu      sync.Mutex
	owned   map[string]bool // pod names
	synced  bool
	err     error
	changed chan struct{}
	closed  atomic.Bool
}

func (m *membership) Selector() labels.Selector {
	return labels.SelectorFromSet(labels.Set{"app": "web"})
}
func (m *membership) Owns(p metav1.Object) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.owned[p.GetName()]
}
func (m *membership) Changed() <-chan struct{} { return m.changed }
func (m *membership) State() (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.synced, m.err
}
func (m *membership) Close() { m.closed.Store(true) }
func (m *membership) set(fn func(m *membership)) {
	m.mu.Lock()
	fn(m)
	m.mu.Unlock()
	m.changed <- struct{}{}
}

type matcher struct{ m *membership }

func (f matcher) Match(context.Context, cluster.Session, resources.ObjectRef) (workload.Membership, error) {
	if f.m == nil {
		return nil, fmt.Errorf("this service %w", workload.ErrNoPods)
	}
	return f.m, nil
}

type sink struct {
	mu      sync.Mutex
	batches []logs.Batch
	status  logs.Status
	update  chan struct{}
}

func newSink() *sink { return &sink{update: make(chan struct{}, 1)} }

func (s *sink) Lines(b logs.Batch) {
	s.mu.Lock()
	s.batches = append(s.batches, b)
	s.mu.Unlock()
	s.poke()
}

func (s *sink) Status(st logs.Status) {
	s.mu.Lock()
	s.status = st
	s.mu.Unlock()
	s.poke()
}

func (s *sink) poke() {
	select {
	case s.update <- struct{}{}:
	default:
	}
}

func (s *sink) lines() []logs.Line {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []logs.Line
	for _, b := range s.batches {
		out = append(out, b.Lines...)
	}
	return out
}

func (s *sink) markers() []logs.Marker {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []logs.Marker
	for _, b := range s.batches {
		out = append(out, b.Markers...)
	}
	return out
}

// until waits for cond on the sink's state.
func (s *sink) until(t *testing.T, what string, cond func(st logs.Status, lines []logs.Line) bool) {
	t.Helper()
	deadline := time.After(wait)
	for {
		s.mu.Lock()
		st := s.status
		s.mu.Unlock()
		if cond(st, s.lines()) {
			return
		}
		select {
		case <-s.update:
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			t.Fatalf("timed out waiting for %s; status %+v; %d lines", what, st, len(s.lines()))
		}
	}
}

func (s *sink) untilLines(t *testing.T, n int) []logs.Line {
	t.Helper()
	s.until(t, fmt.Sprintf("%d lines", n), func(_ logs.Status, l []logs.Line) bool { return len(l) >= n })
	return s.lines()
}

func (s *sink) untilPhase(t *testing.T, p logs.StreamPhase) logs.Status {
	t.Helper()
	s.until(t, string(p), func(st logs.Status, _ []logs.Line) bool { return st.Phase == p })
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *sink) untilSource(t *testing.T, p logs.SourcePhase) logs.SourceStatus {
	const i = 0
	t.Helper()
	s.until(t, fmt.Sprintf("source %d %s", i, p), func(st logs.Status, _ []logs.Line) bool {
		return len(st.Sources) > i && st.Sources[i].Phase == p
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status.Sources[i]
}

// --- pods ---

func pod(name string, containers ...string) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: types.UID("uid-" + name)}}
	for _, c := range containers {
		p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: c})
		p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, corev1.ContainerStatus{
			Name: c, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		})
	}
	return p
}

func withState(p *corev1.Pod, container string, restarts int32, state corev1.ContainerState) *corev1.Pod {
	p = p.DeepCopy()
	for i := range p.Status.ContainerStatuses {
		cs := &p.Status.ContainerStatuses[i]
		if cs.Name == container {
			if restarts > cs.RestartCount {
				cs.LastTerminationState = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}
			}
			cs.RestartCount, cs.State = restarts, state
		}
	}
	return p
}

var (
	running = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	exited  = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}
	waiting = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}
)

// --- harness ---

type harness struct {
	m      *Manager
	conns  *conns
	open   *opener
	watch  *watcher
	sink   *sink
	cancel context.CancelFunc
	dir    string
}

func newHarness(t *testing.T, mem *membership, opts Options) *harness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{conns: &conns{ctx: ctx}, open: newOpener(), watch: newWatcher(), sink: newSink(), cancel: cancel, dir: t.TempDir()}
	var n atomic.Int32
	if opts.FlushEvery == 0 {
		opts.FlushEvery = 10 * time.Millisecond
	}
	if opts.RetryMin == 0 {
		opts.RetryMin = 20 * time.Millisecond
	}
	h.m = New(Deps{
		Conns: h.conns, Opener: h.open, Pods: h.watch, Matcher: matcher{mem},
		Stores: func() (*store.Store, error) {
			return store.Open(filepath.Join(h.dir, fmt.Sprint(n.Add(1))), store.Options{})
		},
	}, func(string) logs.Sink { return h.sink }, opts)
	t.Cleanup(func() { h.m.Close(); cancel() })
	return h
}

func podRequest(follow bool) logs.Request {
	return logs.Request{StreamID: "s1", Target: resources.ObjectRef{ContextID: "ctx", Type: podType, Namespace: "ns", Name: "web-1"}, Follow: follow, TailLines: 100}
}

func texts(lines []logs.Line) string {
	var b strings.Builder
	for _, l := range lines {
		fmt.Fprintf(&b, "%d:%s ", l.Source, l.Text)
	}
	return strings.TrimSpace(b.String())
}

func checkSeqs(t *testing.T, lines []logs.Line) {
	t.Helper()
	for i, l := range lines {
		if l.Seq != uint64(i) {
			t.Fatalf("line %d has seq %d", i, l.Seq)
		}
	}
}

// --- tests ---

func TestPodFollow(t *testing.T) {
	h := newHarness(t, nil, Options{})
	if err := h.m.Start(podRequest(true)); err != nil {
		t.Fatal(err)
	}
	ph := h.watch.handler(t)
	if sel := h.watch.sel; sel.Name != "web-1" || sel.Namespace != "ns" {
		t.Fatalf("watch selection = %+v", sel)
	}
	p := pod("web-1", "app", "sidecar")
	p.Annotations = map[string]string{defaultContainerAnnotation: "sidecar"}
	ph.Upsert(p)
	ph.Synced()

	c := h.open.next(t)
	if c.opts.Container != "sidecar" || !c.opts.Follow || c.opts.TailLines != 100 || !c.opts.SinceTime.IsZero() {
		t.Fatalf("open = %+v", c.opts)
	}
	h.sink.untilSource(t, logs.SourceStreaming)
	c.line(t, t0, "one")
	c.line(t, t0.Add(time.Second), "\x1b[1mtwo\x1b[0m")
	lines := h.sink.untilLines(t, 2)
	checkSeqs(t, lines)
	if texts(lines) != "0:one 0:two" || !lines[1].Time.Equal(t0.Add(time.Second)) {
		t.Fatalf("lines = %s", texts(lines))
	}
	st := h.sink.untilPhase(t, logs.StreamStreaming)
	if len(st.Sources) != 1 || st.Sources[0].Pod != "web-1" || st.Sources[0].Container != "sidecar" {
		t.Fatalf("sources = %+v", st.Sources)
	}

	page, err := h.m.Lines("s1", logs.ViewAll, 0, 10)
	if err != nil || texts(page.Lines) != "0:one 0:two" || !page.AtStart || !page.AtEnd {
		t.Fatalf("Lines = %+v, %v", page, err)
	}

	// The pod is deleted: the stream ends.
	ph.Delete(p)
	st = h.sink.untilPhase(t, logs.StreamEnded)
	if st.Sources[0].Phase != logs.SourceEnded {
		t.Errorf("source = %+v", st.Sources[0])
	}
}

func TestAllContainers(t *testing.T) {
	h := newHarness(t, nil, Options{})
	req := podRequest(true)
	req.Container = logs.AllContainers
	if err := h.m.Start(req); err != nil {
		t.Fatal(err)
	}
	ph := h.watch.handler(t)
	p := pod("web-1", "app", "sidecar")
	p.Spec.InitContainers = []corev1.Container{{Name: "init"}}
	p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "init", State: exited}}
	ph.Upsert(p)
	ph.Synced()
	got := map[string]bool{}
	for range 3 {
		got[h.open.next(t).opts.Container] = true
	}
	if !got["init"] || !got["app"] || !got["sidecar"] {
		t.Fatalf("opened %v", got)
	}
	st := h.sink.untilPhase(t, logs.StreamStreaming)
	if len(st.Sources) != 3 || st.Sources[0].Container != "init" {
		t.Errorf("sources = %+v", st.Sources)
	}
}

func TestWaitingContainerOpensWhenStarted(t *testing.T) {
	h := newHarness(t, nil, Options{})
	if err := h.m.Start(podRequest(true)); err != nil {
		t.Fatal(err)
	}
	ph := h.watch.handler(t)
	p := withState(pod("web-1", "app"), "app", 0, waiting)
	ph.Upsert(p)
	ph.Synced()
	if s := h.sink.untilSource(t, logs.SourceWaiting); s.Message != "ContainerCreating" {
		t.Errorf("waiting source = %+v", s)
	}
	h.open.none(t)
	ph.Upsert(withState(p, "app", 0, running))
	h.open.next(t)
	h.sink.untilSource(t, logs.SourceStreaming)
}

func TestRestartContinuesAfterLastLine(t *testing.T) {
	h := newHarness(t, nil, Options{})
	if err := h.m.Start(podRequest(true)); err != nil {
		t.Fatal(err)
	}
	ph := h.watch.handler(t)
	p := pod("web-1", "app")
	ph.Upsert(p)
	ph.Synced()
	c := h.open.next(t)
	c.line(t, t0, "before crash")
	h.sink.untilLines(t, 1)

	// The container exits: the kubelet ends the log.
	ph.Upsert(withState(p, "app", 0, exited))
	_ = c.w.Close()
	if s := h.sink.untilSource(t, logs.SourceEnded); s.Message != "container exited" {
		t.Errorf("source = %+v", s)
	}
	h.open.none(t)

	// A new instance runs: reopened after the last line, with a marker.
	ph.Upsert(withState(p, "app", 1, running))
	c = h.open.next(t)
	if !c.opts.SinceTime.Equal(t0) || c.opts.TailLines != 0 {
		t.Fatalf("reopen = %+v", c.opts)
	}
	c.line(t, t0.Add(time.Minute), "after restart")
	lines := h.sink.untilLines(t, 2)
	checkSeqs(t, lines)
	if texts(lines) != "0:before crash 0:after restart" {
		t.Fatalf("lines = %s", texts(lines))
	}
	if m := h.sink.markers(); len(m) != 1 || m[0].Kind != logs.MarkerRestarted || m[0].Seq != 1 {
		t.Fatalf("markers = %+v", m)
	}
}

func TestReconnectSkipsLinesAlreadyReceived(t *testing.T) {
	h := newHarness(t, nil, Options{})
	if err := h.m.Start(podRequest(true)); err != nil {
		t.Fatal(err)
	}
	ph := h.watch.handler(t)
	ph.Upsert(pod("web-1", "app"))
	ph.Synced()
	c := h.open.next(t)
	sec := t0.Add(time.Second)
	c.line(t, t0, "a")
	c.line(t, sec, "b1")
	c.line(t, sec, "b2") // same timestamp
	h.sink.untilLines(t, 3)

	// The connection breaks while the container runs.
	_ = c.w.CloseWithError(errors.New("connection reset"))
	c = h.open.next(t)
	if !c.opts.SinceTime.Equal(sec) {
		t.Fatalf("reconnect since = %v", c.opts.SinceTime)
	}
	// The server sends from the start of that second again.
	c.line(t, t0, "a")
	c.line(t, sec, "b1")
	c.line(t, sec, "b2")
	c.line(t, sec, "b3")
	c.line(t, sec.Add(time.Second), "c")
	h.sink.untilLines(t, 5)
	time.Sleep(50 * time.Millisecond) // nothing more may arrive
	lines := h.sink.lines()
	checkSeqs(t, lines)
	if texts(lines) != "0:a 0:b1 0:b2 0:b3 0:c" {
		t.Fatalf("lines = %s", texts(lines))
	}
	if m := h.sink.markers(); len(m) != 1 || m[0].Kind != logs.MarkerResumed || m[0].Seq != 3 {
		t.Fatalf("markers = %+v", m)
	}
}

func TestWorkloadOwnershipAndPicker(t *testing.T) {
	mem := &membership{owned: map[string]bool{"web-1": true, "web-2": true, "web-3": true}, changed: make(chan struct{}, 1)}
	h := newHarness(t, mem, Options{})
	req := logs.Request{StreamID: "s1", Target: resources.ObjectRef{ContextID: "ctx", Type: deployType, Namespace: "ns", Name: "web"}, Follow: true, Pods: []string{"web-1", "web-2", "canary-1"}}
	if err := h.m.Start(req); err != nil {
		t.Fatal(err)
	}
	ph := h.watch.handler(t)
	if !h.watch.sel.Labels.Matches(labels.Set{"app": "web"}) || h.watch.sel.Name != "" {
		t.Fatalf("selection = %+v", h.watch.sel)
	}
	for _, n := range []string{"web-1", "web-2", "web-3", "canary-1"} {
		ph.Upsert(pod(n, "app"))
	}
	ph.Synced()
	// Owners are not known yet: nothing opens.
	h.open.none(t)
	if st := h.sink.untilPhase(t, logs.StreamStarting); len(st.Sources) != 0 {
		t.Fatalf("sources before owners synced: %+v", st.Sources)
	}

	mem.set(func(m *membership) { m.synced = true })
	got := map[string]bool{h.open.next(t).pod: true, h.open.next(t).pod: true}
	h.open.none(t) // web-3 is not picked, canary-1 is not owned
	if !got["web-1"] || !got["web-2"] {
		t.Fatalf("opened %v", got)
	}

	// web-2 is released by its controller: its source stops.
	mem.set(func(m *membership) { delete(m.owned, "web-2") })
	h.sink.until(t, "web-2 stopped", func(st logs.Status, _ []logs.Line) bool {
		for _, s := range st.Sources {
			if s.Pod == "web-2" {
				return s.Phase == logs.SourceEnded && s.Message == "no longer selected"
			}
		}
		return false
	})

	// Ownership can no longer be checked: fail closed.
	mem.set(func(m *membership) { m.err = errors.New("no permission to list replicasets") })
	st := h.sink.untilPhase(t, logs.StreamError)
	if st.Message != "no permission to list replicasets" {
		t.Errorf("message = %q", st.Message)
	}

	h.m.Stop("s1")
	if !mem.closed.Load() {
		t.Error("membership not closed")
	}
}

func TestOpensAtMostMaxConnecting(t *testing.T) {
	names := map[string]bool{}
	for i := range 25 {
		names[fmt.Sprintf("web-%d", i)] = true
	}
	mem := &membership{owned: names, synced: true, changed: make(chan struct{}, 1)}
	h := newHarness(t, mem, Options{MaxConnecting: 4})
	h.open.block = make(chan struct{})
	req := logs.Request{StreamID: "s1", Target: resources.ObjectRef{ContextID: "ctx", Type: deployType, Namespace: "ns", Name: "web"}, Follow: true}
	if err := h.m.Start(req); err != nil {
		t.Fatal(err)
	}
	ph := h.watch.handler(t)
	for n := range names {
		ph.Upsert(pod(n, "app"))
	}
	ph.Synced()
	h.sink.until(t, "25 sources", func(st logs.Status, _ []logs.Line) bool { return len(st.Sources) == 25 })
	time.Sleep(50 * time.Millisecond)
	if n := h.open.active.Load(); n != 4 {
		t.Fatalf("%d connecting, want 4", n)
	}
	close(h.open.block)
	for range 25 {
		h.open.next(t)
	}
	if m := h.open.maxSeen.Load(); m > 4 {
		t.Fatalf("%d connected at once", m)
	}
}

func TestForbiddenSourceDoesNotStopOthers(t *testing.T) {
	h := newHarness(t, nil, Options{})
	h.open.err = func(_ string, o logs.LogOptions) error {
		if o.Container == "secret" {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "pods/log"}, "web-1", errors.New("no"))
		}
		return nil
	}
	req := podRequest(true)
	req.Container = logs.AllContainers
	if err := h.m.Start(req); err != nil {
		t.Fatal(err)
	}
	ph := h.watch.handler(t)
	ph.Upsert(pod("web-1", "secret", "app"))
	ph.Synced()
	c := h.open.next(t)
	h.sink.untilSource(t, logs.SourceForbidden)
	c.line(t, t0, "still here")
	if l := h.sink.untilLines(t, 1); l[0].Source != 1 {
		t.Fatalf("line from source %d", l[0].Source)
	}
	h.sink.untilPhase(t, logs.StreamStreaming)
}

func TestNoFollowEnds(t *testing.T) {
	h := newHarness(t, nil, Options{})
	req := podRequest(false)
	req.Container = logs.AllContainers
	if err := h.m.Start(req); err != nil {
		t.Fatal(err)
	}
	ph := h.watch.handler(t)
	p := withState(pod("web-1", "app", "late"), "late", 0, waiting)
	ph.Upsert(p)
	ph.Synced()
	c := h.open.next(t)
	if c.opts.Follow {
		t.Fatal("follow requested")
	}
	c.line(t, t0, "only")
	_ = c.w.Close()
	st := h.sink.untilPhase(t, logs.StreamEnded)
	if st.Sources[1].Phase != logs.SourceEnded || st.Sources[1].Message != "not started" {
		t.Errorf("waiting source = %+v", st.Sources[1])
	}
	// Starting later changes nothing.
	ph.Upsert(withState(p, "late", 0, running))
	h.open.none(t)
	if texts(h.sink.lines()) != "0:only" {
		t.Errorf("lines = %s", texts(h.sink.lines()))
	}
}

func TestPrevious(t *testing.T) {
	h := newHarness(t, nil, Options{})
	req := podRequest(true)
	req.Previous = true
	req.Container = logs.AllContainers
	if err := h.m.Start(req); err != nil {
		t.Fatal(err)
	}
	ph := h.watch.handler(t)
	p := withState(pod("web-1", "crashed", "fine"), "crashed", 3, running)
	ph.Upsert(p)
	ph.Synced()
	c := h.open.next(t)
	if !c.opts.Previous || c.opts.Follow || c.opts.Container != "crashed" {
		t.Fatalf("open = %+v", c.opts)
	}
	_ = c.w.Close()
	st := h.sink.untilPhase(t, logs.StreamEnded)
	if st.Sources[1].Message != "no previous container" {
		t.Errorf("sources = %+v", st.Sources)
	}
}

func TestSkippedLinesStayInStore(t *testing.T) {
	h := newHarness(t, nil, Options{MaxBatch: 10, FlushEvery: time.Hour})
	if err := h.m.Start(podRequest(true)); err != nil {
		t.Fatal(err)
	}
	ph := h.watch.handler(t)
	ph.Upsert(pod("web-1", "app"))
	ph.Synced()
	c := h.open.next(t)
	for i := range 100 {
		c.line(t, t0.Add(time.Duration(i)), fmt.Sprint(i))
	}
	s := h.m.streams["s1"]
	deadline := time.Now().Add(wait)
	for {
		if _, total := s.store.Bounds(); total == 100 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("lines never stored")
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.flush()
	h.sink.mu.Lock()
	b := h.sink.batches[len(h.sink.batches)-1]
	h.sink.mu.Unlock()
	if len(b.Lines) != 10 || b.Skipped != 90 || b.Lines[0].Seq != 90 || b.Total != 100 || b.First != 0 {
		t.Fatalf("batch: %d lines from %d, skipped %d, total %d", len(b.Lines), b.Lines[0].Seq, b.Skipped, b.Total)
	}
	page, err := h.m.Lines("s1", logs.ViewAll, 0, 100)
	if err != nil || len(page.Lines) != 100 {
		t.Fatalf("stored %d lines, %v", len(page.Lines), err)
	}
}

func TestStaleAndResume(t *testing.T) {
	h := newHarness(t, nil, Options{})
	if err := h.m.Start(podRequest(true)); err != nil {
		t.Fatal(err)
	}
	ph := h.watch.handler(t)
	ph.Upsert(pod("web-1", "app"))
	ph.Synced()
	c := h.open.next(t)
	c.line(t, t0, "a")
	h.sink.untilLines(t, 1)

	// The connection drops: the session's context ends.
	h.cancel()
	st := h.sink.untilPhase(t, logs.StreamStale)
	if st.Sources[0].Message != "disconnected" {
		t.Errorf("source = %+v", st.Sources[0])
	}
	if err := h.m.Start(podRequest(true)); err == nil {
		t.Fatal("Start reused an open stream ID")
	}

	// Reconnected: Resume continues after the last line.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.conns.set(ctx)
	req := podRequest(true)
	req.Resume = true
	if err := h.m.Start(req); err != nil {
		t.Fatal(err)
	}
	ph = h.watch.handler(t)
	ph.Upsert(pod("web-1", "app"))
	ph.Synced()
	c = h.open.next(t)
	if !c.opts.SinceTime.Equal(t0) {
		t.Fatalf("resume opts = %+v", c.opts)
	}
	c.line(t, t0, "a")
	c.line(t, t0.Add(time.Second), "b")
	lines := h.sink.untilLines(t, 2)
	checkSeqs(t, lines)
	if texts(lines) != "0:a 0:b" {
		t.Fatalf("lines = %s", texts(lines))
	}
	if m := h.sink.markers(); len(m) != 1 || m[0].Kind != logs.MarkerResumed {
		t.Fatalf("markers = %+v", m)
	}
	if err := h.m.Start(req); err == nil {
		t.Fatal("resumed a running stream")
	}
}

func TestStopDeletesLines(t *testing.T) {
	h := newHarness(t, nil, Options{})
	if err := h.m.Start(podRequest(true)); err != nil {
		t.Fatal(err)
	}
	ph := h.watch.handler(t)
	ph.Upsert(pod("web-1", "app"))
	ph.Synced()
	c := h.open.next(t)
	c.line(t, t0, "a")
	h.sink.untilLines(t, 1)
	h.m.Stop("s1")
	if entries, _ := os.ReadDir(h.dir); len(entries) != 0 {
		t.Errorf("store left behind: %v", entries)
	}
	if _, err := h.m.Lines("s1", logs.ViewAll, 0, 1); err == nil {
		t.Error("Lines after Stop succeeded")
	}
	h.m.Stop("s1") // ignored
}

func TestPodNotFound(t *testing.T) {
	h := newHarness(t, nil, Options{})
	if err := h.m.Start(podRequest(true)); err != nil {
		t.Fatal(err)
	}
	h.watch.handler(t).Synced()
	if st := h.sink.untilPhase(t, logs.StreamError); !strings.Contains(st.Message, "not found") {
		t.Errorf("status = %+v", st)
	}
}

func TestStartValidation(t *testing.T) {
	h := newHarness(t, nil, Options{})
	svc := resources.ObjectRef{ContextID: "ctx", Type: resources.ResourceType{Version: "v1", Resource: "services", Kind: "Service"}, Namespace: "ns", Name: "db"}
	cm := svc
	cm.Type = resources.ResourceType{Version: "v1", Resource: "configmaps", Kind: "ConfigMap"}
	for name, req := range map[string]logs.Request{
		"no id":       {Target: podRequest(true).Target},
		"no pods":     {StreamID: "x", Target: svc},
		"no logs":     {StreamID: "x", Target: cm},
		"negative":    {StreamID: "x", Target: podRequest(true).Target, TailLines: -1},
		"resume none": {StreamID: "x", Target: podRequest(true).Target, Resume: true},
	} {
		err := h.m.Start(req)
		if err == nil {
			t.Errorf("%s: Start succeeded", name)
		}
		if name == "no pods" && !errors.Is(err, workload.ErrNoPods) {
			t.Errorf("no pods: err = %v", err)
		}
	}
	if len(h.m.streams) != 0 {
		t.Errorf("streams left: %v", h.m.streams)
	}
	if entries, _ := os.ReadDir(h.dir); len(entries) != 0 {
		t.Errorf("stores left: %v", entries)
	}
}
