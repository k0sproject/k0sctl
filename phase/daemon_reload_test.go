package phase

import (
	"bytes"
	"testing"

	"github.com/k0sproject/k0sctl/pkg/apis/k0sctl.k0sproject.io/v1beta1"
	"github.com/k0sproject/k0sctl/pkg/apis/k0sctl.k0sproject.io/v1beta1/cluster"
	"github.com/k0sproject/rig/v2/rigtest"
	"github.com/stretchr/testify/require"
)

func TestDaemonReload(t *testing.T) {
	for _, tc := range []struct {
		name        string
		dryRun      bool
		wantReloads int
	}{
		{"dry run", true, 0},
		{"normal run", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reloads := 0
			h := newMockHost(t, "worker0", func(mr *rigtest.MockRunner) {
				mr.AddCommand(rigtest.Contains("stat /run/systemd/system"), func(*rigtest.A) error { return nil })
				mr.AddCommand(rigtest.Contains("systemctl daemon-reload"), func(*rigtest.A) error {
					reloads++
					return nil
				})
			})
			var output bytes.Buffer
			m := &Manager{
				Config: &v1beta1.Cluster{Spec: &cluster.Spec{Hosts: cluster.Hosts{h}}},
				DryRun: tc.dryRun,
				Writer: &output,
			}
			m.AddPhase(&DaemonReload{})
			require.NoError(t, m.Run(t.Context()))
			require.Equal(t, tc.wantReloads, reloads)
			if tc.dryRun {
				require.Contains(t, output.String(), "reload service manager")
			}
		})
	}
}
