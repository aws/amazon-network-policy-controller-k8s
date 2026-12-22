//go:build e2e

package policymoves

import (
	"os"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// config holds the suite's tunables; see README.md for the environment variables.
type config struct {
	namespace     string
	image         string
	replicas      int32
	fillers       int32
	kinds         []string
	settleTimeout time.Duration
	keep          bool
}

func loadConfig() config {
	return config{
		namespace:     env("NPC_MOVES_NAMESPACE", "npc-moves-e2e"),
		image:         env("NPC_MOVES_IMAGE", "registry.k8s.io/e2e-test-images/agnhost:2.52"),
		replicas:      int32(envInt("NPC_MOVES_REPLICAS", 2)),
		fillers:       int32(envInt("NPC_MOVES_FILLERS", 250)),
		kinds:         strings.Split(env("NPC_MOVES_KINDS", "NetworkPolicy,ApplicationNetworkPolicy,ClusterNetworkPolicy"), ","),
		settleTimeout: envDuration("NPC_MOVES_SETTLE_TIMEOUT", 3*time.Minute),
		keep:          env("NPC_MOVES_KEEP", "false") == "true",
	}
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	v, err := strconv.Atoi(env(key, strconv.Itoa(def)))
	if err != nil {
		panic(key + ": " + err.Error())
	}
	return v
}

func envDuration(key string, def time.Duration) time.Duration {
	v, err := time.ParseDuration(env(key, def.String()))
	if err != nil {
		panic(key + ": " + err.Error())
	}
	return v
}

var (
	cfg       config
	k8sClient client.Client
)
