package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	"kuberoot.in/kuberoot/internal/cluster"
	"kuberoot.in/kuberoot/internal/logs"
	"kuberoot.in/kuberoot/internal/logs/store"
	"kuberoot.in/kuberoot/internal/redact"
	"kuberoot.in/kuberoot/internal/resources/workload"
)

// defaultContainerAnnotation names a pod's default container, as for
// `kubectl logs`.
const defaultContainerAnnotation = "kubectl.kubernetes.io/default-container"

// stream is one open Logs tab: a target, its options and its received lines.
//
// One goroutine (loop) owns the pods and sources. Each open source has a
// reader goroutine that appends lines to the store and to the pending batch
// under mu. A flusher goroutine sends the pending batch and the latest
// status to the sink every FlushEvery; it is the only caller of the sink.
type stream struct {
	id    string
	req   logs.Request
	deps  Deps
	opts  Options
	sink  logs.Sink
	store *store.Store

	ctx    context.Context // ends with Stop
	cancel context.CancelFunc
	sem    chan struct{} // sources connecting at once

	mu        sync.Mutex
	pending   []logs.Line
	markers   []logs.Marker
	skipped   int
	status    logs.Status
	dirty     bool          // status changed since the last flush
	running   bool          // a run is active
	stopped   bool          // stop was called
	flushed   chan struct{} // closed when the flusher has exited
	runDone   chan struct{} // closed when the current run has exited
	stopFlush chan struct{}

	// Owned by the run's loop. Kept between runs, so a resumed stream
	// continues each source after its last line.
	sources []*source
	byKey   map[sourceKey]*source
}

type sourceKey struct {
	pod       types.UID
	container string
}

// source is one (pod, container).
type source struct {
	idx       int
	key       sourceKey
	namespace string
	pod       string
	container string
	status    logs.SourceStatus

	reading  bool  // a reader goroutine is active
	stopping bool  // the reader was cancelled on purpose
	opened   bool  // a log was opened for the current container instance
	done     bool  // never opened again
	restarts int32 // restart count of the instance last opened
	resume   bool  // reopen after a gap (reconnect), with a resumed marker
	retries  int
	retryAt  *time.Timer
	cancel   context.CancelFunc

	// Where the last line was, to continue without repeating lines. Owned
	// by the reader while reading, by the loop otherwise.
	last   time.Time
	atLast int // lines received with timestamp last
}

func newStream(req logs.Request, deps Deps, opts Options, sink logs.Sink, st *store.Store) *stream {
	ctx, cancel := context.WithCancel(context.Background())
	s := &stream{
		id: req.StreamID, req: req, deps: deps, opts: opts, sink: sink, store: st,
		ctx: ctx, cancel: cancel,
		sem:       make(chan struct{}, opts.MaxConnecting),
		byKey:     map[sourceKey]*source{},
		flushed:   make(chan struct{}),
		stopFlush: make(chan struct{}),
		status:    logs.Status{StreamID: req.StreamID, Phase: logs.StreamStarting, Sources: []logs.SourceStatus{}},
		dirty:     true,
	}
	go s.flusher()
	return s
}

// event is something the loop handles.
type event struct {
	kind    eventKind
	pod     *corev1.Pod
	err     error
	src     *source
	readEnd readEnd
}

type eventKind int

const (
	evUpsert eventKind = iota
	evDelete
	evSynced
	evWatchError
	evOpened
	evReadEnd
	evRetry
)

type readEnd struct {
	err    error
	lines  int // lines appended by this reader
	last   time.Time
	atLast int
	lived  time.Duration
}

// run streams until the session ends (stale), the stream ends or Stop. m is
// nil for a pod target; run closes it.
func (s *stream) run(sess cluster.Session, m workload.Membership) {
	done := make(chan struct{})
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		if m != nil {
			m.Close()
		}
		return
	}
	s.running = true
	s.runDone = done
	s.mu.Unlock()
	ctx, cancel := context.WithCancel(s.ctx)
	stopAfter := context.AfterFunc(sess.Ctx, cancel)

	r := &run{s: s, ctx: ctx, sess: sess, m: m, pods: map[types.UID]*corev1.Pod{}, events: make(chan event, 256)}
	go func() {
		defer close(done)
		defer cancel()
		defer stopAfter()
		if m != nil {
			defer m.Close()
		}
		r.loop()
	}()
}

