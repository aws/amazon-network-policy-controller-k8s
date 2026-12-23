//go:build e2e

/*
Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package startup

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	policyinfo "github.com/aws/amazon-network-policy-controller-k8s/api/v1alpha1"
)

// endpointVersions maps the generated policies' endpoints to their resourceVersions.
func endpointVersions(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	pes := &metav1.PartialObjectMetadataList{}
	pes.SetGroupVersionKind(policyinfo.GroupVersion.WithKind("PolicyEndpointList"))
	if err := k8sClient.List(ctx, pes); err != nil {
		return nil, err
	}
	for _, pe := range pes.Items {
		if isTestNamespace(pe.Namespace) {
			out[pe.Namespace+"/"+pe.Name] = pe.ResourceVersion
		}
	}
	cpes := &metav1.PartialObjectMetadataList{}
	cpes.SetGroupVersionKind(policyinfo.GroupVersion.WithKind("ClusterPolicyEndpointList"))
	if err := k8sClient.List(ctx, cpes); err != nil {
		return nil, err
	}
	for _, cpe := range cpes.Items {
		if strings.HasPrefix(cpe.Name, cnpNamePrefix) {
			out[cpe.Name] = cpe.ResourceVersion
		}
	}
	return out, nil
}

// expectNoWritesOnFailover deletes the settled leader; the new leader's reconciles must write nothing.
func expectNoWritesOnFailover(ctx context.Context) {
	By("waiting for the generated policies' endpoints to stop changing")
	var before map[string]string
	Eventually(func(g Gomega) {
		v, err := endpointVersions(ctx)
		g.Expect(err).NotTo(HaveOccurred())
		prev := before
		before = v
		g.Expect(v).To(Equal(prev), "still changing")
	}).WithTimeout(15 * time.Minute).WithPolling(time.Minute).Should(Succeed())

	pods, err := controllerPods(ctx)
	Expect(err).NotTo(HaveOccurred())
	leader, _ := newPodLeader(ctx, pods)
	Expect(leader).NotTo(BeEmpty(), "no controller pod holds the lease")

	By(fmt.Sprintf("deleting leader %s so another replica reconciles every policy", leader))
	Expect(k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: leader, Namespace: cfg.controllerNS}})).To(Succeed())
	var next string
	Eventually(func() string {
		pods, _ := controllerPods(ctx)
		if l, _ := newPodLeader(ctx, pods); l != leader {
			next = l
		}
		return next
	}).WithTimeout(5 * time.Minute).WithPolling(pollInterval).ShouldNot(BeEmpty())

	By(fmt.Sprintf("waiting for %s to reconcile every policy", next))
	Eventually(func(g Gomega) {
		m, err := scrapeControllerMetrics(next)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(m.reconciles).To(BeNumerically(">=", cfg.workload.expectedPolicies()))
		g.Expect(m.queueDepth).To(BeZero())
	}).WithTimeout(cfg.startupTimeout).WithPolling(10 * time.Second).Should(Succeed())

	after, err := endpointVersions(ctx)
	Expect(err).NotTo(HaveOccurred())
	changed := 0
	for k, v := range after {
		if before[k] != v {
			changed++
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			changed++
		}
	}
	AddReportEntry("endpoints written after failover", fmt.Sprintf("%d of %d", changed, len(before)))
	Expect(changed).To(BeZero(), "the new leader rewrote %d of %d endpoints with nothing changed", changed, len(before))
}
