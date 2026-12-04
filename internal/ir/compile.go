package ir

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

type QueryMode uint8

const (
	ModeQuery QueryMode = iota
	ModeCommand
	ModeInsert
)

type CompilerConfig struct {
	MaxASTDepth, MaxParams, MaxParamBytes int
	CallerSettings                        []Setting
}

type Compiler struct{ config CompilerConfig }

func NewCompiler(config CompilerConfig) *Compiler {
	config.CallerSettings = slices.Clone(config.CallerSettings)
	return &Compiler{config: config}
}

type CompiledQuery struct {
	Mode                            QueryMode
	Statement, Body                 string
	Params                          map[string]any
	ParamTypes                      map[string]chtype.TypeDesc
	HTTPParams                      map[string]string // Unprefixed names and ClickHouse escaped text.
	ForcedSettings, DefaultSettings map[string]any
	Metadata                        QueryMetadata
}

type QueryMetadata struct {
	RootSourceName, TableName string
	JoinCount                 int
	WithTotals                bool
	Joins                     []JoinMetadata
	Projections               []ProjectionMetadata
}

type JoinMetadata struct {
	SourceID                 uint64
	SourceAlias, MatchMarker string
}

type ProjectionMetadata struct {
	Key, Alias string
	Column     *ColumnRef
	Type       chtype.TypeDesc
}

// ParamCollector owns the parameter namespace for one statement.
type ParamCollector struct {
	params             map[string]any
	types              map[string]chtype.TypeDesc
	http               map[string]string
	bytes, next        int
	maxCount, maxBytes int
}

func (p *ParamCollector) add(name string, typ chtype.TypeDesc, value any, wire string) error {
	if _, exists := p.params[name]; exists {
		return fmt.Errorf("duplicate query parameter %q", name)
	}
	if len(p.params) >= p.maxCount {
		return fmt.Errorf("parameter count exceeds %d", p.maxCount)
	}
	if len(wire) > p.maxBytes-p.bytes {
		return fmt.Errorf("serialized parameter bytes exceed %d", p.maxBytes)
	}
	p.params[name], p.types[name], p.http[name] = value, typ, wire
	p.bytes += len(wire)
	return nil
}

type renderer struct {
	ParamCollector
	err                    error
	depth, maxDepth        int
	forced, defaults       map[string]any
	settings               []Setting
	persisted, unqualified bool
	authoredSQL            bool
	scope                  *sourceScope
	nextCTE, nextSub       int
	metadata               QueryMetadata
	relations              map[TableRef]bool
}

func (c Compiler) renderer() *renderer {
	cfg := c.config
	if cfg.MaxASTDepth <= 0 {
		cfg.MaxASTDepth = 128
	}
	if cfg.MaxParams <= 0 {
		cfg.MaxParams = 10000
	}
	if cfg.MaxParamBytes <= 0 {
		cfg.MaxParamBytes = 16 << 20
	}
	return &renderer{
		ParamCollector: ParamCollector{
			params: make(map[string]any), types: make(map[string]chtype.TypeDesc), http: make(map[string]string),
			maxCount: cfg.MaxParams, maxBytes: cfg.MaxParamBytes,
		},
		maxDepth: cfg.MaxASTDepth,
		settings: cfg.CallerSettings[:len(cfg.CallerSettings):len(cfg.CallerSettings)],
		forced:   make(map[string]any), defaults: make(map[string]any),
	}
}

func (r *renderer) fail(format string, args ...any) string {
	if r.err == nil {
		r.err = fmt.Errorf("ir: "+format, args...)
	}
	return ""
}

func (r *renderer) check(err error) {
	if r.err == nil && err != nil {
		r.err = err
	}
}

func (r *renderer) enter() bool {
	if r.err != nil {
		return false
	}
	if r.depth >= r.maxDepth {
		r.fail("AST depth exceeds %d", r.maxDepth)
		return false
	}
	r.depth++
	return true
}

func (r *renderer) writeParam(w sqlWriter, typ chtype.TypeDesc, value any) {
	if !r.canBind() {
		return
	}
	var err error
	if typ.Kind() == chtype.Invalid {
		typ, err = InferType(value)
		if err != nil {
			r.check(err)
			return
		}
	}
	typ, err = chtype.RebindParameterType(typ, value)
	if err != nil {
		r.check(err)
		return
	}
	r.writeReboundParam(w, typ, value)
}

func (r *renderer) canBind() bool {
	if r.persisted {
		r.fail("bound parameters are forbidden in persisted DDL")
	}
	return r.err == nil
}

