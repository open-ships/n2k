package n2k

import (
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/google/cel-go/cel"
	celast "github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/common/types/traits"
	"github.com/google/cel-go/interpreter"

	"github.com/open-ships/n2k/pgn"
)

// filter holds a compiled CEL expression that has been partitioned into
// pre-decode (metadata-only) and post-decode (struct field) stages.
type filter struct {
	preOnly  bool        // true if expression only references metadata
	hasPost  bool        // true if expression references msg.* fields
	preProg  cel.Program // evaluates metadata-only predicates (nil if none)
	postProg cel.Program // evaluates full expression including msg fields (nil if preOnly)
}

func (c *config) prepareFilter() error {
	if c.compiledFilter != nil || c.filterExpr == "" {
		return nil
	}
	f, err := compileFilter(c.filterExpr)
	if err == nil {
		c.compiledFilter = f
	}
	return err
}

// newFullEnv creates a CEL environment with all variables (metadata + msg).
func newFullEnv() (*cel.Env, error) {
	return cel.NewEnv(
		cel.Variable("pgn", cel.IntType),
		cel.Variable("source", cel.IntType),
		cel.Variable("priority", cel.IntType),
		cel.Variable("destination", cel.IntType),
		cel.Variable("msg", cel.DynType),
	)
}

// newMetaEnv creates a CEL environment with only metadata variables.
func newMetaEnv() (*cel.Env, error) {
	return cel.NewEnv(
		cel.Variable("pgn", cel.IntType),
		cel.Variable("source", cel.IntType),
		cel.Variable("priority", cel.IntType),
		cel.Variable("destination", cel.IntType),
	)
}

// compileFilter compiles a CEL expression and partitions it into pre/post stages.
// The expression is split at top-level AND (&&) boundaries: conjuncts that only
// reference metadata variables become the pre-filter (evaluated before decoding),
// while conjuncts that reference msg.* become the post-filter.
func compileFilter(expr string) (*filter, error) {
	fullEnv, err := newFullEnv()
	if err != nil {
		return nil, fmt.Errorf("creating CEL environment: %w", err)
	}

	ast, iss := fullEnv.Compile(expr)
	if iss != nil && iss.Err() != nil {
		return nil, fmt.Errorf("compiling filter expression: %w", iss.Err())
	}
	// A dynamic msg field may be boolean at runtime. Preserve that API while
	// rejecting expressions whose static type cannot be used as a predicate.
	if ast.OutputType() != cel.BoolType && ast.OutputType() != cel.DynType {
		return nil, fmt.Errorf("filter expression must return bool, got %s", ast.OutputType())
	}

	// The original program can run directly for metadata-only filters.
	program, err := fullEnv.Program(ast)
	if err != nil {
		return nil, fmt.Errorf("creating filter program: %w", err)
	}
	if !referencesMsg(ast.NativeRep().Expr()) {
		return &filter{preOnly: true, preProg: program}, nil
	}
	// Retain the original expression for post-decode short-circuit semantics.
	f := &filter{hasPost: true, postProg: program}
	var metaExprs []string
	for _, c := range flattenAnd(ast.NativeRep().Expr()) {
		if referencesMsg(c) {
			continue
		}
		expr, err := cel.ExprToString(c, ast.NativeRep().SourceInfo())
		if err != nil {
			return nil, fmt.Errorf("unparsing conjunct: %w", err)
		}
		metaExprs = append(metaExprs, "("+expr+")")
	}

	// Build pre-filter program from metadata-only conjuncts.
	if len(metaExprs) > 0 {
		metaEnv, err := newMetaEnv()
		if err != nil {
			return nil, fmt.Errorf("creating meta CEL environment: %w", err)
		}
		preExpr := strings.Join(metaExprs, " && ")
		preAst, iss := metaEnv.Compile(preExpr)
		if iss != nil && iss.Err() != nil {
			return nil, fmt.Errorf("compiling pre-filter: %w", iss.Err())
		}
		f.preProg, err = metaEnv.Program(preAst)
		if err != nil {
			return nil, fmt.Errorf("creating pre-filter program: %w", err)
		}
	}

	return f, nil
}

// flattenAnd recursively collects conjuncts from top-level && operators.
func flattenAnd(e celast.Expr) []celast.Expr {
	if e.Kind() == celast.CallKind {
		call := e.AsCall()
		if call.FunctionName() == "_&&_" && !call.IsMemberFunction() {
			args := call.Args()
			if len(args) == 2 {
				var result []celast.Expr
				result = append(result, flattenAnd(args[0])...)
				result = append(result, flattenAnd(args[1])...)
				return result
			}
		}
	}
	return []celast.Expr{e}
}

