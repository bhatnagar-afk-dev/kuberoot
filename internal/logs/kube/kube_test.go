package kube

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/rest"

	"kuberoot.in/kuberoot/internal/cluster"
	"kuberoot.in/kuberoot/internal/logs"
)

func session(t *testing.T, h http.Handler) cluster.Session {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return cluster.Session{ContextID: "c", Ctx: ctx, Config: &rest.Config{Host: srv.URL}}
}

func status(w http.ResponseWriter, code int, reason metav1.StatusReason, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
		Status:   metav1.StatusFailure, Code: int32(code), Reason: reason, Message: msg,
	})
}

func TestOpenLog(t *testing.T) {
	var mu sync.Mutex
	var query string
	release := make(chan struct{})
	s := session(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		query = r.URL.RawQuery
		mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/namespaces/ns/pods/web/log":
			f := w.(http.Flusher)
			_, _ = io.WriteString(w, "2026-12-25T10:00:00Z one\n")
			f.Flush()
			if r.URL.Query().Get("follow") == "true" {
				<-release
				_, _ = io.WriteString(w, "2026-12-25T10:00:01Z two\n")
			}
		case "/api/v1/namespaces/ns/pods/waiting/log":
			status(w, http.StatusBadRequest, metav1.StatusReasonBadRequest, `container "app" in pod "waiting" is waiting to start: ContainerCreating`)
		case "/api/v1/namespaces/ns/pods/secret/log":
			status(w, http.StatusForbidden, metav1.StatusReasonForbidden, `pods "secret" is forbidden`)
		default:
			http.NotFound(w, r)
		}
	}))
	var c Client

	since := time.Date(2026, 12, 25, 10, 0, 0, 500, time.UTC)
	rc, err := c.OpenLog(context.Background(), s, "ns", "web", logs.LogOptions{Container: "app", Follow: true, TailLines: 50, SinceTime: since, SinceSeconds: 99})
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(rc)
	line, _ := br.ReadString('\n')
	if line != "2026-12-25T10:00:00Z one\n" {
		t.Fatalf("first line %q", line)
	}
	mu.Lock()
	q := query
	mu.Unlock()
	for _, want := range []string{"container=app", "follow=true", "tailLines=50", "timestamps=true", "sinceTime=2026-12-25T10%3A00%3A00Z"} {
		if !strings.Contains(q, want) {
			t.Errorf("query %q lacks %s", q, want)
		}
	}
	if strings.Contains(q, "sinceSeconds") {
		t.Errorf("query %q has both since options", q)
	}
	close(release) // follow: more arrives, then the log ends
	rest, _ := io.ReadAll(br)
	if string(rest) != "2026-12-25T10:00:01Z two\n" {
		t.Fatalf("rest %q", rest)
	}
	_ = rc.Close()

	if _, err := c.OpenLog(context.Background(), s, "ns", "web", logs.LogOptions{Previous: true, SinceSeconds: 30}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	q = query
	mu.Unlock()
	if !strings.Contains(q, "previous=true") || !strings.Contains(q, "sinceSeconds=30") || strings.Contains(q, "tailLines") {
		t.Errorf("query %q", q)
	}

	_, err = c.OpenLog(context.Background(), s, "ns", "waiting", logs.LogOptions{})
	if !apierrors.IsBadRequest(err) || !strings.Contains(err.Error(), "waiting to start") {
		t.Errorf("waiting: %v", err)
	}
	if _, err = c.OpenLog(context.Background(), s, "ns", "secret", logs.LogOptions{}); !apierrors.IsForbidden(err) {
		t.Errorf("secret: %v", err)
	}
}

