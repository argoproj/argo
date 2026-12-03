package template

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/parser"

	exprenv "github.com/argoproj/argo-workflows/v4/util/expr/env"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/maps"
	varkeys "github.com/argoproj/argo-workflows/v4/util/variables/keys"
)

func init() {
	if os.Getenv("EXPRESSION_TEMPLATES") != "false" {
		registerKind(kindExpression)
	}
}

var (
	variablesToCheck = []string{
		varkeys.Item.Template(),
		varkeys.Retries.Template(),
		varkeys.RetriesLastExitCode.Template(),
		varkeys.RetriesLastStatus.Template(),
		varkeys.RetriesLastDuration.Template(),
		varkeys.RetriesLastMessage.Template(),
		varkeys.WorkflowStatus.Template(),
		varkeys.WorkflowFailures.Template(),
	}
)

// missingVarsInEnv returns the identifiers referenced by the expression that are absent from env
// (a present-but-nil leaf counts as present). Errors if the expression cannot be parsed.
func missingVarsInEnv(expression string, env map[string]any) ([]string, error) {
	identifiers, err := getIdentifiers(expression)
	if err != nil {
		return nil, err
	}
	var missing []string
	maxParts := maxKeyParts(env)
	for _, id := range identifiers {
		if !hasVarInEnv(env, id, maxParts) {
			missing = append(missing, id)
		}
	}
	return missing, nil
}

// anyVarNotInEnv returns the first late-binding variable (variablesToCheck) that the expression
// references but env lacks, or nil if there is none.
func anyVarNotInEnv(expression string, env map[string]any) *string {
	missing, err := missingVarsInEnv(expression, env)
	if err != nil {
		// Unparseable expressions can't be checked; compile/run will surface the error.
		return nil
	}
	for _, id := range missing {
		if slices.Contains(variablesToCheck, id) {
			return &id
		}
	}
	return nil
}

func expressionReplaceStrict(ctx context.Context, w io.Writer, expression string, env map[string]any, strictRegex *regexp.Regexp) (int, error) {
	// The template is JSON-marshaled. This JSON-unmarshals the expression to undo any character escapes.
	var unmarshalledExpression string
	err := json.Unmarshal(fmt.Appendf(nil, `"%s"`, expression), &unmarshalledExpression)
	if err != nil {
		// If we can't unmarshal, we can't parse. Fallback to expressionReplaceCore to handle it (likely error).
		return expressionReplaceCore(ctx, w, expression, env, false)
	}

	missingIdentifiers, err := missingVarsInEnv(unmarshalledExpression, env)
	if err != nil {
		// If we can't parse, we can't check variables. Fallback to expressionReplaceCore(false) to report syntax error.
		return expressionReplaceCore(ctx, w, expression, env, false)
	}

	// An expression naming the current task or step, guarded or not, waits for
	// the pass at execution, where that name is set (#17415).
	if strictRegex != nil && strictRegex != matchAllRegex && referencesCurrentNodeName(unmarshalledExpression) {
		return fmt.Fprintf(w, "{{%s%s}}", kindExpression, expression)
	}

	for _, id := range missingIdentifiers {
		if isStrictTag(strictRegex, id) {
			return 0, fmt.Errorf("failed to evaluate expression: %s is missing", id)
		}
	}

	// If we have missing identifiers but they are NOT strict, we allow unresolved.
	// If we have NO missing identifiers, we enforce resolution (to catch runtime errors),
	// unless the caller allows unresolved (strictRegex == nil), in which case runtime
	// failures are tolerated and the expression is left unresolved for later evaluation.
	allowUnresolved := len(missingIdentifiers) > 0 || strictRegex == nil
	return expressionReplaceCore(ctx, w, expression, env, allowUnresolved)
}

// referencesCurrentNodeName reports whether expression accesses tasks.name or
// steps.name, including under ?? where getIdentifiers does not report it.
func referencesCurrentNodeName(expression string) bool {
	tree, err := parser.Parse(expression)
	if err != nil {
		return false
	}
	v := &memberPathVisitor{}
	ast.Walk(&tree.Node, v)
	// tasks.name.outputs.result also visits its inner tasks.name: that is a
	// task called name, not the current one.
	for _, path := range v.paths {
		if isCurrentNodeName(path) && !slices.ContainsFunc(v.paths, func(other string) bool {
			return strings.HasPrefix(other, path+".")
		}) {
			return true
		}
	}
	return false
}

type memberPathVisitor struct {
	paths []string
}

func (v *memberPathVisitor) Visit(node *ast.Node) {
	if n, ok := (*node).(*ast.MemberNode); ok {
		if path, ok := getMemberPath(n); ok {
			v.paths = append(v.paths, path)
		}
	}
}

type identifierVisitor struct {
	identifiers []string
	seen        map[string]bool
	guarded     map[ast.Node]bool
}

