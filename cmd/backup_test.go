package cmd

import (
	"context"
	"flag"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/k0sproject/k0sctl/phase"
	"github.com/k0sproject/k0sctl/pkg/apis/k0sctl.k0sproject.io/v1beta1"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"
)

func TestBackupDryRunPreservesExistingOutputOnFailure(t *testing.T) {
	output := filepath.Join(t.TempDir(), "backup.tar.gz")
	original := []byte("previous backup")
	require.NoError(t, os.WriteFile(output, original, 0o600))

	flags := flag.NewFlagSet("backup", flag.ContinueOnError)
	flags.String("output", "", "")
	require.NoError(t, flags.Parse([]string{"--output", output}))
	ctx := cli.NewContext(cli.NewApp(), flags, nil)
	manager := &phase.Manager{Config: &v1beta1.Cluster{}, DryRun: true, Writer: io.Discard}
	runCtx := context.WithValue(t.Context(), ctxManagerKey{}, manager)
	runCtx = context.WithValue(runCtx, ctxLogFileKey{}, "backup.log")
	runCtx, cancel := context.WithCancel(runCtx)
	ctx.Context = runCtx
	cancel()

	require.ErrorIs(t, backupCommand.Action(ctx), context.Canceled)
	got, err := os.ReadFile(output)
	require.NoError(t, err, "dry run deleted the existing backup")
	require.Equal(t, original, got)
}