var smallParameterNames = [...]string{
	"", "orm_param1", "orm_param2", "orm_param3", "orm_param4",
	"orm_param5", "orm_param6", "orm_param7", "orm_param8",
}

func (r *renderer) writeReboundParam(w sqlWriter, typ chtype.TypeDesc, value any) {
	if !r.canBind() {
		return
	}
	wire, err := chtype.FormatHTTPParam(typ, paramValue(value))
	if err != nil {
		r.check(err)
		return
	}
	r.next++
	var name string
	if r.next < len(smallParameterNames) {
		name = smallParameterNames[r.next]
	} else {
		name = "orm_param" + strconv.Itoa(r.next)
	}
	r.check(r.add(name, typ, value, wire))
	// Keep authored placeholders distinguishable until the final lexical check.
	w.write("{\x00", name, ":", typ.String(), "}")
}

func (r *renderer) force(key string, value any) {
	if old, ok := r.forced[key]; ok && !settingEqual(key, old, value) {
		r.fail("conflicting forced setting %s", key)
	}
	r.forced[key] = value
}

func settingEqual(key string, a, b any) bool {
	left, err1 := comparableSettingValue(key, a)
	right, err2 := comparableSettingValue(key, b)
	return err1 == nil && err2 == nil && left == right
}

func comparableSettingValue(key string, value any) (string, error) {
	// Runtime settings arrive as text, including ClickHouse's boolean spellings.
	if v := reflect.ValueOf(value); key == "join_use_nulls" && v.Kind() == reflect.String {
		switch s := v.String(); {
		case s == "1", strings.EqualFold(s, "true"):
			return "1", nil
		case s == "0", strings.EqualFold(s, "false"):
			return "0", nil
		}
	}
	return settingValue(value)
}

func (r *renderer) checkSettings() {
	for _, s := range r.settings {
		r.check(sqllex.ValidateIdentifierRole(s.Key, "setting"))
		if forced, ok := r.forced[s.Key]; ok {
			value, ok := s.Expr.(Literal)
			if s.Expr == nil && settingEqual(s.Key, s.Value, forced) ||
				ok && !value.IsNull && settingEqual(s.Key, value.Value, forced) {
				continue
			}
			r.fail("setting %s conflicts with forced value %v", s.Key, forced)
		}
	}
}

func (r *renderer) result(mode QueryMode, stmt, body string) (CompiledQuery, error) {
	r.checkSettings()
	if r.err != nil {
		return CompiledQuery{}, r.err
	}
	stmt, err := sqllex.ValidateCompiledStatement(stmt)
	if err != nil {
		return CompiledQuery{}, err
	}
	if err := r.validateParameterTokens(stmt); err != nil {
		return CompiledQuery{}, err
	}
	return CompiledQuery{
		Mode: mode, Statement: strings.ReplaceAll(stmt, "\x00", ""), Body: body,
		Params: r.params, ParamTypes: r.types, HTTPParams: r.http,
		ForcedSettings: r.forced, DefaultSettings: r.defaults, Metadata: r.metadata,
	}, nil
}

func (c Compiler) CompileSelect(plan *SelectPlan) (CompiledQuery, error) {
	r := c.renderer()
	stmt := r.selectSQL(plan, true)
	return r.result(ModeQuery, stmt, "")
}

// CompileCount counts the rows produced by the complete plan.
func (c Compiler) CompileCount(plan *SelectPlan) (CompiledQuery, error) {
	r := c.renderer()
	w := borrowSQL()
	defer w.release()
	w.WriteString("SELECT count() AS `__orm_count` FROM ")
	r.writeSubquery(w, plan)
	w.WriteString(" AS `__ck_inner`")
	return r.result(ModeQuery, w.String(), "")
}

// CompileInsert dispatches a sealed insert plan to its wire format.
func (c Compiler) CompileInsert(plan InsertPlan) (CompiledQuery, error) {
	switch p := plan.(type) {
	case InsertValuesPlan:
		return c.CompileInsertValues(&p)
	case *InsertValuesPlan:
		return c.CompileInsertValues(p)
	case InsertJSONEachRowPlan:
		return c.CompileInsertJSONEachRow(&p)
	case *InsertJSONEachRowPlan:
		return c.CompileInsertJSONEachRow(p)
	case InsertFromSelectPlan:
		return c.CompileInsertFromSelect(&p)
	case *InsertFromSelectPlan:
		return c.CompileInsertFromSelect(p)
	default:
		return CompiledQuery{}, fmt.Errorf("ir: missing or invalid insert plan")
	}
}

