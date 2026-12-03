package executor

import (
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

func TestPodSource_YieldsOnce(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	t.Setenv(common.EnvVarTemplate, `{"name":"t"}`)
	t.Setenv(common.EnvVarNodeID, "node-1")
	t.Setenv(common.EnvVarDeadline, time.Now().Format(time.RFC3339))
	dir := t.TempDir()
	s := &PodSource{VarRunArgo: dir}

	task, ok, err := s.Next(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "t", task.Config.Template.Name)
	assert.Equal(t, "node-1", task.Config.NodeID)
	assert.Equal(t, PodPaths(dir), task.Paths)

	_, ok, err = s.Next(ctx)
	require.NoError(t, err)
	assert.False(t, ok)
}

// freePort returns a port nothing is listening on, so the test does not
// depend on 6060 being free on the machine running it.
func freePort(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	require.NoError(t, ln.Close())
	return port
}

// Every init, wait and supervisor container runs startPprof, so with
// ARGO_PPROF unset it must not log anything at all.
func TestStartPprofIsSilentWhenUnset(t *testing.T) {
	t.Setenv("ARGO_PPROF", "")
	hook := logging.NewTestHook()
	ctx := logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Debug, logging.Text, hook))

	assert.Empty(t, startPprof(ctx))
	assert.Empty(t, hook.AllEntries(), "nothing should be logged with ARGO_PPROF unset")
}

func TestStartPprofListensWhenSet(t *testing.T) {
	port := freePort(t)
	t.Setenv("ARGO_PPROF", "true")
	t.Setenv("ARGO_PPROF_PORT", port)
	ctx := logging.TestContext(t.Context())

	assert.Equal(t, net.JoinHostPort("127.0.0.1", port), startPprof(ctx))
}

func TestPprofPort(t *testing.T) {
	t.Setenv("ARGO_PPROF_PORT", "")
	assert.Equal(t, "6060", pprofPort(), "empty must fall back to the default")
	require.NoError(t, os.Unsetenv("ARGO_PPROF_PORT"))
	assert.Equal(t, "6060", pprofPort(), "unset must fall back to the default")
	t.Setenv("ARGO_PPROF_PORT", "7070")
	assert.Equal(t, "7070", pprofPort())
}
