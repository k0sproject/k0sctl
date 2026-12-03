package phase

import (
	"testing"

	"github.com/k0sproject/k0sctl/pkg/apis/k0sctl.k0sproject.io/v1beta1/cluster"
	"github.com/k0sproject/rig/v2/rigtest"
	"github.com/stretchr/testify/require"
)

func TestUpgradeControllersCleanUpDryRunLeavesTheHostAlone(t *testing.T) {
	var cmds []string
	h := newMockHost(t, "controller0", func(mr *rigtest.MockRunner) {
		mr.AddCommand(rigtest.Match(".*"), func(a *rigtest.A) error {
			cmds = append(cmds, a.Command)
			return nil
		})
	})
	h.Role = "controller"
	h.Environment = map[string]string{"HTTP_PROXY": "http://proxy:3128"}

	p := &UpgradeControllers{hosts: cluster.Hosts{h}}
	p.SetManager(&Manager{DryRun: true})

	p.CleanUp()
	require.Empty(t, cmds, "a dry run must not clear the service environment")
}
