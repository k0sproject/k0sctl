package phase

import (
	"errors"
	"testing"

	"github.com/k0sproject/dig"
	"github.com/k0sproject/k0sctl/pkg/apis/k0sctl.k0sproject.io/v1beta1"
	"github.com/k0sproject/k0sctl/pkg/apis/k0sctl.k0sproject.io/v1beta1/cluster"
	"github.com/stretchr/testify/require"
)

func clusterWithNetworkProvider(provider string) *v1beta1.Cluster {
	cfg := dig.Mapping{}
	if provider != "" {
		cfg = dig.Mapping{"spec": dig.Mapping{"network": dig.Mapping{"provider": provider}}}
	}
	return &v1beta1.Cluster{Spec: &cluster.Spec{K0s: &cluster.K0s{Config: cfg}}}
}

func TestCustomCNI(t *testing.T) {
	require.True(t, customCNI(clusterWithNetworkProvider("custom")))
	require.True(t, customCNI(clusterWithNetworkProvider("Custom")))
	require.False(t, customCNI(clusterWithNetworkProvider("calico")))
	require.False(t, customCNI(clusterWithNetworkProvider("")))
	require.False(t, customCNI(&v1beta1.Cluster{Spec: &cluster.Spec{}}))
	require.False(t, customCNI(nil))
}

// Without spec.k0s.config, k0sctl keeps the config that is already on the leader.
func TestCustomCNIExistingConfig(t *testing.T) {
	withExisting := func(k0sConfig dig.Mapping, existing string) *v1beta1.Cluster {
		leader := &cluster.Host{Role: "controller"}
		leader.Metadata.K0sExistingConfig = existing
		return &v1beta1.Cluster{Spec: &cluster.Spec{
			Hosts: cluster.Hosts{leader, {Role: "worker"}},
			K0s:   &cluster.K0s{Config: k0sConfig},
		}}
	}

	require.True(t, customCNI(withExisting(nil, "spec:\n  network:\n    provider: custom\n")))
	require.False(t, customCNI(withExisting(nil, "spec:\n  network:\n    provider: calico\n")))
	require.False(t, customCNI(withExisting(nil, "spec: [")))
	// A provided configuration replaces the existing one.
	require.False(t, customCNI(withExisting(clusterWithNetworkProvider("calico").Spec.K0s.Config, "spec:\n  network:\n    provider: custom\n")))
}

func TestNodeReadyError(t *testing.T) {
	waitErr := errors.New("node worker-1 is not ready")

	t.Run("custom network provider", func(t *testing.T) {
		err := nodeReadyError(clusterWithNetworkProvider("custom"), waitErr)
		require.ErrorIs(t, err, waitErr)
		require.ErrorContains(t, err, "--no-wait")
	})

	t.Run("built-in network provider", func(t *testing.T) {
		err := nodeReadyError(clusterWithNetworkProvider("kuberouter"), waitErr)
		require.Equal(t, waitErr, err)
	})
}
