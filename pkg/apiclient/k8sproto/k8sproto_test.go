package k8sproto

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// newOf returns a new zero value of the type v points to.
func newOf(v any) any {
	return reflect.New(reflect.TypeOf(v).Elem()).Interface()
}

// Each wrapper decodes JSON exactly as its Kubernetes type does. The golden
// test in pkg/apiclient covers the protobuf bytes and the JSON encoding.
func TestWrappersMatchKubernetesJSONDecoding(t *testing.T) {
	ts := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	list := &metav1.ListOptions{LabelSelector: "a=b", ResourceVersionMatch: metav1.ResourceVersionMatchExact, Limit: 3}
	get := &metav1.GetOptions{ResourceVersion: "1"}
	create := &metav1.CreateOptions{DryRun: []string{"All"}, FieldManager: "argo"}
	del := &metav1.DeleteOptions{GracePeriodSeconds: new(int64(0)), PropagationPolicy: new(metav1.DeletePropagationBackground)}
	logs := &corev1.PodLogOptions{Container: "main", Stream: new(corev1.LogStreamStderr), SinceTime: &ts}
	event := &corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "e"}, Message: "m", Count: 1, FirstTimestamp: ts}
	for name, s := range map[string]struct{ k8s, wrapped any }{
		"ListOptions":   {list, ListOptionsFrom(list)},
		"GetOptions":    {get, GetOptionsFrom(get)},
		"CreateOptions": {create, CreateOptionsFrom(create)},
		"DeleteOptions": {del, DeleteOptionsFrom(del)},
		"PodLogOptions": {logs, PodLogOptionsFrom(logs)},
		"Time":          {&ts, TimeFrom(&ts)},
		"Event":         {event, EventFrom(event)},
	} {
		t.Run(name, func(t *testing.T) {
			data, err := json.Marshal(s.k8s)
			require.NoError(t, err)

			k8sBack, wrappedBack := newOf(s.k8s), newOf(s.wrapped)
			require.NoError(t, json.Unmarshal(data, k8sBack))
			require.NoError(t, json.Unmarshal(data, wrappedBack))
			k8sAgain, err := json.Marshal(k8sBack)
			require.NoError(t, err)
			wrappedAgain, err := json.Marshal(wrappedBack)
			require.NoError(t, err)
			assert.JSONEq(t, string(k8sAgain), string(wrappedAgain))
		})
	}
}

// Time must use metav1.Time's JSON methods, not the ones it would otherwise
// promote from time.Time: those keep nanoseconds when encoding and leave the
// value unchanged when decoding null.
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
		})
	}

	t.Run("null resets a non-zero value", func(t *testing.T) {
		got := Time{Time: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
		require.NoError(t, json.Unmarshal([]byte("null"), &got))
		assert.True(t, got.IsZero())
	})
}

// Server handlers rely on K8sOrZero never returning nil for an unset field.
func TestK8sOrZero(t *testing.T) {
	assert.Equal(t, &metav1.ListOptions{}, (*ListOptions)(nil).K8sOrZero())
	k := &metav1.ListOptions{Limit: 1}
	assert.Same(t, k, ListOptionsFrom(k).K8sOrZero())
}
