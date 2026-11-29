package apiclient

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/argoproj/argo-workflows/v4/pkg/apiclient/k8sproto"
	workflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow"
)

// Messages carrying Kubernetes types marshal with a plain build: no build tag
// and no patched dependencies, because those fields hold k8sproto wrappers.
func TestProtoCompat_MarshalKubernetesTypes(t *testing.T) {
	data, err := proto.Marshal(&workflowpkg.WorkflowGetRequest{
		Name:       "wf",
		Namespace:  "ns",
		GetOptions: &k8sproto.GetOptions{ResourceVersion: "rv"},
	})
	require.NoError(t, err)

	var got workflowpkg.WorkflowGetRequest
	require.NoError(t, proto.Unmarshal(data, &got))
	require.NotNil(t, got.GetGetOptions())
	require.Equal(t, "rv", got.GetGetOptions().ResourceVersion)
}
