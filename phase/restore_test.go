package phase

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/k0sproject/rig/v2/rigtest"
	"github.com/stretchr/testify/require"
)

func TestRestoreDryRunLeavesTheHostAlone(t *testing.T) {
	backup := filepath.Join(t.TempDir(), "backup.tar.gz")
	require.NoError(t, os.WriteFile(backup, []byte("backup"), 0o600))

	var cmds []string
	h := newMockHost(t, "controller0", func(mr *rigtest.MockRunner) {
		mr.AddCommand(rigtest.Match(".*"), func(a *rigtest.A) error {
			cmds = append(cmds, a.Command)
			return nil
		})
	})
	h.Role = "controller"

	m := &Manager{DryRun: true}
	p := &Restore{
		GenericPhase: GenericPhase{manager: m},
		RestoreFrom:  backup,
		leader:       h,
	}

	require.NoError(t, p.Run(t.Context()))
	require.Empty(t, cmds, "a dry run must not run anything on the host")
	require.NotEmpty(t, m.dryMessages[h.String()], "a dry run should report the restore it would do")
}
