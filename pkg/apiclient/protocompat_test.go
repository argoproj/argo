package apiclient

import (
	"testing"

	eventsv1alpha1 "github.com/argoproj/argo-events/pkg/apis/events/v1alpha1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/protoadapt"

	"github.com/argoproj/argo-workflows/v4/pkg/apiclient/k8sproto"
	workflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow"
)

// The Argo Server API returns these Argo Events types directly, so they must
// keep their ProtoMessage() markers. argo-events generated with go-to-protobuf
// v0.36 or later drops them: such a bump then needs k8sproto-style wrappers.
var (
	_ protoadapt.MessageV1 = &eventsv1alpha1.EventSource{}
	_ protoadapt.MessageV1 = &eventsv1alpha1.EventSourceList{}
	_ protoadapt.MessageV1 = &eventsv1alpha1.Sensor{}
	_ protoadapt.MessageV1 = &eventsv1alpha1.SensorList{}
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
