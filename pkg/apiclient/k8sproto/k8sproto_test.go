package k8sproto

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/protoadapt"
	"google.golang.org/protobuf/reflect/protoreflect"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

type k8sMessage interface {
	Marshal() ([]byte, error)
}

// newOf returns a new zero value of the type v points to.
func newOf(v any) any {
	return reflect.New(reflect.TypeOf(v).Elem()).Interface()
}

func samples() map[string]struct {
	k8s     k8sMessage
	wrapped protoadapt.MessageV1
} {
	ts := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	list := &metav1.ListOptions{LabelSelector: "a=b", ResourceVersionMatch: metav1.ResourceVersionMatchExact, Limit: 3}
	get := &metav1.GetOptions{ResourceVersion: "1"}
	create := &metav1.CreateOptions{DryRun: []string{"All"}, FieldManager: "argo"}
	del := &metav1.DeleteOptions{GracePeriodSeconds: ptr.To[int64](0), PropagationPolicy: ptr.To(metav1.DeletePropagationBackground)}
	logs := &corev1.PodLogOptions{Container: "main", Stream: ptr.To(corev1.LogStreamStderr), SinceTime: &ts}
	event := &corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "e"}, Message: "m", Count: 1, FirstTimestamp: ts}
	return map[string]struct {
		k8s     k8sMessage
		wrapped protoadapt.MessageV1
	}{
		"ListOptions":   {list, ListOptionsFrom(list)},
		"GetOptions":    {get, GetOptionsFrom(get)},
		"CreateOptions": {create, CreateOptionsFrom(create)},
		"DeleteOptions": {del, DeleteOptionsFrom(del)},
		"PodLogOptions": {logs, PodLogOptionsFrom(logs)},
		"Time":          {&ts, TimeFrom(&ts)},
		"Event":         {event, EventFrom(event)},
	}
}

// Each wrapper encodes to exactly the Kubernetes bytes and JSON, and the
// protobuf runtime can build a descriptor for it. That fails (panics) for a
// Kubernetes type whose struct tags don't match its Go types.
func TestWrappersMatchKubernetesEncoding(t *testing.T) {
	for name, s := range samples() {
		t.Run(name, func(t *testing.T) {
			want, err := s.k8s.Marshal()
			require.NoError(t, err)

			m := protoadapt.MessageV2Of(s.wrapped)
			got, err := proto.Marshal(m)
			require.NoError(t, err)
			assert.Equal(t, want, got)

			back := m.ProtoReflect().New().Interface()
			require.NoError(t, proto.Unmarshal(got, back))
			again, err := proto.Marshal(back)
			require.NoError(t, err)
			assert.Equal(t, want, again)

			// Reflection over every field, as the HTTP gateway does when it
			// populates query parameters.
			m.ProtoReflect().Range(func(protoreflect.FieldDescriptor, protoreflect.Value) bool { return true })

			// The HTTP gateway encodes messages with encoding/json.
			wantJSON, err := json.Marshal(s.k8s)
			require.NoError(t, err)
			gotJSON, err := json.Marshal(s.wrapped)
			require.NoError(t, err)
			assert.JSONEq(t, string(wantJSON), string(gotJSON))

			k8sBack, wrappedBack := newOf(s.k8s), newOf(s.wrapped)
			require.NoError(t, json.Unmarshal(gotJSON, k8sBack))
			require.NoError(t, json.Unmarshal(gotJSON, wrappedBack))
			k8sAgain, err := json.Marshal(k8sBack)
			require.NoError(t, err)
			wrappedAgain, err := json.Marshal(wrappedBack)
			require.NoError(t, err)
			assert.JSONEq(t, string(k8sAgain), string(wrappedAgain))
		})
	}
}

// Conversion neither copies nor allocates: the server converts a request's
// options with K8s() and adds instance ID selectors to the result, which must
// reach the request. Guards the generator against switching to copies.
func TestConversionSharesValue(t *testing.T) {
	k := &metav1.ListOptions{LabelSelector: "a=b"}
	w := ListOptionsFrom(k)
	w.K8s().LabelSelector = "c=d"
	assert.Equal(t, "c=d", k.LabelSelector)
	assert.Same(t, k, w.K8s())

	assert.Nil(t, ListOptionsFrom(nil))
	assert.Nil(t, (*ListOptions)(nil).K8s())
}

func TestTimeJSONMatchesKubernetes(t *testing.T) {
	for name, k := range map[string]metav1.Time{
		"zero":    {},
		"seconds": metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		"nanos":   metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 678, time.UTC)),
	} {
		t.Run(name, func(t *testing.T) {
			want, err := json.Marshal(&k)
			require.NoError(t, err)
			got, err := json.Marshal(TimeFrom(&k))
			require.NoError(t, err)
			assert.JSONEq(t, string(want), string(got))

			var back Time
			require.NoError(t, json.Unmarshal(got, &back))
			var wantBack metav1.Time
			require.NoError(t, json.Unmarshal(want, &wantBack))
			assert.True(t, wantBack.Equal(back.K8s()))
		})
	}
}