func TestClientPerSession(t *testing.T) {
	s := session(t, http.NotFoundHandler())
	var c Client
	a, _ := c.core(s)
	b, _ := c.core(s)
	if a != b {
		t.Error("client not reused for the same session")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s2 := s
	s2.Ctx = ctx // a new connection to the same context
	if d, _ := c.core(s2); d == a {
		t.Error("client reused across connections")
	}
}

func podJSON(name, rv string) string {
	return fmt.Sprintf(`{"kind":"Pod","apiVersion":"v1","metadata":{"name":%q,"namespace":"ns","uid":"u-%s","resourceVersion":%q,"labels":{"app":"web"}}}`, name, name, rv)
}

type recorder struct {
	mu     sync.Mutex
	events []string
	synced chan struct{}
}

func (r *recorder) add(s string) {
	r.mu.Lock()
	r.events = append(r.events, s)
	r.mu.Unlock()
}
func (r *recorder) Upsert(p *corev1.Pod) { r.add("upsert " + p.Name) }
func (r *recorder) Delete(p *corev1.Pod) { r.add("delete " + p.Name) }
func (r *recorder) Synced()              { r.add("synced"); close(r.synced) }
func (r *recorder) Error(err error) {
	if err == nil {
		r.add("error nil")
	} else {
		r.add("error")
	}
}

func (r *recorder) get() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

func TestWatchPods(t *testing.T) {
	var mu sync.Mutex
	var selectors []string
	s := session(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		selectors = append(selectors, r.URL.Query().Get("labelSelector"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("watch") == "true" {
			f := w.(http.Flusher)
			_, _ = fmt.Fprintf(w, `{"type":"ADDED","object":%s}`+"\n", podJSON("web-2", "11"))
			f.Flush()
			_, _ = fmt.Fprintf(w, `{"type":"DELETED","object":%s}`+"\n", podJSON("web-1", "12"))
			f.Flush()
			<-r.Context().Done()
			return
		}
		_, _ = fmt.Fprintf(w, `{"kind":"PodList","apiVersion":"v1","metadata":{"resourceVersion":"10"},"items":[%s]}`, podJSON("web-1", "9"))
	}))
	var c Client
	rec := &recorder{synced: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sel := logs.PodSelection{Namespace: "ns", Labels: labels.SelectorFromSet(labels.Set{"app": "web"})}
	if err := c.WatchPods(ctx, s, sel, rec); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	for len(rec.get()) < 4 {
		select {
		case <-deadline:
			t.Fatalf("events = %v", rec.get())
		case <-time.After(10 * time.Millisecond):
		}
	}
	got := strings.Join(rec.get(), ", ")
	if !strings.HasPrefix(got, "upsert web-1") || !strings.Contains(got, "synced") || !strings.Contains(got, "upsert web-2") || !strings.Contains(got, "delete web-1") {
		t.Errorf("events = %s", got)
	}
	mu.Lock()
	for _, s := range selectors {
		if s != "app=web" {
			t.Errorf("label selector %q", s)
		}
	}
	mu.Unlock()

	if err := c.WatchPods(ctx, s, logs.PodSelection{Namespace: "ns"}, rec); err == nil {
		t.Error("watched every pod in the namespace")
	}
}

func TestWatchPodsForbidden(t *testing.T) {
	s := session(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		status(w, http.StatusForbidden, metav1.StatusReasonForbidden, "pods is forbidden")
	}))
	var c Client
	errs := make(chan error, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := errHandler(errs)
	if err := c.WatchPods(ctx, s, logs.PodSelection{Namespace: "ns", Name: "web"}, h); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errs:
		if !apierrors.IsForbidden(err) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no error reported")
	}
}

type errHandler chan error

func (errHandler) Upsert(*corev1.Pod) {}
func (errHandler) Delete(*corev1.Pod) {}
func (errHandler) Synced()            {}
func (e errHandler) Error(err error)  { e <- err }

func TestPodsAndTemplate(t *testing.T) {
	s := session(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/namespaces/ns/pods":
			if r.URL.Query().Get("fieldSelector") != "metadata.name=web-1" {
				t.Errorf("field selector %q", r.URL.Query().Get("fieldSelector"))
			}
			_, _ = fmt.Fprintf(w, `{"kind":"PodList","apiVersion":"v1","metadata":{},"items":[%s]}`, podJSON("web-1", "1"))
		default:
			http.NotFound(w, r)
		}
	}))
	var c Client
	pods, err := c.Pods(context.Background(), s, logs.PodSelection{Namespace: "ns", Name: "web-1"})
	if err != nil || len(pods) != 1 || pods[0].Name != "web-1" {
		t.Fatalf("Pods = %v, %v", pods, err)
	}
}
