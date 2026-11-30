package apiclient_test

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	eventsourcepkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/eventsource"
	"github.com/argoproj/argo-workflows/v4/pkg/apiclient/k8sproto"
	workflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow"
)

// goldenMessages returns API messages carrying each Kubernetes type the API
// embeds, with every field the server reads set.
func goldenMessages() map[string]proto.Message {
	ts := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 600000000, time.UTC))
	return map[string]proto.Message{
		"ListOptions": &workflowpkg.WorkflowListRequest{Namespace: "argo", ListOptions: &k8sproto.ListOptions{
			LabelSelector: "a=b", FieldSelector: "metadata.name=x", Watch: true, ResourceVersion: "12",
			ResourceVersionMatch: metav1.ResourceVersionMatchNotOlderThan, TimeoutSeconds: ptr.To[int64](30),
			Limit: 5, Continue: "token", AllowWatchBookmarks: true, SendInitialEvents: new(true),
		}},
		"GetOptions":    &workflowpkg.WorkflowGetRequest{Name: "wf", Namespace: "argo", GetOptions: &k8sproto.GetOptions{ResourceVersion: "34"}},
		"CreateOptions": &workflowpkg.WorkflowCreateRequest{Namespace: "argo", CreateOptions: &k8sproto.CreateOptions{DryRun: []string{"All"}, FieldManager: "argo", FieldValidation: "Strict"}},
		"DeleteOptions": &workflowpkg.WorkflowDeleteRequest{Name: "wf", Namespace: "argo", DeleteOptions: &k8sproto.DeleteOptions{
			GracePeriodSeconds: ptr.To[int64](0), Preconditions: &metav1.Preconditions{UID: ptr.To(types.UID("uid")), ResourceVersion: new("56")},
			PropagationPolicy: ptr.To(metav1.DeletePropagationForeground), DryRun: []string{"All"},
		}},
		"PodLogOptions": &workflowpkg.WorkflowLogRequest{Name: "wf", Namespace: "argo", LogOptions: &k8sproto.PodLogOptions{
			Container: "main", Follow: true, Previous: true, SinceSeconds: ptr.To[int64](60), SinceTime: &ts,
			Timestamps: true, TailLines: ptr.To[int64](10), LimitBytes: ptr.To[int64](1024), Stream: ptr.To(corev1.LogStreamStdout),
		}},
		"Time":     &eventsourcepkg.LogEntry{Namespace: "argo", Msg: "hello", Time: k8sproto.TimeFrom(&ts)},
		"ZeroTime": &eventsourcepkg.LogEntry{Namespace: "argo", Time: &k8sproto.Time{}},
		"Event": &workflowpkg.EventWatchEvent{Type: "ADDED", Object: &k8sproto.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "ev", Namespace: "argo", CreationTimestamp: ts},
			InvolvedObject: corev1.ObjectReference{Kind: "Workflow", Name: "wf", Namespace: "argo"},
			Reason:         "WorkflowRunning", Message: "100% running", Type: corev1.EventTypeNormal,
			FirstTimestamp: ts, LastTimestamp: ts, Count: 2,
		}},
	}
}

type golden struct {
	Proto string `json:"proto"`
	JSON  string `json:"json"`
}

// The protobuf bytes and the encoding/json output (what the HTTP gateway
// writes) of messages that embed Kubernetes types must not change when the Go
// types carrying them do. Regenerate with UPDATE_GOLDEN=1 only for an
// intended wire or JSON change.
func TestKubernetesTypesWireAndJSONGolden(t *testing.T) {
	got := map[string]golden{}
	for name, msg := range goldenMessages() {
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
		require.NoError(t, err, name)
		j, err := json.Marshal(msg)
		require.NoError(t, err, name)
		got[name] = golden{Proto: hex.EncodeToString(b), JSON: string(j)}

		// Round trip through protobuf.
		back := msg.ProtoReflect().New().Interface()
		require.NoError(t, proto.Unmarshal(b, back), name)
		b2, err := proto.MarshalOptions{Deterministic: true}.Marshal(back)
		require.NoError(t, err, name)
		assert.Equal(t, b, b2, "%s: protobuf round trip changed the bytes", name)
	}

	path := filepath.Join("testdata", "k8stypes-golden.json")
	if os.Getenv("UPDATE_GOLDEN") != "" {
		data, err := json.MarshalIndent(got, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll("testdata", 0o755))
		require.NoError(t, os.WriteFile(path, append(data, '\n'), 0o644))
	}
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var want map[string]golden
	require.NoError(t, json.Unmarshal(data, &want))
	assert.Equal(t, want, got)
}
