package stream

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"

	"kuberoot.in/kuberoot/internal/cluster"
	"kuberoot.in/kuberoot/internal/logs"
	"kuberoot.in/kuberoot/internal/redact"
	"kuberoot.in/kuberoot/internal/resources"
	"kuberoot.in/kuberoot/internal/resources/workload"
)

// Containers lists the containers of a target for the container picker and,
// for a workload or Service, its pods for the pod picker. A pod's and a
// workload's containers come from its spec (a workload's pod template); a
// Service has no template, so its containers are those of its pods and it
// has no single default.
func (m *Manager) Containers(ref resources.ObjectRef) (logs.Containers, error) {
	sess, err := m.deps.Conns.Session(ref.ContextID)
	if err != nil {
		return logs.Containers{}, errors.New(redact.String(err.Error()))
	}
	ctx, cancel := context.WithTimeout(sess.Ctx, m.opts.MatchTimeout)
	defer cancel()
	c, err := m.containers(ctx, sess, ref)
	switch {
	case errors.Is(err, workload.ErrNoPods):
		return logs.Containers{}, err
	case err != nil:
		return logs.Containers{}, fmt.Errorf("list containers of %s %s: %s", ref.Type.Kind, ref.Name, redact.String(err.Error()))
	}
	return c, nil
}

func (m *Manager) containers(ctx context.Context, sess cluster.Session, ref resources.ObjectRef) (logs.Containers, error) {
	if isPod(ref.Type) {
		p, err := m.deps.Reader.Pod(ctx, sess, ref.Namespace, ref.Name)
		if err != nil {
			return logs.Containers{}, err
		}
		return logs.Containers{Default: DefaultContainer(p.Annotations, p.Spec), Containers: specContainers(p.Spec)}, nil
	}
	if !workload.SelectsPods(ref.Type) {
		return logs.Containers{}, fmt.Errorf("%s has no logs", ref.Type.Kind)
	}
	pods, err := m.podsOf(ctx, sess, ref)
	if err != nil {
		return logs.Containers{}, err
	}
	out := logs.Containers{Containers: []logs.Container{}, Pods: make([]string, 0, len(pods))}
	for _, p := range pods {
		out.Pods = append(out.Pods, p.Name)
	}
	slices.Sort(out.Pods)
	if ref.Type.Resource == "services" {
		seen := map[string]bool{}
		for _, p := range pods {
			for _, c := range specContainers(p.Spec) {
				if !seen[c.Name] {
					seen[c.Name] = true
					out.Containers = append(out.Containers, c)
				}
			}
		}
		return out, nil
	}
	t, err := m.deps.Reader.Template(ctx, sess, ref)
	if err != nil {
		return logs.Containers{}, err
	}
	out.Default = DefaultContainer(t.Annotations, t.Spec)
	out.Containers = specContainers(t.Spec)
	return out, nil
}

// podsOf lists the pods a workload owns, or a Service selects.
func (m *Manager) podsOf(ctx context.Context, sess cluster.Session, ref resources.ObjectRef) ([]corev1.Pod, error) {
	mem, err := m.deps.Matcher.Match(ctx, sess, ref)
	if err != nil {
		return nil, err
	}
	defer mem.Close()
	if err := waitOwners(ctx, mem); err != nil {
		return nil, err
	}
	all, err := m.deps.Reader.Pods(ctx, sess, logs.PodSelection{Namespace: ref.Namespace, Labels: mem.Selector()})
	if err != nil {
		return nil, err
	}
	pods := all[:0]
	for i := range all {
		if mem.Owns(&all[i]) {
			pods = append(pods, all[i])
		}
	}
	return pods, nil
}

// waitOwners waits until a membership can decide ownership.
func waitOwners(ctx context.Context, mem workload.Membership) error {
	for {
		synced, err := mem.State()
		if err != nil {
			return err
		}
		if synced {
			return nil
		}
		select {
		case <-mem.Changed():
		case <-time.After(100 * time.Millisecond):
		case <-ctx.Done():
			return fmt.Errorf("finding the pods' owners: %w", ctx.Err())
		}
	}
}

func specContainers(spec corev1.PodSpec) []logs.Container {
	out := make([]logs.Container, 0, len(spec.InitContainers)+len(spec.Containers)+len(spec.EphemeralContainers))
	for _, c := range spec.Containers {
		out = append(out, logs.Container{Name: c.Name, Kind: logs.KindContainer})
	}
	for _, c := range spec.InitContainers {
		out = append(out, logs.Container{Name: c.Name, Kind: logs.KindInit})
	}
	for _, c := range spec.EphemeralContainers {
		out = append(out, logs.Container{Name: c.Name, Kind: logs.KindEphemeral})
	}
	return out
}
