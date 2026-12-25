package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/wailsapp/wails/v3/pkg/application"

	"kuberoot.in/kuberoot/internal/logs"
	"kuberoot.in/kuberoot/internal/logs/kube"
	"kuberoot.in/kuberoot/internal/logs/store"
	"kuberoot.in/kuberoot/internal/logs/stream"
	"kuberoot.in/kuberoot/internal/resources"
	"kuberoot.in/kuberoot/internal/resources/workload"
	"kuberoot.in/kuberoot/internal/settings"
)

// storeSizes are the size caps, in MB, a stream's received lines can have.
var storeSizes = []int{25, 50, 100, 250}

// defaultLogSettings are the Logs tab's options until the user changes them.
var defaultLogSettings = settings.Logs{TailLines: 1000, Wrap: true, StoreMB: 100}

// Events emitted to the UI for log streams.
const (
	EventLogLines  = "logs:lines"
	EventLogStatus = "logs:status"
)

func init() {
	application.RegisterEvent[logs.Batch](EventLogLines)
	application.RegisterEvent[logs.Status](EventLogStatus)
}

// errLogsUnavailable is returned when the line store could not be created.
var errLogsUnavailable = errors.New("logs are not available: the line store could not be created")

// LogService streams container logs to the UI: a pod's, or merged across the
// pods of a workload or Service. Lines and status arrive as events for the
// stream ID the UI chose; received lines are kept on disk and read back
// with Lines.
type LogService struct {
	clusters  *ClusterService
	resources *ResourceService
	emit      func(name string, data any)
	base      func() (string, error) // where line stores live

	root    *store.Root
	streams *stream.Manager
}

// NewLogService returns a log service. Register it after clusters and
// resources: it uses their connections and informer cache.
func NewLogService(clusters *ClusterService, res *ResourceService) *LogService {
	return &LogService{clusters: clusters, resources: res, emit: clusters.emit, base: store.DefaultBase}
}

// ServiceStartup creates this instance's line store directory, deleting what
// a crashed instance left behind, and the stream manager.
func (s *LogService) ServiceStartup(context.Context, application.ServiceOptions) error {
	s.start()
	return nil
}

func (s *LogService) start() {
	base, err := s.base()
	if err == nil {
		s.root, err = store.NewRoot(base)
	}
	if err != nil {
		// The rest of the app works without logs.
		slog.Error("log line store unavailable", "err", err)
	}
	client := &kube.Client{}
	s.streams = stream.New(stream.Deps{
		Conns:   sessions{s.clusters},
		Opener:  client,
		Pods:    client,
		Reader:  client,
		Matcher: workload.Matcher{Subscriber: s.resources.informers},
		Stores: func() (*store.Store, error) {
			if s.root == nil {
				return nil, errLogsUnavailable
			}
			return s.root.Open(store.Options{MaxBytes: int64(s.Settings().StoreMB) << 20})
		},
	}, func(string) logs.Sink { return logSink{s.emit} }, stream.Options{})
}

// ServiceShutdown stops every stream and deletes the received lines.
func (s *LogService) ServiceShutdown() error {
	if s.streams != nil {
		s.streams.Close()
	}
	if s.root != nil {
		return s.root.Close()
	}
	return nil
}

// Containers lists a target's containers and, for a workload or Service,
// its pods.
func (s *LogService) Containers(ref resources.ObjectRef) (logs.Containers, error) {
	return s.streams.Containers(ref)
}

// Start starts a stream. req.StreamID is chosen by the UI and must not be in
// use, unless req.Resume continues that stale stream. Lines follow as
// logs:lines events, status as logs:status.
func (s *LogService) Start(req logs.Request) error {
	return s.streams.Start(req)
}

// Stop ends a stream and deletes its received lines.
func (s *LogService) Stop(streamID string) {
	s.streams.Stop(streamID)
}

// Lines reads received lines of a stream: up to count lines from fromSeq
// on, or, with a negative count, up to -count lines ending at fromSeq.
func (s *LogService) Lines(streamID string, view logs.View, fromSeq uint64, count int) (logs.Page, error) {
	return s.streams.Lines(streamID, view, fromSeq, count)
}

// Settings returns the Logs tab's options, remembered app-wide.
func (s *LogService) Settings() settings.Logs {
	if s.clusters.settings == nil {
		return defaultLogSettings
	}
	if l := s.clusters.settings.Get().Logs; l != nil {
		return *l
	}
	return defaultLogSettings
}

// SaveSettings remembers the Logs tab's options. The size cap applies to
// streams started afterwards.
func (s *LogService) SaveSettings(l settings.Logs) error {
	switch {
	case l.TailLines < 0:
		return errors.New("tail lines must not be negative")
	case !slices.Contains(storeSizes, l.StoreMB):
		return fmt.Errorf("size cap must be one of %v MB", storeSizes)
	case s.clusters.settings == nil:
		return errors.New("settings are not available")
	}
	return s.clusters.settings.Update(func(c *settings.Settings) { c.Logs = &l })
}

// logSink forwards a stream's output to the UI as events.
type logSink struct{ emit func(name string, data any) }

func (l logSink) Lines(b logs.Batch)    { l.emit(EventLogLines, b) }
func (l logSink) Status(st logs.Status) { l.emit(EventLogStatus, st) }