// run is one run of a stream, from Start or Resume until it ends.
type run struct {
	s      *stream
	ctx    context.Context
	sess   cluster.Session
	m      workload.Membership // nil for a pod target
	events chan event
	reads  sync.WaitGroup

	pods      map[types.UID]*corev1.Pod // every pod the watch reported, owned or not
	synced    bool                      // the watch listed
	snapshot  bool                      // follow off: the sources were fixed once synced
	watchErr  error
	ownersErr error
	ended     bool
}

// send delivers an event to the loop unless the run is over.
func (r *run) send(e event) {
	select {
	case r.events <- e:
	case <-r.ctx.Done():
	}
}

// PodHandler adapter.
type handler struct{ r *run }

func (h handler) Upsert(p *corev1.Pod) { h.r.send(event{kind: evUpsert, pod: p}) }
func (h handler) Delete(p *corev1.Pod) { h.r.send(event{kind: evDelete, pod: p}) }
func (h handler) Synced()              { h.r.send(event{kind: evSynced}) }
func (h handler) Error(err error)      { h.r.send(event{kind: evWatchError, err: err}) }

func (r *run) loop() {
	s := r.s
	sel := logs.PodSelection{Namespace: s.req.Target.Namespace}
	if r.m == nil {
		sel.Name = s.req.Target.Name
	} else {
		sel.Labels = r.m.Selector()
	}
	if err := s.deps.Pods.WatchPods(r.ctx, r.sess, sel, handler{r}); err != nil {
		s.setPhase(logs.StreamError, "Could not watch pods: "+redact.String(err.Error()))
		r.ended = true
		r.finish()
		return
	}
	var changed <-chan struct{}
	if r.m != nil {
		changed = r.m.Changed()
		r.checkOwners()
	}
	for {
		select {
		case <-r.ctx.Done():
			r.finish()
			return
		case <-changed:
			r.checkOwners()
			r.recheckAll()
		case e := <-r.events:
			r.handle(e)
		}
		if r.ended {
			r.finish()
			return
		}
		r.publish()
	}
}

func (r *run) handle(e event) {
	switch e.kind {
	case evUpsert:
		r.pods[e.pod.UID] = e.pod
		r.consider(e.pod)
	case evDelete:
		delete(r.pods, e.pod.UID)
		r.podGone(e.pod, true)
		if r.m == nil {
			r.s.setPhase(logs.StreamEnded, "The pod was deleted.")
			r.ended = true
		}
	case evSynced:
		r.synced = true
		if r.m == nil && len(r.pods) == 0 {
			r.s.setPhase(logs.StreamError, fmt.Sprintf("Pod %q not found.", r.s.req.Target.Name))
			r.ended = true
			return
		}
		r.takeSnapshot()
	case evWatchError:
		r.watchErr = e.err
	case evOpened:
		if !e.src.stopping {
			e.src.status.Phase, e.src.status.Message = logs.SourceStreaming, ""
		}
	case evReadEnd:
		r.readEnded(e.src, e.readEnd)
	case evRetry:
		e.src.retryAt = nil
		if p := r.pods[e.src.key.pod]; p != nil {
			r.update(e.src, p)
		}
	}
	r.checkEnd()
}

// checkOwners reads the membership's state: ownership that cannot be checked
// fails closed.
func (r *run) checkOwners() {
	synced, err := r.m.State()
	r.ownersErr = err
	if err != nil {
		for _, src := range r.s.sources {
			if !src.done {
				r.closeSource(src)
				src.status.Phase, src.status.Message = logs.SourceWaiting, ""
			}
		}
	}
	if synced && err == nil {
		r.takeSnapshot()
	}
}

// ownersReady reports whether Owns can decide.
func (r *run) ownersReady() bool {
	if r.m == nil {
		return true
	}
	synced, err := r.m.State()
	return synced && err == nil
}

// takeSnapshot fixes the sources when not following, once the pods and
// their owners are known: logs of what runs now, nothing that starts later.
func (r *run) takeSnapshot() {
	if !r.synced || !r.ownersReady() {
		return
	}
	if r.snapshot {
		return
	}
	r.recheckAll()
	if !r.s.req.Follow || r.s.req.Previous {
		r.snapshot = true
		for _, src := range r.s.sources {
			if !src.reading && !src.opened && !src.done {
				src.done = true
				src.status.Phase, src.status.Message = logs.SourceEnded, "not started"
			}
		}
	}
}

