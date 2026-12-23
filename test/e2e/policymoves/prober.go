//go:build e2e

package policymoves

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
)

// probe is one connection attempt from the client to a server pod.
type probe struct {
	at   time.Time
	pod  string
	kind string
	port int32
	ok   bool
}

// probeRound connects from the client to every port of every real server, in parallel. Blocked
// ports time out, so a round takes about a second.
func probeRound(ctx context.Context) ([]probe, error) {
	servers, err := realServers(ctx)
	if err != nil {
		return nil, err
	}
	var script strings.Builder
	byTarget := map[string]corev1.Pod{}
	for _, p := range servers {
		for _, port := range probePorts {
			t := fmt.Sprintf("%s:%d", p.Status.PodIP, port)
			byTarget[t] = p
			fmt.Fprintf(&script, "(/agnhost connect --timeout=1s %s >/dev/null 2>&1 && echo '%s ok' || echo '%s fail') &\n", t, t, t)
		}
	}
	script.WriteString("wait\n")
	start := time.Now()
	out, err := execInClient(ctx, script.String())
	if err != nil {
		return nil, err
	}
	var probes []probe
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		target, result, found := strings.Cut(line, " ")
		p, known := byTarget[target]
		if !found || !known {
			continue
		}
		var port int32
		fmt.Sscanf(target[strings.LastIndex(target, ":")+1:], "%d", &port)
		probes = append(probes, probe{at: start, pod: p.Name, kind: p.Labels["kind"], port: port, ok: result == "ok"})
	}
	return probes, nil
}

// execInClient runs script in the client pod with kubectl, which uses the same kubeconfig.
func execInClient(ctx context.Context, script string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "kubectl", "exec", "-n", cfg.namespace, clientName, "-c", "client", "--", "sh", "-c", script)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("kubectl exec: %w: %s", err, stderr.String())
	}
	return stdout.String(), nil
}

// recorder probes continuously until stopped.
type recorder struct {
	mu     sync.Mutex
	probes []probe
	errs   []error
	cancel context.CancelFunc
	done   chan struct{}
}

func startRecorder(ctx context.Context) *recorder {
	ctx, cancel := context.WithCancel(ctx)
	r := &recorder{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(r.done)
		for ctx.Err() == nil {
			ps, err := probeRound(ctx)
			r.mu.Lock()
			if err != nil && ctx.Err() == nil {
				r.errs = append(r.errs, err)
			}
			r.probes = append(r.probes, ps...)
			r.mu.Unlock()
		}
	}()
	return r
}

func (r *recorder) stop() ([]probe, []error) {
	r.cancel()
	<-r.done
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.probes, r.errs
}

// allowed maps a kind to the ports the policy allows it.
type allowed map[string][]int32

func (a allowed) allows(kind string, port int32) bool { return slices.Contains(a[kind], port) }

// matches reports whether one round's probes are exactly what a allows.
func matches(round []probe, a allowed) bool {
	if len(round) == 0 {
		return false
	}
	for _, p := range round {
		if p.ok != a.allows(p.kind, p.port) {
			return false
		}
	}
	return true
}

// waitForAllowed probes until settled consecutive rounds match a, and returns when it got there.
func waitForAllowed(ctx context.Context, a allowed, settled int) (time.Time, []probe, error) {
	deadline := time.Now().Add(cfg.settleTimeout)
	streak := 0
	var last []probe
	for time.Now().Before(deadline) {
		round, err := probeRound(ctx)
		if err != nil {
			return time.Time{}, nil, err
		}
		last = round
		if matches(round, a) {
			streak++
			if streak == settled {
				return time.Now(), nil, nil
			}
			continue
		}
		streak = 0
	}
	return time.Time{}, last, fmt.Errorf("enforcement did not match %v within %s", a, cfg.settleTimeout)
}

// violations lists probes before settle where a staying pod lost a port both sides allow or
// reached one neither allows.
func violations(probes []probe, stay map[string]bool, before, after allowed, settle time.Time) []string {
	var out []string
	for _, p := range probes {
		if !stay[p.pod] || p.at.After(settle) {
			continue
		}
		b, a := before.allows(p.kind, p.port), after.allows(p.kind, p.port)
		switch {
		case b && a && !p.ok:
			out = append(out, fmt.Sprintf("%s %s (%s) lost port %d", p.at.Format(time.RFC3339Nano), p.pod, p.kind, p.port))
		case !b && !a && p.ok:
			out = append(out, fmt.Sprintf("%s %s (%s) reached port %d, which neither side allows", p.at.Format(time.RFC3339Nano), p.pod, p.kind, p.port))
		}
	}
	return out
}
