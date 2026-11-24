package k8sproto

// Time embeds time.Time, so without these it would get time.Time's JSON
// methods (RFC3339Nano, zero time as "0001-01-01T00:00:00Z") instead of
// metav1.Time's (RFC3339 seconds, zero time as null).

func (t Time) MarshalJSON() ([]byte, error) { return t.K8s().MarshalJSON() }

func (t *Time) UnmarshalJSON(b []byte) error { return t.K8s().UnmarshalJSON(b) }

func (t Time) ToUnstructured() any { return t.K8s().ToUnstructured() }

func (t Time) MarshalQueryParameter() (string, error) { return t.K8s().MarshalQueryParameter() }

func (t *Time) UnmarshalQueryParameter(s string) error { return t.K8s().UnmarshalQueryParameter(s) }
