package phase

import (
	"testing"

	"github.com/k0sproject/k0sctl/pkg/apis/k0sctl.k0sproject.io/v1beta1/cluster"
	"github.com/k0sproject/rig/v2/rigtest"
	"github.com/stretchr/testify/require"
)

// newResetCountingLeader returns a leader host that counts the k0s reset commands run on it.
func newResetCountingLeader(t *testing.T, resets *int) *cluster.Host {
	t.Helper()
	h := newMockHost(t, "controller0", func(mr *rigtest.MockRunner) {
		mr.AddCommand(rigtest.Contains("reset"), func(_ *rigtest.A) error {
			*resets++
			return nil
		})
	})
	h.Role = "controller"
	return h
}

func TestInitializeK0sCleanUp(t *testing.T) {
	tests := []struct {
		name       string
		dryRun     bool
		ready      bool
		wantResets int
	}{
		{name: "leader that never became ready is reset", wantResets: 1},
		{name: "ready leader is kept when a later phase fails", ready: true},
		{name: "nothing is reset in a dry run", dryRun: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resets := 0
			h := newResetCountingLeader(t, &resets)
			h.Metadata.K0sInstalled = true
			h.Metadata.Ready = tc.ready

			p := &InitializeK0s{
				GenericPhase: GenericPhase{manager: &Manager{DryRun: tc.dryRun}},
				leader:       h,
			}
			p.CleanUp()

			require.Equal(t, tc.wantResets, resets)
		})
	}
}

// A dry run must not change the host, also when the leader has an environment to clean up.
func TestInitializeK0sCleanUpDryRunEnvironment(t *testing.T) {
	var mr *rigtest.MockRunner
	h := newMockHost(t, "controller0", func(m *rigtest.MockRunner) {
		mr = m
	})
	h.Role = "controller"
	h.Environment = map[string]string{"HTTP_PROXY": "http://proxy:3128"}
	h.Metadata.K0sInstalled = true

	p := &InitializeK0s{
		GenericPhase: GenericPhase{manager: &Manager{DryRun: true}},
		leader:       h,
	}
	p.CleanUp()

	require.Empty(t, mr.Commands())
}
