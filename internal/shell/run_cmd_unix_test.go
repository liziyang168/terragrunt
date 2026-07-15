//go:build linux || darwin

package shell_test

import (
	"bytes"
	"context"
	"io"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gruntwork-io/terragrunt/internal/configbridge"
	"github.com/gruntwork-io/terragrunt/internal/os/signal"
	"github.com/gruntwork-io/terragrunt/internal/shell"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"

	"github.com/gruntwork-io/terragrunt/pkg/options"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunCommandWithOutputInterrupt(t *testing.T) {
	t.Parallel()

	ready := make(chan struct{})
	terragruntOptions, err := options.NewTerragruntOptionsForTest("")
	require.NoError(t, err, "Unexpected error creating NewTerragruntOptionsForTest: %v", err)

	l := logger.CreateLogger()

	errCh := make(chan error, 1)
	expectedWait := 1

	ctx, cancel := context.WithCancelCause(t.Context())

	cmdPath := "testdata/test_sigint_wait.sh"

	shellOpts := configbridge.ShellRunOptsFromOpts(terragruntOptions)
	// Forward the interrupt near-immediately instead of waiting the production
	// grace period so the test does not pay that delay.
	shellOpts.SignalForwardingDelay = 10 * time.Millisecond

	v := venv.OSVenv().
		WithWriter(&shellSignalReadyWriter{ready: ready}).
		WithErrWriter(io.Discard)

	go func() {
		_, err := shell.RunCommandWithOutput(
			ctx,
			l,
			v,
			shellOpts,
			"",
			false,
			false,
			cmdPath,
			strconv.Itoa(expectedWait),
		)
		errCh <- err
	}()

	waitForShellSignalTestReady(t, ready, errCh)
	cancel(signal.NewContextCanceledError(syscall.SIGINT))

	actualErr := <-errCh
	require.Error(t, actualErr, "Expected an error but got none")

	// A graceful shutdown lets the script's SIGINT trap run and exit with
	// expectedWait; a SIGKILL would report a signal status instead.
	retCode, codeErr := util.GetExitCode(actualErr)
	require.NoError(t, codeErr)
	assert.Equal(t, expectedWait, retCode,
		"expected the subprocess to gracefully handle SIGINT and exit with %d", expectedWait)
}

type shellSignalReadyWriter struct {
	ready chan<- struct{}
	once  sync.Once
}

func (writer *shellSignalReadyWriter) Write(data []byte) (int, error) {
	if bytes.Contains(data, []byte("ready")) {
		writer.once.Do(func() {
			close(writer.ready)
		})
	}

	return len(data), nil
}

func waitForShellSignalTestReady(t *testing.T, ready <-chan struct{}, errCh <-chan error) {
	t.Helper()

	select {
	case <-ready:
		return
	case err := <-errCh:
		t.Fatalf("Command exited before signaling readiness: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Timed out waiting for shell signal test process readiness")
	}
}
