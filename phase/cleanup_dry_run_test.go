package phase

import (
	"testing"

	"github.com/k0sproject/k0sctl/pkg/apis/k0sctl.k0sproject.io/v1beta1/cluster"
	"github.com/k0sproject/rig/v2/rigtest"
	"github.com/stretchr/testify/require"
)

type cleanUpPhase interface {
	SetManager(*Manager)
	CleanUp()
}

func TestCleanUpDryRunLeavesTheServiceEnvironmentAlone(t *testing.T) {
	tests := []struct {
		name  string
		role  string
		phase func(hosts cluster.Hosts) cleanUpPhase
	}{
		{"upgrade controllers", "controller", func(hosts cluster.Hosts) cleanUpPhase {
			return &UpgradeControllers{hosts: hosts}
		}},
		{"install controllers", "controller", func(hosts cluster.Hosts) cleanUpPhase {
			return &InstallControllers{hosts: hosts}
		}},
		{"install workers", "worker", func(hosts cluster.Hosts) cleanUpPhase {
			return &InstallWorkers{hosts: hosts}
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var cmds []string
			h := newMockHost(t, "host0", func(mr *rigtest.MockRunner) {
				mr.AddCommand(rigtest.Match(".*"), func(a *rigtest.A) error {
					cmds = append(cmds, a.Command)
					return nil
				})
			})
			h.Role = tc.role
			h.Environment = map[string]string{"HTTP_PROXY": "http://proxy:3128"}
			h.Metadata.K0sInstalled = true

			p := tc.phase(cluster.Hosts{h})
			p.SetManager(&Manager{DryRun: true})

			p.CleanUp()
			require.Empty(t, cmds, "a dry run must not touch the host")
		})
	}
}
