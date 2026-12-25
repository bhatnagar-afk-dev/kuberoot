//go:build integration

package stream

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"kuberoot.in/kuberoot/internal/cluster"
	"kuberoot.in/kuberoot/internal/kubeconfig"
	"kuberoot.in/kuberoot/internal/logs"
	"kuberoot.in/kuberoot/internal/logs/kube"
	"kuberoot.in/kuberoot/internal/logs/store"
	"kuberoot.in/kuberoot/internal/resources"
	"kuberoot.in/kuberoot/internal/resources/cache"
	"kuberoot.in/kuberoot/internal/resources/workload"
)

const (
	itTimeout = 120 * time.Second
	busybox   = "busybox:1.36"
)

func connect(t *testing.T) cluster.Session {
	t.Helper()
	name := os.Getenv("KUBEROOT_IT_CONTEXT")
	if name == "" {
		t.Skip("KUBEROOT_IT_CONTEXT not set")
	}
	home, _ := os.UserHomeDir()
	st := kubeconfig.NewStore("kuberoot-integration")
	st.SetSources(kubeconfig.DefaultSources(os.Getenv("KUBECONFIG"), home, runtime.GOOS))
	var id string
	for _, c := range st.Contexts() {
		if c.Name == name {
			id = c.ID
		}
	}
	if id == "" {
		t.Fatalf("context %q not found", name)
	}
	m := cluster.NewManager(st, cluster.Options{ConnectTimeout: 30 * time.Second})
	t.Cleanup(m.Close)
	if s, err := m.Connect(context.Background(), id); err != nil {
		t.Fatalf("Connect: %v (%+v)", err, s)
	}
	s, err := m.Session(id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

type sessionConns struct{ s cluster.Session }

func (c sessionConns) Session(string) (cluster.Session, error) { return c.s, nil }

// itManager returns a Manager on s, with the real client and informers.
func itManager(t *testing.T, s cluster.Session, sk *sink) *Manager {
	t.Helper()
	informers := cache.New(cache.Options{})
	t.Cleanup(informers.Close)
	client := &kube.Client{}
	dir := t.TempDir()
	var n atomic.Int32
	m := New(Deps{
		Conns: sessionConns{s}, Opener: client, Pods: client, Reader: client,
		Matcher: workload.Matcher{Subscriber: informers},
		Stores: func() (*store.Store, error) {
			return store.Open(filepath.Join(dir, fmt.Sprint(n.Add(1))), store.Options{})
		},
	}, func(string) logs.Sink { return sk }, Options{})
	t.Cleanup(m.Close)
	return m
}

func itNamespace(t *testing.T, kc kubernetes.Interface) string {
	t.Helper()
	ns := "kuberoot-it-" + rand.String(6)
	if _, err := kc.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kc.CoreV1().Namespaces().Delete(context.Background(), ns, metav1.DeleteOptions{}) })
	return ns
}

func until(t *testing.T, sk *sink, what string, cond func(st logs.Status, lines []logs.Line) bool) {
	t.Helper()
	deadline := time.Now().Add(itTimeout)
	for {
		sk.mu.Lock()
		st := sk.status
		sk.mu.Unlock()
		if cond(st, sk.lines()) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; status %+v; %d lines", what, st, len(sk.lines()))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func streaming(st logs.Status) map[string]bool {
	pods := map[string]bool{}
	for _, s := range st.Sources {
		if s.Phase == logs.SourceStreaming {
			pods[s.Pod] = true
		}
	}
	return pods
}

// TestIntegrationRestart follows a container that prints a counter and
// crashes: across the restart, no line is lost or repeated.
func TestIntegrationRestart(t *testing.T) {
	s := connect(t)
	kc := kubernetes.NewForConfigOrDie(s.Config)
	ns := itNamespace(t, kc)
	ctx := context.Background()
	script := `i=0; while [ $i -lt 20 ]; do echo "n=$i"; i=$((i+1)); sleep 0.05; done; exit 1`
	if _, err := kc.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "counter"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "app", Image: busybox, Command: []string{"sh", "-c", script},
		}}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	sk := newSink()
	m := itManager(t, s, sk)
	req := logs.Request{StreamID: "it", Target: resources.ObjectRef{ContextID: s.ContextID, Type: podType, Namespace: ns, Name: "counter"}, Follow: true}
	if err := m.Start(req); err != nil {
		t.Fatal(err)
	}
	until(t, sk, "two instances", func(_ logs.Status, lines []logs.Line) bool { return len(lines) >= 40 })
	time.Sleep(time.Second) // nothing more until the next restart
	lines := sk.lines()
	var got []string
	for _, l := range lines {
		got = append(got, l.Text)
	}
	var want []string
	for range 2 {
		for i := range 20 {
			want = append(want, fmt.Sprintf("n=%d", i))
		}
	}
	if strings.Join(got[:min(40, len(got))], ",") != strings.Join(want, ",") {
		t.Fatalf("lines =\n%s", strings.Join(got, ","))
	}
	if ms := sk.markers(); len(ms) == 0 || ms[0].Kind != logs.MarkerRestarted || ms[0].Seq != 20 {
		t.Fatalf("markers = %+v", ms)
	}
	page, err := m.Lines("it", logs.ViewAll, 0, 100)
	if err != nil || len(page.Lines) < 40 || len(page.Markers) == 0 {
		t.Fatalf("Lines = %d lines, %d markers, %v", len(page.Lines), len(page.Markers), err)
	}
}

