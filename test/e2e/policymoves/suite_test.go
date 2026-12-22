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

package policymoves

import (
	"context"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	policyinfo "github.com/aws/amazon-network-policy-controller-k8s/api/v1alpha1"
)

func TestPolicyMoves(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Policy target group moves")
}

var _ = BeforeSuite(func() {
	cfg = loadConfig()
	scheme := runtime.NewScheme()
	Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
	Expect(policyinfo.AddToScheme(scheme)).To(Succeed())
	Expect(apiextensionsv1.AddToScheme(scheme)).To(Succeed())
	restCfg, err := ctrl.GetConfig()
	Expect(err).NotTo(HaveOccurred())
	k8sClient, err = client.New(restCfg, client.Options{Scheme: scheme})
	Expect(err).NotTo(HaveOccurred())
	ctx := context.Background()

	// CRDs without targetGroup drop it, and split policies are enforced as the union of their groups.
	for _, name := range []string{"policyendpoints", "clusterpolicyendpoints"} {
		crd := &apiextensionsv1.CustomResourceDefinition{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + ".networking.k8s.aws"}, crd)).To(Succeed())
		_, ok := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["targetGroup"]
		Expect(ok).To(BeTrue(), "the %s CRD has no spec.targetGroup; apply config/crd/bases first", name)
	}

	kwok := &corev1.NodeList{}
	Expect(k8sClient.List(ctx, kwok, client.MatchingLabels{"type": "kwok"})).To(Succeed())
	if len(kwok.Items) == 0 && cfg.fillers > 0 {
		GinkgoWriter.Println("no kwok nodes, so no fillers: every group fits in one endpoint")
		cfg.fillers = 0
	}
	Expect(createWorkload(ctx)).To(Succeed())
})

var _ = AfterSuite(func() {
	if cfg.keep || k8sClient == nil {
		return
	}
	ctx := context.Background()
	for _, pk := range policyKinds {
		_ = deletePolicy(ctx, pk.moves(shape{port: "http"}))
		_ = deletePolicy(ctx, pk.overlap())
	}
	_ = deletePolicy(ctx, defaultDeny())
	Expect(deleteWorkload(ctx)).To(Succeed())
})