func (v *identifierVisitor) Visit(node *ast.Node) {
	if v.guarded[*node] {
		return
	}
	if n, ok := (*node).(*ast.IdentifierNode); ok {
		if !v.seen[n.Value] {
			v.identifiers = append(v.identifiers, n.Value)
			v.seen[n.Value] = true
		}
	}
	if n, ok := (*node).(*ast.MemberNode); ok {
		path, ok := getMemberPath(n)
		if ok {
			if !v.seen[path] {
				v.identifiers = append(v.identifiers, path)
				v.seen[path] = true
			}
		}
	}
}

func getMemberPath(node *ast.MemberNode) (string, bool) {
	var parts []string
	curr := node
	for {
		if curr.Optional {
			return "", false
		}
		prop, ok := curr.Property.(*ast.StringNode)
		if !ok {
			return "", false
		}
		parts = append(parts, prop.Value)

		if id, isIdent := curr.Node.(*ast.IdentifierNode); isIdent {
			parts = append(parts, id.Value)
			slices.Reverse(parts)
			return strings.Join(parts, "."), true
		}

		next, ok := curr.Node.(*ast.MemberNode)
		if !ok {
			return "", false
		}
		curr = next
	}
}

// guardVisitor collects the member nodes whose access is guarded by the
// nil-coalescing (??) or optional-chaining (?.) operators, so they are not
// reported as strictly-required identifiers. Base identifiers are left
// untouched so a genuinely-unavailable variable still triggers a requeue.
type guardVisitor struct {
	guarded map[ast.Node]bool
}

func (v *guardVisitor) Visit(node *ast.Node) {
	switch n := (*node).(type) {
	case *ast.BinaryNode:
		if n.Operator == "??" {
			ast.Walk(&n.Left, &memberMarker{guarded: v.guarded})
		}
	case *ast.MemberNode:
		if n.Optional {
			if _, ok := n.Node.(*ast.MemberNode); ok {
				v.guarded[n.Node] = true
			}
		}
	}
}

type memberMarker struct {
	guarded map[ast.Node]bool
}

func (m *memberMarker) Visit(node *ast.Node) {
	if _, ok := (*node).(*ast.MemberNode); ok {
		m.guarded[*node] = true
	}
}

func getIdentifiers(expression string) ([]string, error) {
	tree, err := parser.Parse(expression)
	if err != nil {
		return nil, err
	}
	guarded := make(map[ast.Node]bool)
	ast.Walk(&tree.Node, &guardVisitor{guarded: guarded})
	visitor := &identifierVisitor{
		seen:    make(map[string]bool),
		guarded: guarded,
	}
	ast.Walk(&tree.Node, visitor)
	return visitor.identifiers, nil
}

// EvaluateExpression evaluates an unwrapped expression with the same environment and unresolved
// semantics used by expression template replacement. The resolved return value is false when
// evaluation is allowed to remain unresolved; syntax errors are always returned.
func EvaluateExpression(ctx context.Context, expression string, replaceMap map[string]any, allowUnresolved bool) (result any, resolved bool, err error) {
	env := exprenv.GetFuncMap(replaceMap)
	if _, err := missingVarsInEnv(expression, env); err != nil {
		return nil, false, fmt.Errorf("failed to evaluate expression: %w", err)
	}
	return evaluateExpression(ctx, expression, env, allowUnresolved)
}

