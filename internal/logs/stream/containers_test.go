package stream

import (
	"context"
	"errors"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"kuberoot.in/kuberoot/internal/cluster"
	"kuberoot.in/kuberoot/internal/logs"
	"kuberoot.in/kuberoot/internal/resources"
	"kuberoot.in/kuberoot/internal/resources/workload"
)

type podReader struct {
	pods     []corev1.Pod
	template *corev1.PodTemplateSpec
}

func (r podReader) Pod(_ context.Context, _ cluster.Session, _, name string) (*corev1.Pod, error) {
	for i := range r.pods {
		if r.pods[i].Name == name {
			return &r.pods[i], nil
		}
	}
	return nil, errors.New("not found")
}

func (r podReader) Pods(context.Context, cluster.Session, logs.PodSelection) ([]corev1.Pod, error) {
	return append([]corev1.Pod(nil), r.pods...), nil
}

func (r podReader) Template(context.Context, cluster.Session, resources.ObjectRef) (*corev1.PodTemplateSpec, error) {
	return r.template, nil
}

func names(cs []logs.Container) string {
	out := ""
	for _, c := range cs {
		out += fmt.Sprintf("%s/%s ", c.Name, c.Kind)
	}
	return out
}

func TestContainers(t *testing.T) {
	p1 := pod("web-2", "app", "sidecar")
	p1.Annotations = map[string]string{defaultContainerAnnotation: "sidecar"}
	p1.Spec.InitContainers = []corev1.Container{{Name: "init"}}
	p1.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debug"}}}
	p2 := pod("web-1", "app", "other")
	other := pod("canary-1", "app")
	tmpl := &corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{defaultContainerAnnotation: "missing"}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}, {Name: "sidecar"}}},
	}
	mem := &membership{owned: map[string]bool{"web-1": true, "web-2": true}, synced: true, changed: make(chan struct{}, 1)}
	m := New(Deps{
		Conns:   &conns{ctx: context.Background()},
		Reader:  podReader{pods: []corev1.Pod{*p1, *p2, *other}, template: tmpl},
		Matcher: matcher{mem},
	}, nil, Options{})

	c, err := m.Containers(resources.ObjectRef{Type: podType, Namespace: "ns", Name: "web-2"})
	if err != nil {
		t.Fatal(err)
	}
	if c.Default != "sidecar" || names(c.Containers) != "app/container sidecar/container init/init debug/ephemeral " || c.Pods != nil {
		t.Errorf("pod = %+v", c)
	}

	c, err = m.Containers(resources.ObjectRef{Type: deployType, Namespace: "ns", Name: "web"})
	if err != nil {
		t.Fatal(err)
	}
	// The annotation names no container: the first one.
	if c.Default != "app" || names(c.Containers) != "app/container sidecar/container " || fmt.Sprint(c.Pods) != "[web-1 web-2]" {
		t.Errorf("deployment = %+v", c)
	}

	svc := resources.ObjectRef{Type: resources.ResourceType{Version: "v1", Resource: "services", Kind: "Service"}, Namespace: "ns", Name: "web"}
	c, err = m.Containers(svc)
	if err != nil {
		t.Fatal(err)
	}
	if c.Default != "" || names(c.Containers) != "app/container sidecar/container init/init debug/ephemeral other/container " {
		t.Errorf("service = %+v", c)
	}

	// Ownership cannot be checked: fail closed.
	mem.mu.Lock()
	mem.err = errors.New("no permission to list replicasets")
	mem.mu.Unlock()
	if _, err := m.Containers(resources.ObjectRef{Type: deployType, Namespace: "ns", Name: "web"}); err == nil {
		t.Error("listed pods without ownership")
	}

	m = New(Deps{Conns: &conns{ctx: context.Background()}, Matcher: matcher{}}, nil, Options{})
	if _, err := m.Containers(svc); !errors.Is(err, workload.ErrNoPods) {
		t.Errorf("selectorless service: %v", err)
	}
}