func (r *run) recheckAll() {
	for _, p := range r.pods {
		r.consider(p)
	}
}

// consider starts, updates or stops the sources of one pod.
func (r *run) consider(p *corev1.Pod) {
	if !r.ownersReady() {
		return // re-checked once owners are known
	}
	if !r.wanted(p) {
		r.podGone(p, false)
		return
	}
	for _, c := range r.containersOf(p) {
		k := sourceKey{p.UID, c}
		src := r.s.byKey[k]
		if src == nil {
			if r.snapshot {
				continue // follow off: only what ran when the snapshot was taken
			}
			src = r.s.addSource(k, p, c)
		}
		r.update(src, p)
	}
}

func (r *run) wanted(p *corev1.Pod) bool {
	if r.m != nil && !r.m.Owns(p) {
		return false
	}
	return len(r.s.req.Pods) == 0 || slices.Contains(r.s.req.Pods, p.Name)
}

func (r *run) containersOf(p *corev1.Pod) []string {
	switch c := r.s.req.Container; c {
	case logs.AllContainers:
		var names []string
		for _, x := range p.Spec.InitContainers {
			names = append(names, x.Name)
		}
		for _, x := range p.Spec.Containers {
			names = append(names, x.Name)
		}
		for _, x := range p.Spec.EphemeralContainers {
			names = append(names, x.Name)
		}
		return names
	case logs.DefaultContainer:
		if d := DefaultContainer(p.Annotations, p.Spec); d != "" {
			return []string{d}
		}
		return nil
	default:
		if hasContainer(p.Spec, c) {
			return []string{c}
		}
		return nil
	}
}

// update opens a source when its container is ready to be read.
func (r *run) update(src *source, p *corev1.Pod) {
	if src.reading || src.done || src.retryAt != nil || r.ctx.Err() != nil {
		return
	}
	cs := containerStatus(p, src.container)
	if r.s.req.Previous {
		if cs == nil || cs.LastTerminationState.Terminated == nil {
			if r.synced {
				src.done = true
				src.status.Phase, src.status.Message = logs.SourceEnded, "no previous container"
			}
			return
		}
		src.done = true // read once
		r.open(src, cs.RestartCount, logs.LogOptions{Container: src.container, Previous: true, TailLines: r.s.req.TailLines, SinceSeconds: r.s.req.SinceSeconds}, "")
		return
	}
	started := cs != nil && (cs.State.Running != nil || cs.State.Terminated != nil)
	if !started {
		if !src.opened {
			src.status.Phase, src.status.Message = logs.SourceWaiting, waitingReason(cs)
		}
		return
	}
	opts := logs.LogOptions{Container: src.container, Follow: r.s.req.Follow}
	switch {
	case !src.opened && src.last.IsZero():
		// First open: the options the user chose.
		opts.TailLines, opts.SinceSeconds = r.s.req.TailLines, r.s.req.SinceSeconds
		marker := ""
		if src.resume {
			marker = logs.MarkerResumed
		}
		r.open(src, cs.RestartCount, opts, marker)
	case !src.opened || src.resume:
		// Reconnecting: continue after the last line.
		opts.SinceTime = src.last
		r.open(src, cs.RestartCount, opts, logs.MarkerResumed)
	case r.s.req.Follow && cs.RestartCount > src.restarts:
		// A new instance of the container: all of its log.
		opts.SinceTime = src.last
		r.open(src, cs.RestartCount, opts, logs.MarkerRestarted)
	}
}

func (r *run) open(src *source, restarts int32, opts logs.LogOptions, marker string) {
	ctx, cancel := context.WithCancel(r.ctx)
	src.cancel = cancel
	src.reading, src.opened, src.resume = true, true, false
	src.restarts = restarts
	src.status.Phase, src.status.Message = logs.SourceWaiting, "connecting"
	rd := reader{s: r.s, src: src.idx, ns: src.namespace, pod: src.pod, last: src.last, atLast: src.atLast, skip: !opts.SinceTime.IsZero(), marker: marker}
	r.reads.Go(func() {
		defer cancel()
		end := rd.read(ctx, r.sess, opts, func() { r.send(event{kind: evOpened, src: src}) })
		// Never dropped: the loop, or finish once it exits, reads every
		// end, so the source's last position is kept for resuming.
		r.events <- event{kind: evReadEnd, src: src, readEnd: end}
	})
}

