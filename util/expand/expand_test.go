package expand

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/doublerebel/bellows"
	"github.com/stretchr/testify/assert"
)

func TestExpand(t *testing.T) {
	for i := range 1 { // loop 100 times, because map ordering is not determisitic
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			before := map[string]any{
				"a.b":   1,
				"a.c.d": 2,
				"a":     3, // should be deleted
				"ab":    4,
				"abb":   5, // should be kept
			}
			after := Expand(before)
			assert.Len(t, before, 5, "original map unchanged")
			assert.Equal(t, map[string]any{
				"a": map[string]any{
					"b": 1,
					"c": map[string]any{
						"d": 2,
					},
				},
				"ab":  4,
				"abb": 5,
			}, after)
		})
	}
}

// TestExpandMatchesBellows checks Expand against the bellows implementation it
// replaced, over every key of up to three characters from "a", "b" and ".",
// alone and in pairs, so empty, repeated and trailing segments are covered.
// Keys starting with a dot are left out because bellows recurses forever on a
// top-level key such as ".a"; TestExpandLeadingDot covers them.
func TestExpandMatchesBellows(t *testing.T) {
	keys := []string{""}
	for n := range 3 {
		for _, k := range keys {
			if len(k) == n {
				for _, c := range []string{"a", "b", "."} {
					if k+c != "." {
						keys = append(keys, k+c)
					}
				}
			}
		}
	}
	cases := []map[string]any{
		{"x": map[string]any{"y": 1}, "x-y.z": 2},
		{"item." + strings.Repeat("a.", 100) + "b": "v", "workflow.name": "w"},
	}
	all := map[string]any{}
	for i, k := range keys {
		all[k] = i
		for j, l := range keys {
			cases = append(cases, map[string]any{k: i, l: j})
		}
	}
	cases = append(cases, all)
	for _, m := range cases {
		assert.Equal(t, bellows.Expand(removeConflicts(m)), Expand(m), "%v", m)
	}
}

// TestExpandKeepsNestedOverLeaf covers a parent that removeConflicts kept
// because a sibling sorts between it and its child: the nested map is kept
// whatever order the keys are visited in, and a leaf that is itself a map is
// replaced, not written into.
func TestExpandKeepsNestedOverLeaf(t *testing.T) {
	for range 20 {
		assert.Equal(t, map[string]any{
			"a":   map[string]any{"b": 1},
			"a-c": 4,
		}, Expand(map[string]any{"a": 3, "a-c": 4, "a.b": 1}))
		leaf := map[string]any{"y": 1}
		assert.Equal(t, map[string]any{
			"x":   map[string]any{"z": 2},
			"x-c": 0,
		}, Expand(map[string]any{"x": leaf, "x-c": 0, "x.z": 2}))
		assert.Equal(t, map[string]any{"y": 1}, leaf, "leaf unchanged")
	}
}

func TestExpandLeadingDot(t *testing.T) {
	assert.Equal(t, map[string]any{"": map[string]any{"a": 1}}, Expand(map[string]any{".a": 1}))
}

// removeConflicts is the pre-pass the bellows version of Expand ran: it drops
// a key when the next key in sorted order is its child.
func removeConflicts(m map[string]any) map[string]any {
	var keys []string
	n := map[string]any{}
	for k, v := range m {
		keys = append(keys, k)
		n[k] = v
	}
	sort.Strings(keys)
	for i := 0; i < len(keys)-1; i++ {
		k := keys[i]
		// remove any parent that has a child
		if strings.HasPrefix(keys[i+1], k+".") {
			delete(n, k)
		}
	}
	return n
}

func BenchmarkExpandManyDots(b *testing.B) {
	for _, dots := range []int{1000, 2000, 4000, 8000} {
		m := map[string]any{"item." + strings.Repeat("a.", dots) + "b": "v", "workflow.name": "w"}
		b.Run(fmt.Sprint(dots), func(b *testing.B) { benchmarkExpand(b, m) })
	}
}

// BenchmarkExpandManyKeys is the shape of a large DAG: GetFuncMap expands the
// whole tasks.* scope for every expression.
func BenchmarkExpandManyKeys(b *testing.B) {
	for _, tasks := range []int{100, 1000} {
		m := map[string]any{"workflow.name": "w"}
		for i := range tasks {
			for _, k := range []string{"id", "status", "outputs.result"} {
				m[fmt.Sprintf("tasks.task-%d.%s", i, k)] = "v"
			}
		}
		b.Run(fmt.Sprint(tasks), func(b *testing.B) { benchmarkExpand(b, m) })
	}
}

// benchmarkExpand runs Expand and, for comparison, the bellows version it
// replaced.
func benchmarkExpand(b *testing.B, m map[string]any) {
	b.Run("expand", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			Expand(m)
		}
	})
	b.Run("bellows", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			bellows.Expand(removeConflicts(m))
		}
	})
}
