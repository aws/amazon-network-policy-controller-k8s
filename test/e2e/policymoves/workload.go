//go:build e2e

package policymoves

import (
	"context"
	"fmt"
	"sort"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Every server listens on all probe ports; the policy decides which are reachable.
var probePorts = []int32{6060, 7070, 8080, 9090}

// sharedPort is allowed by a rule that names no port, and deniedPort by no rule.
const sharedPort, deniedPort = 7070, 6060

// serverKind is a set of servers whose named ports resolve alike. Renaming the policy's port moves
// kinds between target groups.
type serverKind struct {
	name  string
	ports map[string]int32 // named port -> number
}

// Every kind resolves aux to sharedPort, so a rule naming aux is grouped yet allows the same port.
var serverKinds = []serverKind{
	{"k1", map[string]int32{"http": 8080, "alt": 8080, "one": 8080, "aux": sharedPort}},
	{"k2", map[string]int32{"http": 9090, "alt": 8080, "one": 8080, "aux": sharedPort}},
	{"k3", map[string]int32{"http": 9090, "alt": 9090, "one": 9090, "aux": sharedPort}},
	{"k4", map[string]int32{"http": 8080, "alt": 9090, "one": 8080, "aux": sharedPort}},
}

const (
	appLabel    = "npc-moves"
	clientRole  = "client"
	serverRole  = "server"
	clientName  = "moves-client"
	fillerLabel = "filler"
)

func serverDeploymentName(kind string, filler bool) string {
	if filler {
		return "moves-" + kind + "-filler"
	}
	return "moves-" + kind
}

func serverDeployment(k serverKind, filler bool, replicas int32) *appsv1.Deployment {
	labels := map[string]string{"app": appLabel, "role": serverRole, "kind": k.name, fillerLabel: fmt.Sprint(filler)}
	var ports []corev1.ContainerPort
	names := make([]string, 0, len(k.ports))
	for n := range k.ports {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		ports = append(ports, corev1.ContainerPort{Name: n, ContainerPort: k.ports[n], Protocol: corev1.ProtocolTCP})
	}
	var envs []corev1.EnvVar
	for _, p := range probePorts {
		envs = append(envs, corev1.EnvVar{Name: fmt.Sprintf("SERVE_PORT_%d", p), Value: fmt.Sprint(p)})
	}
	spec := corev1.PodSpec{
		Containers: []corev1.Container{{Name: "server", Image: cfg.image, Args: []string{"porter"}, Env: envs, Ports: ports}},
	}
	if filler {
		// Fillers only swell the policy past the chunk size, so they run on kwok's fake nodes.
		spec.NodeSelector = map[string]string{"type": "kwok"}
		spec.Tolerations = []corev1.Toleration{{Key: "kwok.x-k8s.io/node", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}}
	}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: serverDeploymentName(k.name, filler), Namespace: cfg.namespace, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: spec},
		},
	}
}

func clientPod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: clientName, Namespace: cfg.namespace, Labels: map[string]string{"app": appLabel, "role": clientRole}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "client", Image: cfg.image, Args: []string{"pause"}}}},
	}
}

func createWorkload(ctx context.Context) error {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cfg.namespace}}
	if err := k8sClient.Create(ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	objs := []client.Object{clientPod()}
	for _, k := range serverKinds {
		objs = append(objs, serverDeployment(k, false, cfg.replicas))
		if cfg.fillers > 0 {
			objs = append(objs, serverDeployment(k, true, cfg.fillers))
		}
	}
	for _, o := range objs {
		if err := k8sClient.Create(ctx, o); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
	}
	return waitForPods(ctx)
}

// scaleKind sets a kind's real and filler replicas, keeping their ratio.
func scaleKind(ctx context.Context, kind string, up bool) error {
	for _, filler := range []bool{false, true} {
		replicas := int32(0)
		if up {
			replicas = cfg.replicas
			if filler {
				replicas = cfg.fillers
			}
		}
		if filler && cfg.fillers == 0 {
			continue
		}
		d := &appsv1.Deployment{}
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: cfg.namespace, Name: serverDeploymentName(kind, filler)}, d); err != nil {
			return err
		}
		patch := client.MergeFrom(d.DeepCopy())
		d.Spec.Replicas = &replicas
		if err := k8sClient.Patch(ctx, d, patch); err != nil {
			return err
		}
	}
	return waitForPods(ctx)
}

// waitForPods waits until every deployment's pods are running with an IP and no others remain.
func waitForPods(ctx context.Context) error {
	return wait.PollUntilContextTimeout(ctx, 2*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		deps := &appsv1.DeploymentList{}
		if err := k8sClient.List(ctx, deps, client.InNamespace(cfg.namespace)); err != nil {
			return false, nil
		}
		want := 1 // the client
		for _, d := range deps.Items {
			want += int(*d.Spec.Replicas)
		}
		pods := &corev1.PodList{}
		if err := k8sClient.List(ctx, pods, client.InNamespace(cfg.namespace)); err != nil {
			return false, nil
		}
		running := 0
		for _, p := range pods.Items {
			if p.DeletionTimestamp != nil {
				return false, nil
			}
			if p.Status.Phase == corev1.PodRunning && p.Status.PodIP != "" {
				running++
			}
		}
		return running == want && len(pods.Items) == want, nil
	})
}

// realServers lists the running server pods that are not fillers, by name.
func realServers(ctx context.Context) (map[string]corev1.Pod, error) {
	pods := &corev1.PodList{}
	if err := k8sClient.List(ctx, pods, client.InNamespace(cfg.namespace),
		client.MatchingLabels{"role": serverRole, fillerLabel: "false"}); err != nil {
		return nil, err
	}
	out := map[string]corev1.Pod{}
	for _, p := range pods.Items {
		if p.Status.Phase == corev1.PodRunning && p.Status.PodIP != "" && p.DeletionTimestamp == nil {
			out[p.Name] = p
		}
	}
	return out, nil
}

func deleteWorkload(ctx context.Context) error {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cfg.namespace}}
	if err := k8sClient.Delete(ctx, ns); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return wait.PollUntilContextTimeout(ctx, 3*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		err := k8sClient.Get(ctx, client.ObjectKey{Name: cfg.namespace}, &corev1.Namespace{})
		return apierrors.IsNotFound(err), nil
	})
}