// readEnded decides what happens after a source's log ends.
func (r *run) readEnded(src *source, end readEnd) {
	src.reading = false
	src.cancel = nil
	src.last, src.atLast = end.last, end.atLast
	if src.stopping {
		// Closed on purpose. Unless it is done, it reopens after its last
		// line if its pod is wanted again.
		src.stopping, src.opened = false, false
		if p := r.pods[src.key.pod]; p != nil && !src.done && r.ownersReady() && r.wanted(p) {
			r.update(src, p)
		}
		return
	}
	err := end.err
	switch {
	case r.ctx.Err() != nil:
		return
	case apierrors.IsForbidden(err):
		src.done = true
		src.status.Phase, src.status.Message = logs.SourceForbidden, "no permission to read logs (pods/log)"
		return
	case apierrors.IsNotFound(err):
		src.done = true
		src.status.Phase, src.status.Message = logs.SourceEnded, "pod deleted"
		return
	case apierrors.IsBadRequest(err) && end.lines == 0:
		// Usually "container is waiting to start": try again when the pod
		// changes, or after a while.
		src.opened = src.opened && !src.last.IsZero()
		src.status.Phase, src.status.Message = logs.SourceWaiting, apiMessage(err)
		r.retryLater(src)
		return
	}
	if !r.s.req.Follow || r.s.req.Previous {
		src.done = true
		if err != nil && !errors.Is(err, io.EOF) {
			src.status.Phase, src.status.Message = logs.SourceError, redact.String(err.Error())
		} else {
			src.status.Phase, src.status.Message = logs.SourceEnded, ""
		}
		return
	}
	// Following: the kubelet ends the log when the container exits. A new
	// instance is opened by update when the pod shows it. If the container
	// is still running, the connection broke: reconnect.
	p := r.pods[src.key.pod]
	cs := containerStatus(p, src.container)
	switch {
	case cs != nil && cs.RestartCount > src.restarts:
		r.update(src, p)
	case cs != nil && cs.State.Running != nil:
		if end.lived > 10*time.Second {
			src.retries = 0
		}
		src.resume = true
		src.status.Phase, src.status.Message = logs.SourceWaiting, "reconnecting"
		r.retryLater(src)
	default:
		src.status.Phase, src.status.Message = logs.SourceEnded, "container exited"
		if p == nil {
			src.done = true
		}
	}
}

// retryLater calls update again after a backoff.
func (r *run) retryLater(src *source) {
	d := r.s.opts.RetryMin << min(src.retries, 10)
	d = min(d, r.s.opts.RetryMax)
	src.retries++
	src.retryAt = time.AfterFunc(d, func() { r.send(event{kind: evRetry, src: src}) })
}

// podGone stops a pod's sources: it was deleted, or is no longer wanted
// (released by its controller, or ownership cannot be checked).
func (r *run) podGone(p *corev1.Pod, deleted bool) {
	for _, src := range r.s.sources {
		if src.key.pod != p.UID || src.done {
			continue
		}
		if !deleted && !src.reading && src.retryAt == nil && src.status.Phase == logs.SourceEnded {
			continue // already stopped
		}
		r.closeSource(src)
		src.status.Phase, src.status.Message = logs.SourceEnded, "no longer selected"
		if deleted {
			src.done = true
			src.status.Message = "pod deleted"
		}
	}
}

// closeSource stops a source's reader or pending retry.
func (r *run) closeSource(src *source) {
	if src.retryAt != nil {
		src.retryAt.Stop()
		src.retryAt = nil
	}
	if src.cancel != nil {
		src.cancel()
		src.cancel = nil
		src.stopping = true
	}
}

// checkEnd ends a stream that is not following once every source is done.
func (r *run) checkEnd() {
	if r.ended || !r.snapshot {
		return
	}
	for _, src := range r.s.sources {
		if src.reading || !src.done {
			return
		}
	}
	r.s.setPhase(logs.StreamEnded, "")
	r.ended = true
}

