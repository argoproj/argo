package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

func TestDatabaseConfig(t *testing.T) {
	assert.Equal(t, "my-host", DatabaseConfig{Host: "my-host"}.GetHostname())
	assert.Equal(t, "my-host:1234", DatabaseConfig{Host: "my-host", Port: 1234}.GetHostname())
}

func TestDBConfigConnectionTimeout(t *testing.T) {
	// Defaults to 5s when unset.
	assert.Equal(t, 5*time.Second, DBConfig{}.ConnectionTimeout())
	// Honors an explicit value.
	assert.Equal(t, 12*time.Second, DBConfig{ConnectionTimeoutSeconds: 12}.ConnectionTimeout())
}

func TestGetWorkflowActionTTL(t *testing.T) {
	// Defaults to 24h when unset.
	assert.Equal(t, 24*time.Hour, Config{}.GetWorkflowActionTTL())
	// Honors an explicit value.
	assert.Equal(t, time.Hour, Config{WorkflowActionTTLSeconds: ptr.To[int64](3600)}.GetWorkflowActionTTL())
	// Explicit zero means delete immediately.
	assert.Equal(t, time.Duration(0), Config{WorkflowActionTTLSeconds: ptr.To[int64](0)}.GetWorkflowActionTTL())
}

func TestSanitize(t *testing.T) {
	tests := []struct {
		c   Config
		err string
	}{
		{Config{Links: []*wfv1.Link{{URL: "javascript:foo"}}}, "protocol javascript is not allowed"},
		{Config{Links: []*wfv1.Link{{URL: "javASCRipt: //foo"}}}, "protocol javascript is not allowed"},
		{Config{Links: []*wfv1.Link{{URL: "http://foo.bar/?foo=<script>abc</script>bar"}}}, ""},
	}
	for _, tt := range tests {
		err := tt.c.Sanitize([]string{"http", "https"})
		if tt.err != "" {
			require.EqualError(t, err, tt.err)
		} else {
			require.NoError(t, err)
		}
	}
}