func printer(name string, replicas int32, lbls map[string]string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: lbls},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: lbls},
				Spec: corev1.PodSpec{
					TerminationGracePeriodSeconds: new(int64),
					Containers: []corev1.Container{{
						Name: "app", Image: busybox,
						Command: []string{"sh", "-c", `while true; do echo "$HOSTNAME"; sleep 0.5; done`},
					}},
				},
			},
		},
	}
}

func scale(t *testing.T, kc kubernetes.Interface, ns, name string, n int32) {
	t.Helper()
	sc, err := kc.AppsV1().Deployments(ns).GetScale(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sc.Spec.Replicas = n
	if _, err := kc.AppsV1().Deployments(ns).UpdateScale(context.Background(), name, sc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// TestIntegrationWorkload streams a Deployment while it scales: sources come
// and go with its pods, and a canary Deployment's pods, which match the
// selector but are not owned, never appear. A Service on the same labels
// streams them all.
func TestIntegrationWorkload(t *testing.T) {
	s := connect(t)
	kc := kubernetes.NewForConfigOrDie(s.Config)
	ns := itNamespace(t, kc)
	ctx := context.Background()
	for _, d := range []*appsv1.Deployment{
		printer("web", 3, map[string]string{"app": "web"}),
		printer("web-canary", 1, map[string]string{"app": "web", "track": "canary"}),
	} {
		if _, err := kc.AppsV1().Deployments(ns).Create(ctx, d, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, svc := range []*corev1.Service{
		{ObjectMeta: metav1.ObjectMeta{Name: "web"}, Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "web"}, Ports: []corev1.ServicePort{{Port: 80}}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "manual"}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}}},
	} {
		if _, err := kc.CoreV1().Services(ns).Create(ctx, svc, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	deployments := resources.ResourceType{Group: "apps", Version: "v1", Resource: "deployments", Kind: "Deployment", Namespaced: true}
	services := resources.ResourceType{Version: "v1", Resource: "services", Kind: "Service", Namespaced: true}

	sk := newSink()
	m := itManager(t, s, sk)
	foreign := func(st logs.Status) {
		for _, src := range st.Sources {
			if strings.HasPrefix(src.Pod, "web-canary-") {
				t.Fatalf("deployment streams %s, which it does not own", src.Pod)
			}
		}
	}
	ref := resources.ObjectRef{ContextID: s.ContextID, Type: deployments, Namespace: ns, Name: "web"}
	c, err := m.Containers(ref)
	if err != nil || c.Default != "app" {
		t.Fatalf("Containers = %+v, %v", c, err)
	}
	if err := m.Start(logs.Request{StreamID: "web", Target: ref, Follow: true, TailLines: 10}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{3, 5, 1} {
		if n != 3 {
			scale(t, kc, ns, "web", int32(n))
		}
		until(t, sk, fmt.Sprintf("%d streaming pods", n), func(st logs.Status, _ []logs.Line) bool {
			foreign(st)
			return len(streaming(st)) == n
		})
	}
	// Lines come only from the streamed pods, prefixed by their source.
	sk.mu.Lock()
	sources := sk.status.Sources
	sk.mu.Unlock()
	for _, l := range sk.lines() {
		if l.Text != sources[l.Source].Pod {
			t.Fatalf("line %q from source %d (%s)", l.Text, l.Source, sources[l.Source].Pod)
		}
	}
	m.Stop("web")

	svc := newSink()
	m = itManager(t, s, svc)
	if err := m.Start(logs.Request{StreamID: "svc", Target: resources.ObjectRef{ContextID: s.ContextID, Type: services, Namespace: ns, Name: "web"}, Follow: true, TailLines: 1}); err != nil {
		t.Fatal(err)
	}
	until(t, svc, "the service's 2 pods", func(st logs.Status, _ []logs.Line) bool {
		pods := streaming(st)
		canary := 0
		for p := range pods {
			if strings.HasPrefix(p, "web-canary-") {
				canary++
			}
		}
		return len(pods) == 2 && canary == 1
	})

	err = m.Start(logs.Request{StreamID: "manual", Target: resources.ObjectRef{ContextID: s.ContextID, Type: services, Namespace: ns, Name: "manual"}})
	if err == nil || err.Error() != "this service does not select pods" {
		t.Errorf("selectorless service: %v", err)
	}
}

// TestIntegrationForbidden reads logs as a ServiceAccount that may watch pods
// but not read pods/log.
func TestIntegrationForbidden(t *testing.T) {
	s := connect(t)
	kc := kubernetes.NewForConfigOrDie(s.Config)
	ns := itNamespace(t, kc)
	ctx := context.Background()
	if _, err := kc.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "busy"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "app", Image: busybox, Command: []string{"sh", "-c", "while true; do echo hi; sleep 1; done"},
		}}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := kc.CoreV1().ServiceAccounts(ns).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "viewer"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := kc.RbacV1().Roles(ns).Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "pods-only"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list", "watch"}}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := kc.RbacV1().RoleBindings(ns).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "viewer"},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: "pods-only"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "viewer", Namespace: ns}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	viewer := s
	viewer.Config = rest.CopyConfig(s.Config)
	viewer.Config.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:" + ns + ":viewer"}
	sk := newSink()
	m := itManager(t, viewer, sk)
	if err := m.Start(logs.Request{StreamID: "it", Target: resources.ObjectRef{ContextID: s.ContextID, Type: podType, Namespace: ns, Name: "busy"}, Follow: true}); err != nil {
		t.Fatal(err)
	}
	until(t, sk, "a forbidden source", func(st logs.Status, _ []logs.Line) bool {
		return len(st.Sources) == 1 && st.Sources[0].Phase == logs.SourceForbidden
	})
}
