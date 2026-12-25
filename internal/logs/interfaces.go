package logs

import (
	"context"
	"io"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"

	"kuberoot.in/kuberoot/internal/cluster"
	"kuberoot.in/kuberoot/internal/resources"
)

// LogOptions are the options of one container's log request. Timestamps are
// always requested: the stream parses them, so the UI can show or hide them
// without a restart, and resuming can skip lines it already has.
type LogOptions struct {
	Container    string
	Follow       bool
	Previous     bool
	TailLines    int64     // 0 = all
	SinceSeconds int64     // 0 = no limit
	SinceTime    time.Time // zero = none; used instead of SinceSeconds when set
}

// Opener opens one container's log. The reader ends when the log does (a
// container exits while following) or ctx is done.
type Opener interface {
	OpenLog(ctx context.Context, s cluster.Session, namespace, pod string, opts LogOptions) (io.ReadCloser, error)
}

// PodSelection picks the pods in one namespace: one pod by name, or the
// pods matching a label selector.
type PodSelection struct {
	Namespace string
	Name      string          // one pod, when set
	Labels    labels.Selector // when Name is ""
}

// PodHandler receives a pod watch's events. Calls are never concurrent.
type PodHandler interface {
	Upsert(pod *corev1.Pod)
	Delete(pod *corev1.Pod)
	// Synced is called once the initial list has been delivered.
	Synced()
	// Error reports that the watch is failing (e.g. forbidden); nil means
	// it works again.
	Error(err error)
}

// PodWatcher watches full pod objects, which carry the container states and
// restart counts the M2 table rows do not.
type PodWatcher interface {
	// WatchPods calls h until ctx is done. It returns once the watch is
	// started.
	WatchPods(ctx context.Context, s cluster.Session, sel PodSelection, h PodHandler) error
}

// PodReader reads pods and pod templates, to list a target's containers.
type PodReader interface {
	Pod(ctx context.Context, s cluster.Session, namespace, name string) (*corev1.Pod, error)
	Pods(ctx context.Context, s cluster.Session, sel PodSelection) ([]corev1.Pod, error)
	// Template returns a workload's pod template.
	Template(ctx context.Context, s cluster.Session, ref resources.ObjectRef) (*corev1.PodTemplateSpec, error)
}

// Sink receives the output of one stream. Calls for one stream are never
// concurrent with each other.
type Sink interface {
	Lines(Batch)
	Status(Status)
}