type RawParam struct {
	Type  chtype.TypeDesc
	Value any
}

// CompileRaw accepts developer-authored SQL or a composable RawFragment.
// Manual parameters use unprefixed names. RawParam supplies the type used in
// the authored SQL. Supply UTC types for instant values in manual parameters.
func (c Compiler) CompileRaw(statement any, params ...map[string]any) (CompiledQuery, error) {
	r := c.renderer()
	for _, values := range params {
		for _, key := range slices.Sorted(maps.Keys(values)) {
			if strings.HasPrefix(strings.ToLower(key), "orm_param") {
				r.fail("reserved query parameter %q", key)
			}
			r.check(sqllex.ValidateQueryParamKey(key))
			if r.err != nil {
				return CompiledQuery{}, r.err
			}
			value := values[key]
			var typ chtype.TypeDesc
			if typed, ok := value.(RawParam); ok {
				typ, value = typed.Type, typed.Value
			}
			var wire string
			var err error
			if typ.Kind() == chtype.Invalid {
				if value == nil {
					typ = chtype.MustParse("Nullable(String)")
				} else {
					typ, err = InferType(value)
				}
			}
			if err == nil {
				wire, err = chtype.FormatHTTPParam(typ, paramValue(value))
			}
			if err != nil {
				return CompiledQuery{}, fmt.Errorf("ir: parameter %s: %w", key, err)
			}
			r.check(r.add(key, typ, value, wire))
		}
	}
	var stmt string
	switch raw := statement.(type) {
	case string:
		stmt = r.rawText(raw)
	case RawFragment, *RawFragment:
		stmt = r.required(raw.(ExprNode))
	default:
		r.fail("unsupported raw statement %T", statement)
	}
	mode := ModeQuery
	switch sqllex.ClassifyOperation(stmt) {
	case "INSERT":
		mode = ModeInsert
	case "UPDATE", "DELETE", "MERGE", "CALL", "CREATE", "ALTER", "DROP", "TRUNCATE":
		mode = ModeCommand
	default:
		switch strings.ToUpper(strings.Fields(sqllex.StripLeadingComments(stmt) + " QUERY")[0]) {
		case "SET", "OPTIMIZE", "SYSTEM", "RENAME", "ATTACH", "DETACH", "GRANT", "REVOKE":
			mode = ModeCommand
		}
	}
	return r.result(mode, stmt, "")
}

func (r *renderer) ident(name string) string {
	s, err := sqllex.QuoteIdentifier(name)
	r.check(err)
	return s
}

func (r *renderer) physical(name string) string {
	if err := validatePath(name); err != nil {
		r.check(err)
		return ""
	}
	return "`" + name + "`"
}

func validatePath(path string) error {
	for part := range strings.SplitSeq(path, ".") {
		if err := sqllex.ValidateIdentifier(part); err != nil {
			return err
		}
	}
	return nil
}

func (r *renderer) relation(ref TableRef) string {
	name := r.ident(ref.Name)
	if ref.Database != "" {
		name = r.ident(ref.Database) + "." + name
	}
	return name
}

func (r *renderer) typ(t chtype.TypeDesc) string {
	if t.Kind() == chtype.Invalid {
		return r.fail("missing ClickHouse type")
	}
	return t.String()
}

func (r *renderer) literal(t chtype.TypeDesc, value any) string {
	if r.err != nil {
		return ""
	}
	if t.Kind() == chtype.Invalid {
		var err error
		t, err = InferType(value)
		if err != nil {
			r.check(err)
			return ""
		}
	}
	s, err := chtype.FormatSQLLiteral(t, value)
	r.check(err)
	return s
}

func exprType(n ExprNode) chtype.TypeDesc {
	if a, ok := nodeValue(n).(Alias); ok {
		n = a.Expr
	}
	switch e := nodeValue(n).(type) {
	case ColumnRef:
		return e.Type
	case Param:
		return e.Type
	case Literal:
		return e.Type
	case Cast:
		return e.TargetType
	case JSONHintCast:
		return e.TargetType
	case JSONDynamicCast:
		return e.TargetType
	}
	return chtype.TypeDesc{}
}

func nodeValue(n ExprNode) ExprNode {
	v := reflect.ValueOf(n)
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil
		}
		node, _ := v.Elem().Interface().(ExprNode)
		return node
	}
	return n
}