// publish updates the status the flusher sends.
func (r *run) publish() {
	s := r.s
	phase, msg := logs.StreamStreaming, ""
	switch {
	case r.ownersErr != nil:
		phase, msg = logs.StreamError, r.ownersErr.Error()
	case r.watchErr != nil && apierrors.IsForbidden(r.watchErr):
		phase, msg = logs.StreamError, fmt.Sprintf("No permission to watch pods in %q.", s.req.Target.Namespace)
	case r.watchErr != nil:
		msg = "Pod watch failing: " + redact.String(r.watchErr.Error())
	case !r.synced || !r.ownersReady():
		phase = logs.StreamStarting
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !r.ended { // an ended run keeps the phase it ended with
		s.status.Phase, s.status.Message = phase, msg
	}
	s.status.Sources = s.status.Sources[:0]
	for _, src := range s.sources {
		s.status.Sources = append(s.status.Sources, src.status)
	}
	s.dirty = true
}

// finish stops the readers, waits for them and records why the run ended:
// it ended by itself (r.ended), Stop was called, or the connection ended.
func (r *run) finish() {
	s := r.s
	for _, src := range s.sources {
		if src.retryAt != nil {
			src.retryAt.Stop()
			src.retryAt = nil
		}
		if src.cancel != nil {
			src.cancel()
		}
	}
	// Drain events so readers blocked sending one can exit.
	drained := make(chan struct{})
	go func() { r.reads.Wait(); close(drained) }()
	for waiting := true; waiting; {
		select {
		case e := <-r.events:
			if e.kind == evReadEnd {
				e.src.reading, e.src.cancel, e.src.stopping = false, nil, false
				e.src.last, e.src.atLast = e.readEnd.last, e.readEnd.atLast
			}
		case <-drained:
			waiting = false
		}
	}
	stale := !r.ended && s.ctx.Err() == nil
	if stale {
		// Keep the lines; Resume continues each source after its last line.
		for _, src := range s.sources {
			if src.opened && !src.done {
				src.resume, src.opened = true, false
				src.status.Phase, src.status.Message = logs.SourceWaiting, "disconnected"
			}
		}
	}
	r.publish()
	if stale {
		s.setPhase(logs.StreamStale, "Connection lost.")
	}
	s.mu.Lock()
	s.running = false
	s.mu.Unlock()
}

// addSource adds a source; its index never changes.
func (s *stream) addSource(k sourceKey, p *corev1.Pod, container string) *source {
	src := &source{
		idx: len(s.sources), key: k, namespace: p.Namespace, pod: p.Name, container: container,
		status: logs.SourceStatus{Pod: p.Name, Container: container, Phase: logs.SourceWaiting},
	}
	s.sources = append(s.sources, src)
	s.byKey[k] = src
	return src
}

func (s *stream) setPhase(p logs.StreamPhase, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.Phase, s.status.Message = p, msg
	s.dirty = true
}

// appendLines stores lines from one source and queues them for the UI.
// Queued lines beyond MaxBatch are dropped from the queue (not the store)
// and counted as skipped.
func (s *stream) appendLines(recs []store.Record, marker *string, src int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if *marker != "" {
		s.markers = append(s.markers, s.store.Mark(src, *marker))
		*marker = ""
	}
	first, err := s.store.Append(recs)
	if err != nil {
		return err
	}
	for i, rec := range recs {
		s.pending = append(s.pending, logs.Line{Seq: first + uint64(i), Source: rec.Source, Time: rec.Time, Text: rec.Text})
	}
	if over := len(s.pending) - s.opts.MaxBatch; over > 0 {
		s.skipped += over
		s.pending = append(s.pending[:0], s.pending[over:]...)
	}
	return nil
}

// flusher sends the pending lines and status at most every FlushEvery.
func (s *stream) flusher() {
	defer close(s.flushed)
	t := time.NewTicker(s.opts.FlushEvery)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			s.flush()
		case <-s.stopFlush:
			s.flush()
			return
		}
	}
}

func (s *stream) flush() {
	s.mu.Lock()
	var st *logs.Status
	if s.dirty {
		c := s.status
		c.Sources = slices.Clone(s.status.Sources)
		st = &c
		s.dirty = false
	}
	var b *logs.Batch
	if len(s.pending) > 0 || len(s.markers) > 0 || s.skipped > 0 {
		first, total := s.store.Bounds()
		b = &logs.Batch{StreamID: s.id, Lines: s.pending, Markers: s.markers, Skipped: s.skipped, First: first, Total: total}
		s.pending, s.markers, s.skipped = make([]logs.Line, 0, len(s.pending)), nil, 0
	}
	s.mu.Unlock()
	// Status first, so the UI knows the sources lines refer to.
	if st != nil {
		s.sink.Status(*st)
	}
	if b != nil {
		s.sink.Lines(*b)
	}
}

