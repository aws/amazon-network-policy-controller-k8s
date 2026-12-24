package config

import (
	"testing"

	. "github.com/onsi/gomega"
	"github.com/spf13/pflag"
	corev1 "k8s.io/api/core/v1"
)

func Test_buildCacheOptions(t *testing.T) {
	cacheOptions := BuildCacheOptions()
	g := NewWithT(t)
	g.Expect(cacheOptions.ReaderFailOnMissingInformer).To(BeTrue())
	g.Expect(cacheOptions.ByObject).To(HaveLen(8))

	var svcField string
	for obj, cfg := range cacheOptions.ByObject {
		if _, ok := obj.(*corev1.Service); ok {
			g.Expect(cfg.Field).ToNot(BeNil())
			svcField = cfg.Field.String()
		}
	}
	g.Expect(svcField).To(Equal("spec.clusterIP!=" + corev1.ClusterIPNone))
}

func Test_bindFlagsKubeAPIRateLimits(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantQPS   float32
		wantBurst int
	}{
		{
			name:      "defaults",
			args:      []string{},
			wantQPS:   defaultQPS,
			wantBurst: defaultBurst,
		},
		{
			name:      "overridden",
			args:      []string{"--kube-api-qps=100", "--kube-api-burst=200"},
			wantQPS:   100,
			wantBurst: 200,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			cfg := RuntimeConfig{}
			fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
			cfg.BindFlags(fs)
			g.Expect(fs.Parse(tt.args)).To(Succeed())
			g.Expect(cfg.KubeAPIQPS).To(Equal(tt.wantQPS))
			g.Expect(cfg.KubeAPIBurst).To(Equal(tt.wantBurst))
		})
	}
}
