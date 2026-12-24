package config

import (
	"time"

	"github.com/aws/amazon-network-policy-controller-k8s/api/v1alpha1"
	"github.com/aws/amazon-network-policy-controller-k8s/pkg/k8s"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/fields"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/spf13/pflag"
)

const (
	flagKubeconfig              = "kubeconfig"
	flagMetricsBindAddr         = "metrics-bind-addr"
	flagHealthProbeBindAddr     = "health-probe-bind-addr"
	flagEnableLeaderElection    = "enable-leader-election"
	flagLeaderElectionID        = "leader-election-id"
	flagLeaderElectionNamespace = "leader-election-namespace"
	flagWatchNamespace          = "watch-namespace"
	flagKubeAPIQPS              = "kube-api-qps"
	flagKubeAPIBurst            = "kube-api-burst"

	defaultKubeconfig              = ""
	defaultLeaderElectionID        = "amazon-network-policy-controller-k8s"
	defaultLeaderElectionNamespace = ""
	defaultWatchNamespace          = corev1.NamespaceAll
	defaultMetricsAddr             = ":8080"
	defaultHealthProbeBindAddress  = ":8081"
	defaultQPS                     = 20
	defaultBurst                   = 100
)

// RuntimeConfig stores the configuration for the controller-runtime
type RuntimeConfig struct {
	APIServer               string
	KubeConfig              string
	MetricsBindAddress      string
	HealthProbeBindAddress  string
	EnableLeaderElection    bool
	LeaderElectionID        string
	LeaderElectionNamespace string
	WatchNamespace          string
	SyncPeriod              time.Duration
	KubeAPIQPS              float32
	KubeAPIBurst            int
}

func (c *RuntimeConfig) BindFlags(fs *pflag.FlagSet) {
	fs.StringVar(&c.KubeConfig, flagKubeconfig, defaultKubeconfig,
		"Path to the kubeconfig file containing authorization and API server information.")
	fs.StringVar(&c.MetricsBindAddress, flagMetricsBindAddr, defaultMetricsAddr,
		"The address the metric endpoint binds to.")
	fs.StringVar(&c.HealthProbeBindAddress, flagHealthProbeBindAddr, defaultHealthProbeBindAddress,
		"The address the health probes binds to.")
	fs.BoolVar(&c.EnableLeaderElection, flagEnableLeaderElection, true,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	fs.StringVar(&c.LeaderElectionID, flagLeaderElectionID, defaultLeaderElectionID,
		"Name of the leader election ID to use for this controller")
	fs.StringVar(&c.LeaderElectionNamespace, flagLeaderElectionNamespace, defaultLeaderElectionNamespace,
		"Name of the leader election ID to use for this controller")
	fs.StringVar(&c.WatchNamespace, flagWatchNamespace, defaultWatchNamespace,
		"Namespace the controller watches for updates to Kubernetes objects, If empty, all namespaces are watched.")
	fs.Float32Var(&c.KubeAPIQPS, flagKubeAPIQPS, defaultQPS,
		"Maximum queries per second from the controller to the Kubernetes API server.")
	fs.IntVar(&c.KubeAPIBurst, flagKubeAPIBurst, defaultBurst,
		"Maximum burst of queries from the controller to the Kubernetes API server.")
}

// BuildRestConfig builds the REST config for the controller runtime
// Note: the ByObject opts should include all the objects that the controller watches for
func BuildRestConfig(rtCfg RuntimeConfig) (*rest.Config, error) {
	var restCFG *rest.Config
	var err error
	if rtCfg.KubeConfig == "" {
		restCFG, err = rest.InClusterConfig()
	} else {
		restCFG, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			&clientcmd.ClientConfigLoadingRules{ExplicitPath: rtCfg.KubeConfig}, &clientcmd.ConfigOverrides{}).ClientConfig()
	}
	if err != nil {
		return nil, err
	}
	restCFG.QPS = rtCfg.KubeAPIQPS
	restCFG.Burst = rtCfg.KubeAPIBurst
	return restCFG, nil
}

// podCacheFieldSelector returns a server-side field selector applied to the Pod
// informer. It drops two classes of pods that the controller never has anything
// useful to do with, so they never reach the wire on the initial List/WatchList
// nor occupy memory in the cache:
//
//   - terminal phase (Succeeded / Failed): IsPodNetworkReady already excludes
//     them, but doing it server-side avoids decoding+storing them at all.
//   - unscheduled (spec.nodeName == ""): such pods cannot have a Status.PodIP
//     and the eventhandler early-returns when GetPodIP is empty
//     (internal/eventhandlers/pod.go enqueueReferredPolicies).
//
// When a pod transitions out of the matching set (e.g. Running -> Succeeded),
// the apiserver synthesizes a watch.Deleted event so the controller's existing
// Delete handler can remove the pod from any PolicyEndpoints. When a pod
// transitions into the matching set (scheduler assigns nodeName), the apiserver
// synthesizes a watch.Added event.
func podCacheFieldSelector() fields.Selector {
	return fields.AndSelectors(
		fields.OneTermNotEqualSelector("status.phase", string(corev1.PodSucceeded)),
		fields.OneTermNotEqualSelector("status.phase", string(corev1.PodFailed)),
		fields.OneTermNotEqualSelector("spec.nodeName", ""),
	)
}

// serviceCacheFieldSelector drops headless Services from the informer cache.
// Consumers already skip ClusterIPNone, so listing them is wasted work.
func serviceCacheFieldSelector() fields.Selector {
	return fields.OneTermNotEqualSelector("spec.clusterIP", corev1.ClusterIPNone)
}

// BuildCacheOptions returns a cache.Options struct for this controller.
func BuildCacheOptions() cache.Options {
	cacheOptions := cache.Options{
		ReaderFailOnMissingInformer: true,
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}: {
				Transform: k8s.StripDownPodTransformFunc,
				Field:     podCacheFieldSelector(),
			},
			&corev1.Service{}: {
				Transform: k8s.StripDownServiceTransformFunc,
				Field:     serviceCacheFieldSelector(),
			},
			&corev1.Namespace{}:                  {},
			&networkingv1.NetworkPolicy{}:        {},
			&v1alpha1.PolicyEndpoint{}:           {},
			&v1alpha1.ApplicationNetworkPolicy{}: {},
			&v1alpha1.ClusterNetworkPolicy{}:     {},
			&v1alpha1.ClusterPolicyEndpoint{}:    {},
		},
	}
	return cacheOptions
}

// BuildRuntimeOptions builds the options for the controller runtime based on config
func BuildRuntimeOptions(rtCfg RuntimeConfig, scheme *runtime.Scheme) ctrl.Options {
	cacheOptions := BuildCacheOptions()
	// if WatchNamespace in Options is not set, cache will watch for all namespaces
	if rtCfg.WatchNamespace != corev1.NamespaceAll {
		cacheOptions.DefaultNamespaces = map[string]cache.Config{
			rtCfg.WatchNamespace: {},
		}
	}
	return ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 metricsserver.Options{BindAddress: rtCfg.MetricsBindAddress},
		HealthProbeBindAddress:  rtCfg.HealthProbeBindAddress,
		LeaderElection:          rtCfg.EnableLeaderElection,
		LeaderElectionID:        rtCfg.LeaderElectionID,
		LeaderElectionNamespace: rtCfg.LeaderElectionNamespace,
		Cache:                   cacheOptions,
	}
}
