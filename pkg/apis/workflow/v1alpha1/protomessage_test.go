package v1alpha1

import (
	"os"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every message in generated.proto needs the ProtoMessage() method that
// hack/gen-protomessage.sh writes. Types the API returns would also fail to
// compile in pkg/apiclient without it; this also covers nested types.
func TestEveryProtoMessageHasMarker(t *testing.T) {
	read := func(name string, re string) map[string]bool {
		data, err := os.ReadFile(name)
		require.NoError(t, err)
		found := map[string]bool{}
		for _, m := range regexp.MustCompile(re).FindAllSubmatch(data, -1) {
			found[string(m[1])] = true
		}
		require.NotEmpty(t, found, name)
		return found
	}
	messages := read("generated.proto", `(?m)^message (\w+) \{`)
	markers := read("generated.protomessage.pb.go", `(?m)^func \(\*(\w+)\) ProtoMessage\(\) \{\}$`)
	assert.Equal(t, messages, markers, "run make codegen")
}
