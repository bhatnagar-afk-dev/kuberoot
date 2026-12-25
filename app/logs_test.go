package app

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"kuberoot.in/kuberoot/internal/cluster"
	"kuberoot.in/kuberoot/internal/logs"
	"kuberoot.in/kuberoot/internal/resources"
	"kuberoot.in/kuberoot/internal/settings"
)

func newTestLogService(t *testing.T) (*LogService, string) {
	t.Helper()
	res := newTestResourceService(t)
	s := NewLogService(res.clusters, res)
	base := filepath.Join(t.TempDir(), "logs")
	s.base = func() (string, error) { return base, nil }
	s.start()
	t.Cleanup(func() { _ = s.ServiceShutdown() })
	return s, base
}

func TestLogStartNotConnected(t *testing.T) {
	s, _ := newTestLogService(t)
	id := s.clusters.store.Contexts()[0].ID
	req := logs.Request{StreamID: "l1", Target: resources.ObjectRef{ContextID: id, Type: podsType, Namespace: "ns", Name: "web"}, Follow: true}
	if err := s.Start(req); err == nil || err.Error() != cluster.ErrNotConnected.Error() {
		t.Fatalf("err = %v, want %v", err, cluster.ErrNotConnected)
	}
	if _, err := s.Lines("l1", logs.ViewAll, 0, 10); err == nil {
		t.Error("Lines of a stream that never started succeeded")
	}
	if _, err := s.Containers(req.Target); err == nil {
		t.Error("Containers succeeded without a connection")
	}
	s.Stop("l1") // never started: ignored
}

func TestLogServiceShutdownRemovesLines(t *testing.T) {
	s, base := newTestLogService(t)
	if s.root == nil {
		t.Fatal("no line store root")
	}
	dir := s.root.Dir()
	if filepath.Dir(dir) != base {
		t.Fatalf("instance dir %s is not under %s", dir, base)
	}
	if err := s.ServiceShutdown(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("instance dir still there: %v", err)
	}
}

func TestLogServiceWithoutStore(t *testing.T) {
	res := newTestResourceService(t)
	s := NewLogService(res.clusters, res)
	s.base = func() (string, error) { return "", errors.New("no cache dir") }
	s.start()
	t.Cleanup(func() { _ = s.ServiceShutdown() })
	err := s.Start(logs.Request{StreamID: "l1", Target: resources.ObjectRef{ContextID: "x", Type: podsType, Namespace: "ns", Name: "web"}})
	if !errors.Is(err, errLogsUnavailable) {
		t.Fatalf("err = %v", err)
	}
}

func TestLogSink(t *testing.T) {
	type event struct {
		name string
		data any
	}
	var got []event
	sink := logSink{emit: func(name string, data any) { got = append(got, event{name, data}) }}
	sink.Status(logs.Status{StreamID: "l1", Phase: logs.StreamStreaming})
	sink.Lines(logs.Batch{StreamID: "l1", Total: 3})
	if len(got) != 2 || got[0].name != EventLogStatus || got[1].name != EventLogLines || got[1].data.(logs.Batch).Total != 3 {
		t.Fatalf("events = %+v", got)
	}
}

func TestLogSettings(t *testing.T) {
	s, _ := newTestLogService(t)
	if got := s.Settings(); got != defaultLogSettings {
		t.Fatalf("defaults = %+v", got)
	}
	want := settings.Logs{TailLines: 0, Timestamps: true, Wrap: false, StoreMB: 250}
	if err := s.SaveSettings(want); err != nil {
		t.Fatal(err)
	}
	if got := s.Settings(); got != want {
		t.Fatalf("saved = %+v", got)
	}
	for _, bad := range []settings.Logs{{TailLines: -1, StoreMB: 100}, {StoreMB: 7}} {
		if err := s.SaveSettings(bad); err == nil {
			t.Errorf("saved %+v", bad)
		}
	}
	if got := s.Settings(); got != want {
		t.Errorf("after bad saves = %+v", got)
	}
}
