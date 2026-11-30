//go:build !windows

package commands

import (
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// The plugin server binds its socket as soon as it starts, so its socket
// directory must already exist then, not be created alongside it.
func TestStartArtifactPluginServer_CreatesSocketDirFirst(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	pluginName := wfv1.ArtifactPluginName(fmt.Sprintf("init-test-%d", os.Getpid()))
	require.NoDirExists(t, pluginName.SocketDir())
	t.Cleanup(func() { _ = os.RemoveAll(pluginName.SocketDir()) })

	// The server is passed its socket path, as the controller passes it.
	command, closer, err := startArtifactPluginServer(ctx, pluginName, "sh",
		[]string{"-c", `test -d "$(dirname "$0")"`, pluginName.SocketPath()}, "init-artifact-test", false)
	require.NoError(t, err)
	defer closer()

	require.NoError(t, command.Wait(), "the socket directory did not exist when the server started")
}
