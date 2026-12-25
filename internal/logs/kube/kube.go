// Package kube implements the logs interfaces over client-go: log requests,
// the pod watch and pod and template reads. It is the only logs package that
// calls client-go.
package kube

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	k8scache "k8s.io/client-go/tools/cache"

	"kuberoot.in/kuberoot/internal/cluster"
	"kuberoot.in/kuberoot/internal/logs"
	"kuberoot.in/kuberoot/internal/resources"
)

// Client implements logs.Opener, logs.PodWatcher and logs.PodReader. It keeps
// one typed client per connected cluster and replaces it when the
// connection is replaced. It is safe for concurrent use; the zero value is
// ready.
type Client struct {
	mu      sync.Mutex
	clients map[string]entry // by context ID
}

type entry struct {
	ctx    context.Context // the session's; done when the connection ends
	client corev1client.CoreV1Interface
}

var (
	_ logs.Opener     = (*Client)(nil)
	_ logs.PodWatcher = (*Client)(nil)
	_ logs.PodReader  = (*Client)(nil)
)

func (c *Client) core(s cluster.Session) (corev1client.CoreV1Interface, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.clients[s.ContextID]; ok && e.ctx == s.Ctx && s.Ctx.Err() == nil {
		return e.client, nil
	}
	for id, e := range c.clients {
		if e.ctx.Err() != nil {
			delete(c.clients, id)
		}
	}
	cl, err := corev1client.NewForConfig(s.Config)
	if err != nil {
		return nil, fmt.Errorf("core client: %w", err)
	}
	if c.clients == nil {
		c.clients = map[string]entry{}
	}
	c.clients[s.ContextID] = entry{ctx: s.Ctx, client: cl}
	return cl, nil
}

// OpenLog implements logs.Opener.
func (c *Client) OpenLog(ctx context.Context, s cluster.Session, namespace, pod string, opts logs.LogOptions) (io.ReadCloser, error) {
	cl, err := c.core(s)
	if err != nil {
		return nil, err
	}
	return cl.Pods(namespace).GetLogs(pod, podLogOptions(opts)).Stream(ctx)
}

func podLogOptions(o logs.LogOptions) *corev1.PodLogOptions {
	p := &corev1.PodLogOptions{
		Container:  o.Container,
		Follow:     o.Follow,
		Previous:   o.Previous,
		Timestamps: true,
	}
	if o.TailLines > 0 {
		p.TailLines = &o.TailLines
	}
	switch {
	case !o.SinceTime.IsZero():
		// The API takes whole seconds; the caller skips what it already has.
		t := metav1.NewTime(o.SinceTime)
		p.SinceTime = &t
	case o.SinceSeconds > 0:
		p.SinceSeconds = &o.SinceSeconds
	}
	return p
}

// Pod implements logs.PodReader.
func (c *Client) Pod(ctx context.Context, s cluster.Session, namespace, name string) (*corev1.Pod, error) {
	cl, err := c.core(s)
	if err != nil {
		return nil, err
	}
	return cl.Pods(namespace).Get(ctx, name, metav1.GetOptions{})
}