func evaluateExpression(ctx context.Context, expression string, env map[string]any, allowUnresolved bool) (result any, resolved bool, err error) {
	shouldAllowFailure := false
	maps.VisitMap(env, func(key string, value any) bool {
		rv := reflect.Indirect(reflect.ValueOf(value))
		if rv.Kind() == reflect.String && IsPlaceholder(rv.String()) {
			shouldAllowFailure = true
			return false
		}
		return true
	})

	log := logging.RequireLoggerFromContext(ctx)
	if varNameNotInEnv := anyVarNotInEnv(expression, env); varNameNotInEnv != nil && allowUnresolved {
		// This keeps late-binding expressions unresolved instead of resolving them to nil or an empty string.
		// See https://github.com/argoproj/argo-workflows/issues/5388, https://github.com/argoproj/argo-workflows/issues/15008,
		// https://github.com/argoproj/argo-workflows/issues/10393, https://github.com/expr-lang/expr/issues/330
		log.WithField("variable", *varNameNotInEnv).Debug(ctx, "variable not in env but unresolved is allowed")
		return nil, false, nil
	}

	program, err := expr.Compile(expression, expr.Env(env))
	if err != nil {
		if allowUnresolved || shouldAllowFailure {
			log.WithError(err).Debug(ctx, "Result and error are unresolved")
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("failed to evaluate expression: %w", err)
	}

	result, err = expr.Run(program, env)
	if err != nil || result == nil {
		if allowUnresolved || shouldAllowFailure {
			log.WithError(err).Debug(ctx, "Result and error are unresolved")
			return nil, false, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("failed to evaluate expression: %w", err)
		}
		return nil, false, fmt.Errorf("failed to evaluate expression %q", expression)
	}

	return result, true, nil
}

func expressionReplaceCore(ctx context.Context, w io.Writer, expression string, env map[string]any, allowUnresolved bool) (int, error) {
	log := logging.RequireLoggerFromContext(ctx)
	// The template is JSON-marshaled. This JSON-unmarshals the expression to undo any character escapes.
	var unmarshalledExpression string
	err := json.Unmarshal(fmt.Appendf(nil, `"%s"`, expression), &unmarshalledExpression)
	if err != nil && allowUnresolved {
		log.WithError(err).Debug(ctx, "unresolved is allowed")
		return fmt.Fprintf(w, "{{%s%s}}", kindExpression, expression)
	}
	if err != nil {
		return 0, fmt.Errorf("failed to unmarshall JSON expression: %w", err)
	}

	result, resolved, err := evaluateExpression(ctx, unmarshalledExpression, env, allowUnresolved)
	if err != nil {
		return 0, err
	}
	if !resolved {
		return fmt.Fprintf(w, "{{%s%s}}", kindExpression, expression)
	}
	resultMarshaled, err := json.Marshal(result)
	if (err != nil || resultMarshaled == nil) && allowUnresolved {
		log.WithError(err).Debug(ctx, "resultMarshaled is nil and unresolved is allowed ")
		return fmt.Fprintf(w, "{{%s%s}}", kindExpression, expression)
	}
	if err != nil {
		return 0, fmt.Errorf("failed to marshal evaluated expression: %w", err)
	}
	if resultMarshaled == nil {
		return 0, fmt.Errorf("failed to marshal evaluated marshaled expression %q", expression)
	}
	marshaledLength := len(resultMarshaled)

	// Trim leading and trailing quotes. The value is being inserted into something that's already a string.
	if len(resultMarshaled) > 1 && resultMarshaled[0] == '"' && resultMarshaled[marshaledLength-1] == '"' {
		return w.Write(resultMarshaled[1 : marshaledLength-1])
	}

	resultQuoted := []byte(strconv.Quote(string(resultMarshaled)))
	return w.Write(resultQuoted[1 : len(resultQuoted)-1])
}

func EnvMap(replaceMap map[string]string) map[string]any {
	envMap := make(map[string]any)
	for k, v := range replaceMap {
		envMap[k] = v
	}
	return envMap
}

// maxKeyParts returns the largest number of dot-separated parts in a key of env.
func maxKeyParts(env map[string]any) int {
	maxParts := 0
	for key := range env {
		maxParts = max(maxParts, strings.Count(key, ".")+1)
	}
	return maxParts
}

// hasVarInEnv checks if a parameter is in env or not. maxParts is
// maxKeyParts(env): no longer prefix of parameter can be a key of env.
func hasVarInEnv(env map[string]any, parameter string, maxParts int) bool {
	if _, ok := env[parameter]; ok {
		return true
	}

	parts := strings.Split(parameter, ".")
	var current any
	found := false
	remainingParts := parts

	// Try to find the longest matching prefix in env
	for i := min(len(parts), maxParts); i > 0; i-- {
		prefix := strings.Join(parts[:i], ".")
		if val, ok := env[prefix]; ok {
			current = val
			remainingParts = parts[i:]
			found = true
			break
		}
	}

	if !found {
		// If no prefix found, start from env itself (if env is the root object)
		// But in our case env is a map[string]any, so if no key matched, we probably can't traverse.
		// However, let's keep existing behavior: start traversing from env as if it's the root.
		current = env
		remainingParts = parts
	}

	// Traverse the remaining parts
	for i, part := range remainingParts {
		if current == nil {
			return false
		}

		rVal := reflect.ValueOf(current)
		for rVal.Kind() == reflect.Pointer {
			if rVal.IsNil() {
				return false
			}
			rVal = rVal.Elem()
		}

		switch rVal.Kind() {
		case reflect.Map:
			val := rVal.MapIndex(reflect.ValueOf(part))
			if !val.IsValid() {
				return false
			}
			current = val.Interface()
		case reflect.Struct:
			field := rVal.FieldByName(part)
			if !field.IsValid() {
				// Search anonymous fields manually to ensure we find embedded fields
				for j := 0; j < rVal.NumField(); j++ {
					fType := rVal.Type().Field(j)
					if fType.Anonymous {
						embeddedValue := rVal.Field(j)
						// Handle pointer to embedded struct
						for embeddedValue.Kind() == reflect.Pointer {
							if embeddedValue.IsNil() {
								break
							}
							embeddedValue = embeddedValue.Elem()
						}
						if embeddedValue.Kind() == reflect.Struct {
							// If we are looking for the embedded type itself (e.g. "Time" in metav1.Time)
							if fType.Name == part {
								field = rVal.Field(j)
								break
							}
							if foundField := embeddedValue.FieldByName(part); foundField.IsValid() {
								field = foundField
								break
							}
						}
					}
				}
			}

			if !field.IsValid() {
				return false
			}
			if !field.CanInterface() {
				return false
			}
			current = field.Interface()
		default:
			return false
		}

		// If this was the last part, we found it
		if i == len(remainingParts)-1 {
			return true
		}
	}

	return found && len(remainingParts) == 0
}
