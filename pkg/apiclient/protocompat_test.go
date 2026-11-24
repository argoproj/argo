package apiclient

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/argoproj/argo-workflows/v4/pkg/apiclient/k8sproto"
	workflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow"
)

// The package-level init probe already ran by the time this test executes; this
// pins that marshalling messages carrying Kubernetes types works (via the build
// tag or the patched vendor tree — see protocompat.go).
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