// referencesMsg returns true if the expression references the "msg" variable.
func referencesMsg(e celast.Expr) bool {
	switch e.Kind() {
	case celast.IdentKind:
		return e.AsIdent() == "msg"
	case celast.SelectKind:
		return referencesMsg(e.AsSelect().Operand())
	case celast.CallKind:
		call := e.AsCall()
		if call.IsMemberFunction() {
			if referencesMsg(call.Target()) {
				return true
			}
		}
		for _, arg := range call.Args() {
			if referencesMsg(arg) {
				return true
			}
		}
	case celast.ListKind:
		list := e.AsList()
		for i := 0; i < list.Size(); i++ {
			if referencesMsg(list.Elements()[i]) {
				return true
			}
		}
	case celast.MapKind:
		m := e.AsMap()
		for i := 0; i < m.Size(); i++ {
			entry := m.Entries()[i].AsMapEntry()
			if referencesMsg(entry.Key()) || referencesMsg(entry.Value()) {
				return true
			}
		}
	case celast.ComprehensionKind:
		comp := e.AsComprehension()
		return referencesMsg(comp.IterRange()) ||
			referencesMsg(comp.AccuInit()) ||
			referencesMsg(comp.LoopCondition()) ||
			referencesMsg(comp.LoopStep()) ||
			referencesMsg(comp.Result())
	}
	return false
}

// A small per-evaluation activation avoids building a metadata map for
// every frame. Programs are immutable and shared by concurrent scanners.
type filterActivation struct {
	pgn, source, priority, destination int64
	msg                                traits.Mapper
}

func (a *filterActivation) Parent() interpreter.Activation { return nil }

func (a *filterActivation) ResolveName(name string) (any, bool) {
	switch name {
	case "pgn":
		return a.pgn, true
	case "source":
		return a.source, true
	case "priority":
		return a.priority, true
	case "destination":
		return a.destination, true
	case "msg":
		return a.msg, a.msg != nil
	}
	return nil, false
}

func (f *filter) evalPre(info pgn.MessageInfo) bool {
	return evalPredicate(f.preProg, info, nil)
}

func (f *filter) evalPostWithInfo(info pgn.MessageInfo, fields map[string]any) bool {
	return evalPredicate(f.postProg, info, fields)
}

func evalPredicate(prog cel.Program, info pgn.MessageInfo, fields map[string]any) bool {
	if prog == nil {
		return true
	}
	a := &filterActivation{pgn: int64(info.PGN), source: int64(info.SourceId), destination: 255}
	if info.Priority != nil {
		a.priority = int64(*info.Priority)
	}
	if info.TargetId != nil {
		a.destination = int64(*info.TargetId)
	}
	if fields != nil {
		a.msg = filterFields{types.NewStringInterfaceMap(types.DefaultTypeAdapter, fields)}
	}
	out, _, err := prog.Eval(a)
	return err == nil && out == types.True
}

// CEL uses Find for selections and presence tests, Get for indexing, and
// Contains for membership. Apply the same case folding to all three paths.
type filterFields struct{ traits.Mapper }

func (f filterFields) Find(key ref.Val) (ref.Val, bool) {
	if v, ok := f.Mapper.Find(key); ok || v != nil {
		return v, ok
	}
	if s, ok := key.(types.String); ok {
		return f.Mapper.Find(types.String(strings.ToLower(string(s))))
	}
	return nil, false
}

func (f filterFields) Get(key ref.Val) ref.Val {
	if v, ok := f.Find(key); ok || v != nil {
		return v
	}
	return f.Mapper.Get(key)
}

func (f filterFields) Contains(key ref.Val) ref.Val {
	if v, ok := f.Find(key); ok {
		return types.True
	} else if v != nil {
		return v
	}
	return types.False
}

type filterField struct {
	index       int
	name, lower string
}

// Only decoded message types reach this cache. Values are immutable.
var filterFieldCache sync.Map // reflect.Type -> []filterField

func filterFieldsFor(t reflect.Type) []filterField {
	if entry, ok := filterFieldCache.Load(t); ok {
		return entry.([]filterField)
	}
	fields := make([]filterField, 0, t.NumField())
	for i := range t.NumField() {
		field := t.Field(i)
		if !field.IsExported() || field.Name == "Info" || field.Name == "Repeating1" || field.Name == "Repeating2" {
			continue
		}
		fields = append(fields, filterField{i, field.Name, strings.ToLower(field.Name)})
	}
	filterFieldCache.Store(t, fields)
	return fields
}

// structToFilterMap converts a decoded PGN struct to a map[string]any for CEL evaluation.
// Both the original Go field name and a lowercase version are included as keys.
// The embedded Info field is skipped. Nil pointers are skipped. Numeric types are
// converted to int64 or float64 for CEL compatibility.
func structToFilterMap(v any) map[string]any {
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct {
		return nil
	}

	fields := filterFieldsFor(rv.Type())
	m := make(map[string]any, len(fields)*2)
	for _, field := range fields {
		fv := rv.Field(field.index)
		// Dereference pointers; skip nil.
		if fv.Kind() == reflect.Pointer {
			if fv.IsNil() {
				continue
			}
			fv = fv.Elem()
		}

		val := convertNumeric(fv)

		m[field.name] = val
		m[field.lower] = val
	}

	return m
}

// convertNumeric converts numeric reflect.Values to int64 or float64 for CEL.
func convertNumeric(v reflect.Value) any {
	switch v.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return int64(v.Uint())
	case reflect.Float32, reflect.Float64:
		return v.Float()
	default:
		return v.Interface()
	}
}
