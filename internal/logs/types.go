// Package logs defines the types and interfaces for streaming container logs
// (proposal 0003). Implementations live in subpackages: kube talks to the
// cluster, store keeps a stream's received lines on disk, and stream runs
// the pipeline from pods to the UI. Only kube calls client-go.
package logs

import (
	"time"

	"kuberoot.in/kuberoot/internal/resources"
)

// Container names a container for Request.Container.
const (
	DefaultContainer = ""  // the pod's default container
	AllContainers    = "*" // every container, init and ephemeral included
)

// Containers lists what a target's logs can be narrowed to.
type Containers struct {
	// Default is the container shown when Request.Container is
	// DefaultContainer. It is "" for a Service, whose pods each use their
	// own default.
	Default    string      `json:"default"`
	Containers []Container `json:"containers"`
	// Pods are a workload's or Service's pods, for the pod picker.
	Pods []string `json:"pods,omitempty"`
}

// Container kinds.
const (
	KindContainer = "container"
	KindInit      = "init"
	KindEphemeral = "ephemeral"
)

// Container is one container of a pod or pod template.
type Container struct {
	Name string `json:"name"`
	Kind string `json:"kind"` // container | init | ephemeral
}

// Request starts a stream. The UI chooses StreamID, so it can route events
// for the stream before Start returns.
type Request struct {
	StreamID     string              `json:"streamId"`
	Target       resources.ObjectRef `json:"target"`         // a pod, workload or Service
	Container    string              `json:"container"`      // DefaultContainer, AllContainers or a name
	Pods         []string            `json:"pods,omitempty"` // workloads and Services: chosen pods; empty = all
	Follow       bool                `json:"follow"`
	Previous     bool                `json:"previous"`
	TailLines    int64               `json:"tailLines"`    // per container; 0 = all
	SinceSeconds int64               `json:"sinceSeconds"` // 0 = no limit
	// Resume continues a stale stream with the same ID: its lines are kept
	// and each source continues after its last line.
	Resume bool `json:"resume"`
}

// Line is one log line. Short JSON keys keep busy streams small.
type Line struct {
	Seq    uint64    `json:"n"`
	Source int       `json:"s"` // index into Status.Sources
	Time   time.Time `json:"t"`
	Text   string    `json:"x"`
}

// Marker kinds.
const (
	MarkerRestarted = "restarted" // the source's container restarted
	MarkerResumed   = "resumed"   // the source reconnected after a gap
)

// Marker is a note between lines: it goes before the line with Seq.
type Marker struct {
	Seq    uint64 `json:"n"`
	Source int    `json:"s"`
	Kind   string `json:"k"`
}

// Batch is the live output of a stream since the previous batch.
type Batch struct {
	StreamID string   `json:"streamId"`
	Lines    []Line   `json:"lines"`
	Markers  []Marker `json:"markers,omitempty"`
	Skipped  int      `json:"skipped,omitempty"` // stored but not sent live, before Lines
	// First is the oldest seq still in the store; above 0, the store's size
	// cap has dropped older lines.
	First uint64 `json:"first"`
	Total uint64 `json:"total"` // lines received so far
}

// View selects which lines a page reads.
type View string

// Views.
const (
	ViewAll View = "all"
	// ViewMatching (lines matching the search) comes with search.
)

// Page is a run of stored lines, oldest first.
type Page struct {
	Lines   []Line   `json:"lines"`
	Markers []Marker `json:"markers,omitempty"`
	AtStart bool     `json:"atStart"` // no older lines in the store
	AtEnd   bool     `json:"atEnd"`   // no newer lines yet
}

// StreamPhase is the lifecycle state of a stream.
type StreamPhase string

// Stream phases.
const (
	StreamStarting  StreamPhase = "starting"  // finding pods
	StreamStreaming StreamPhase = "streaming" // sources are open or waiting
	StreamEnded     StreamPhase = "ended"     // nothing more will arrive
	StreamStale     StreamPhase = "stale"     // connection lost; Resume continues it
	StreamError     StreamPhase = "error"     // the stream could not run
)

// SourcePhase is the state of one (pod, container) source.
type SourcePhase string

// Source phases.
const (
	SourceWaiting   SourcePhase = "waiting"   // the container has not started, or is queued
	SourceStreaming SourcePhase = "streaming" // the log is open
	SourceEnded     SourcePhase = "ended"     // the log ended (container exited, pod gone)
	SourceForbidden SourcePhase = "forbidden" // no permission for pods/log
	SourceError     SourcePhase = "error"
)

// Status describes a stream and its sources. Sources only grow, so a Line's
// Source index never changes during a stream.
type Status struct {
	StreamID string         `json:"streamId"`
	Phase    StreamPhase    `json:"phase"`
	Sources  []SourceStatus `json:"sources"`
	Message  string         `json:"message,omitempty"`
}

// SourceStatus is the state of one source.
type SourceStatus struct {
	Pod       string      `json:"pod"`
	Container string      `json:"container"`
	Phase     SourcePhase `json:"phase"`
	Message   string      `json:"message,omitempty"`
}
