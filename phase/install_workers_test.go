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