// Pods implements logs.PodReader.
func (c *Client) Pods(ctx context.Context, s cluster.Session, sel logs.PodSelection) ([]corev1.Pod, error) {
	cl, err := c.core(s)
	if err != nil {
		return nil, err
	}
	list, err := cl.Pods(sel.Namespace).List(ctx, listOptions(sel))
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

// Template implements logs.PodReader. It reads spec.template of any object
// with the dynamic client.
func (c *Client) Template(ctx context.Context, s cluster.Session, ref resources.ObjectRef) (*corev1.PodTemplateSpec, error) {
	obj, err := s.Dynamic.Resource(ref.Type.GVR()).Namespace(ref.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	raw, found, err := unstructured.NestedMap(obj.Object, "spec", "template")
	if err != nil || !found {
		return nil, fmt.Errorf("%s %s has no pod template", ref.Type.Kind, ref.Name)
	}
	var t corev1.PodTemplateSpec
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &t); err != nil {
		return nil, fmt.Errorf("read spec.template: %w", err)
	}
	return &t, nil
}

func listOptions(sel logs.PodSelection) metav1.ListOptions {
	var o metav1.ListOptions
	if sel.Name != "" {
		o.FieldSelector = fields.OneTermEqualSelector("metadata.name", sel.Name).String()
	} else if sel.Labels != nil {
		o.LabelSelector = sel.Labels.String()
	}
	return o
}

// WatchPods implements logs.PodWatcher with an informer of its own, which
// lists again after a watch expires and stops with ctx.
func (c *Client) WatchPods(ctx context.Context, s cluster.Session, sel logs.PodSelection, h logs.PodHandler) error {
	cl, err := c.core(s)
	if err != nil {
		return err
	}
	if sel.Name == "" && (sel.Labels == nil || sel.Labels.Empty()) {
		return errors.New("refusing to watch every pod: no name or selector")
	}
	w := &watcher{h: h}
	lw := &k8scache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
			applySelection(&o, sel)
			obj, err := cl.Pods(sel.Namespace).List(ctx, o)
			if err == nil {
				w.setErr(nil)
			}
			return obj, err
		},
		WatchFuncWithContext: func(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) {
			applySelection(&o, sel)
			return cl.Pods(sel.Namespace).Watch(ctx, o)
		},
	}
	inf := k8scache.NewSharedIndexInformerWithOptions(listWatch{lw}, &corev1.Pod{}, k8scache.SharedIndexInformerOptions{})
	_ = inf.SetWatchErrorHandlerWithContext(func(_ context.Context, _ *k8scache.Reflector, err error) {
		if !routine(err) {
			w.setErr(err)
		}
	})
	reg, err := inf.AddEventHandler(k8scache.ResourceEventHandlerFuncs{
		AddFunc:    func(o any) { w.upsert(o) },
		UpdateFunc: func(_, o any) { w.upsert(o) },
		DeleteFunc: func(o any) { w.delete(o) },
	})
	if err != nil {
		return err
	}
	go inf.RunWithContext(ctx)
	go func() {
		if k8scache.WaitForCacheSync(ctx.Done(), reg.HasSynced) {
			w.synced()
		}
	}()
	return nil
}

// listWatch makes the reflector use plain LIST + WATCH: a successful LIST is
// what tells the handler that a failing watch works again.
type listWatch struct{ *k8scache.ListWatch }

func (listWatch) IsWatchListSemanticsUnSupported() bool { return true }

func applySelection(o *metav1.ListOptions, sel logs.PodSelection) {
	l := listOptions(sel)
	o.FieldSelector, o.LabelSelector = l.FieldSelector, l.LabelSelector
}

// routine reports errors that are part of normal watch operation.
func routine(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) ||
		apierrors.IsResourceExpired(err) || apierrors.IsGone(err)
}

// watcher serializes an informer's calls to a PodHandler: event handlers,
// the error handler and the sync wait run on different goroutines.
type watcher struct {
	mu     sync.Mutex
	h      logs.PodHandler
	errStr string
}

func (w *watcher) upsert(o any) {
	if p, ok := o.(*corev1.Pod); ok {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.h.Upsert(p)
	}
}

func (w *watcher) delete(o any) {
	if d, ok := o.(k8scache.DeletedFinalStateUnknown); ok {
		o = d.Obj
	}
	if p, ok := o.(*corev1.Pod); ok {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.h.Delete(p)
	}
}

func (w *watcher) synced() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.h.Synced()
}

func (w *watcher) setErr(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := ""
	if err != nil {
		s = err.Error()
	}
	if s == w.errStr {
		return
	}
	w.errStr = s
	w.h.Error(err)
}
