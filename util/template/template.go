package template

import (
	"bytes"
	"context"
	"io"
	"regexp"
	"strings"

	"github.com/valyala/fasttemplate"

	exprenv "github.com/argoproj/argo-workflows/v4/util/expr/env"
	varkeys "github.com/argoproj/argo-workflows/v4/util/variables/keys"
)

const (
	prefix = "{{"
	suffix = "}}"
)

type Template interface {
	Replace(ctx context.Context, replaceMap map[string]any, allowUnresolved bool) (string, error)
	ReplaceStrict(ctx context.Context, replaceMap map[string]any, strictPrefixes []string) (string, error)
}

func NewTemplate(s string) (Template, error) {
	template, err := fasttemplate.NewTemplate(s, prefix, suffix)
	if err != nil {
		return nil, err
	}
	return &impl{template}, nil
}

type impl struct {
	*fasttemplate.Template
}

func (t *impl) replace(ctx context.Context, replaceMap map[string]any, regex *regexp.Regexp, allowUnresolvedArtifacts bool) (string, error) {
	replacedTmpl := &bytes.Buffer{}
	// The env depends only on replaceMap, so it is built at most once per call and
	// shared by every expression tag, instead of expanding the whole map per tag.
	var env map[string]any
	var envHasPlaceholder bool
	_, err := t.ExecuteFunc(replacedTmpl, func(w io.Writer, tag string) (int, error) {
		kind, expression := parseTag(tag)
		switch kind {
		case kindExpression:
			if env == nil {
				env = exprenv.GetFuncMap(replaceMap)
				envHasPlaceholder = hasPlaceholder(env)
			}
			tagEnv := env
			if mayChangeEnv(expression) {
				// A tag that can change a map in place gets its own env, so the
				// change cannot reach the tags after it.
				tagEnv = exprenv.GetFuncMap(replaceMap)
			}
			return expressionReplaceStrict(ctx, w, expression, tagEnv, envHasPlaceholder, regex)
		default:
			return simpleReplaceStrict(ctx, w, tag, replaceMap, regex, allowUnresolvedArtifacts)
		}
	})
	return replacedTmpl.String(), err
}

// mayChangeEnv reports whether expression can call one of the sprig functions
// that change a map argument in place: set, unset and the merge family. It
// matches the names anywhere, so a false positive only costs a fresh env.
func mayChangeEnv(expression string) bool {
	e := strings.ToLower(expression)
	return strings.Contains(e, "set") || strings.Contains(e, "merge")
}

func (t *impl) Replace(ctx context.Context, replaceMap map[string]any, allowUnresolved bool) (string, error) {
	var regex *regexp.Regexp
	if !allowUnresolved {
		regex = matchAllRegex
	}
	return t.replace(ctx, replaceMap, regex, allowUnresolved)
}

func getStrictRegex(strictPrefixes []string) *regexp.Regexp {
	if len(strictPrefixes) == 0 {
		return nil
	}
	var patterns []string
	for _, p := range strictPrefixes {
		patterns = append(patterns, regexp.QuoteMeta(p))
	}
	// Match any string starting with one of the prefixes, followed by a dot or the end of the string.
	// This ensures that we match a full dot-segment (e.g., "tasks" matches "tasks.A" but not "tasksA").
	regexStr := "^((" + strings.Join(patterns, "|") + "))(\\.|$)"
	return regexp.MustCompile(regexStr)
}

// isStrictTag reports whether tag matches strictRegex and so must resolve.
// Under strict prefixes, {{tasks.name}} and {{steps.name}} match but name the
// current task or step, which is only set when it is executed: they are not
// references to a dependency, so they may stay unresolved for the pass that
// runs at execution (#17415). Replace with allowUnresolved=false
// (matchAllRegex) requires every tag to resolve, so it has no such exemption.
func isStrictTag(strictRegex *regexp.Regexp, tag string) bool {
	if strictRegex == nil {
		return false
	}
	if strictRegex != matchAllRegex && isCurrentNodeName(tag) {
		return false
	}
	return strictRegex.MatchString(tag)
}

// isCurrentNodeName reports whether tag is {{tasks.name}} or {{steps.name}}.
func isCurrentNodeName(tag string) bool {
	return tag == varkeys.TasksName.Template() || tag == varkeys.StepsName.Template()
}

func (t *impl) ReplaceStrict(ctx context.Context, replaceMap map[string]any, strictPrefixes []string) (string, error) {
	strictRegex := getStrictRegex(strictPrefixes)
	return t.replace(ctx, replaceMap, strictRegex, true)
}