// stop ends the stream and deletes its lines.
func (s *stream) stop() {
	s.cancel()
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	done := s.runDone
	s.mu.Unlock()
	if done != nil {
		<-done
	}
	close(s.stopFlush)
	<-s.flushed
	_ = s.store.Close()
}

// waitRun waits for the current run to exit. For tests.
func (s *stream) waitRun() {
	s.mu.Lock()
	done := s.runDone
	s.mu.Unlock()
	if done != nil {
		<-done
	}
}

// reader reads one source's log.
type reader struct {
	s      *stream
	src    int
	ns     string
	pod    string
	last   time.Time
	atLast int
	skip   bool   // skip lines up to (last, atLast): continuing after a gap
	marker string // emitted before the first new line
}

const readChunk = 1000

func (rd *reader) read(ctx context.Context, sess cluster.Session, opts logs.LogOptions, opened func()) readEnd {
	end := readEnd{last: rd.last, atLast: rd.atLast}
	select {
	case rd.s.sem <- struct{}{}:
	case <-ctx.Done():
		end.err = ctx.Err()
		return end
	}
	rc, err := rd.s.deps.Opener.OpenLog(ctx, sess, rd.ns, rd.pod, opts)
	<-rd.s.sem
	if err != nil {
		end.err = err
		return end
	}
	defer func() { _ = rc.Close() }()
	opened()
	started := time.Now()
	lr := newLineReader(rc)
	batch := make([]store.Record, 0, readChunk)
	skipLast, skipN := rd.last, rd.atLast
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := rd.s.appendLines(batch, &rd.marker, rd.src)
		end.lines += len(batch)
		batch = batch[:0]
		return err
	}
	for {
		raw, cut, ok, rerr := lr.next()
		if ok {
			t, text := parse(raw, cut)
			keep := true
			if rd.skip {
				switch {
				case t.IsZero() || t.Before(skipLast):
					keep = false
				case t.Equal(skipLast) && skipN > 0:
					skipN--
					keep = false
				default:
					rd.skip = false
				}
			}
			if keep {
				if !t.IsZero() && t.Equal(end.last) {
					end.atLast++
				} else if !t.IsZero() {
					end.last, end.atLast = t, 1
				}
				batch = append(batch, store.Record{Source: rd.src, Time: t, Text: text})
			}
			if len(batch) >= readChunk || (!lr.buffered() && rerr == nil) {
				if err := flush(); err != nil {
					end.err = err
					break
				}
			}
		}
		if rerr != nil {
			if err := flush(); err != nil {
				rerr = err
			}
			if !errors.Is(rerr, io.EOF) {
				end.err = rerr
			}
			break
		}
	}
	end.lived = time.Since(started)
	return end
}

func containerStatus(p *corev1.Pod, name string) *corev1.ContainerStatus {
	if p == nil {
		return nil
	}
	for _, list := range [][]corev1.ContainerStatus{p.Status.ContainerStatuses, p.Status.InitContainerStatuses, p.Status.EphemeralContainerStatuses} {
		for i := range list {
			if list[i].Name == name {
				return &list[i]
			}
		}
	}
	return nil
}

func waitingReason(cs *corev1.ContainerStatus) string {
	if cs != nil && cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
		return cs.State.Waiting.Reason
	}
	return "waiting to start"
}

func apiMessage(err error) string {
	var s apierrors.APIStatus
	if errors.As(err, &s) && s.Status().Message != "" {
		return redact.String(s.Status().Message)
	}
	return redact.String(err.Error())
}

// DefaultContainer returns the container `kubectl logs` would pick: the
// default-container annotation if it names a container, else the first
// container.
func DefaultContainer(annotations map[string]string, spec corev1.PodSpec) string {
	if d := annotations[defaultContainerAnnotation]; d != "" && hasContainer(spec, d) {
		return d
	}
	if len(spec.Containers) > 0 {
		return spec.Containers[0].Name
	}
	return ""
}

func hasContainer(spec corev1.PodSpec, name string) bool {
	for _, c := range spec.Containers {
		if c.Name == name {
			return true
		}
	}
	for _, c := range spec.InitContainers {
		if c.Name == name {
			return true
		}
	}
	for _, c := range spec.EphemeralContainers {
		if c.Name == name {
			return true
		}
	}
	return false
}
