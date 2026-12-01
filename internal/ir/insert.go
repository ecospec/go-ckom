package ir

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

type insertTarget struct {
	ref     TableRef
	columns []ColumnDef
	byName  map[string]int
}

func (r *renderer) insertTarget(table *TableDef, database, name string) insertTarget {
	t := insertTarget{ref: TableRef{Database: database, Name: name}}
	if table != nil {
		if table.Alias != "" {
			r.fail("insert target cannot be aliased")
		}
		t.ref = tableRef(table)
		if (database != "" && database != t.ref.Database) || (name != "" && name != t.ref.Name) {
			r.fail("insert target conflicts with table definition")
		}
		t.columns, t.byName = table.Columns, make(map[string]int)
		for i, c := range t.columns {
			r.physical(c.Name)
			for _, key := range []string{c.Name, c.Key} {
				if key != "" {
					if pos, ok := t.byName[key]; ok && i != pos {
						r.fail("ambiguous column key %q", key)
					}
					t.byName[key] = i
				}
			}
		}
	}
	r.metadata.TableName = t.ref.Name
	return t
}

func (r *renderer) targetColumn(t insertTarget, key string) ColumnDef {
	if t.byName == nil {
		return ColumnDef{Name: key}
	}
	pos, found := t.byName[key]
	if !found {
		r.fail("unknown insert column %q", key)
		return ColumnDef{Name: key}
	}
	c := t.columns[pos]
	if c.generated() {
		r.fail("cannot insert into generated column %q", key)
	}
	return c
}

func (r *renderer) insertHeader(t insertTarget, columns []string) string {
	sql := "INSERT INTO " + r.relation(t.ref)
	if len(columns) != 0 {
		quoted := make([]string, 0, len(columns))
		seen := make(map[string]bool)
		for _, name := range columns {
			if seen[name] {
				return r.fail("duplicate insert column %q", name)
			}
			seen[name] = true
			quoted = append(quoted, r.physical(name))
		}
		return sql + " (" + joinComma(quoted) + ")"
	}
	return sql
}

func nestedFields(c ColumnDef) []ColumnDef {
	if len(c.Nested) != 0 {
		return c.Nested
	}
	fields := c.Type.NestedFields()
	out := make([]ColumnDef, 0, len(fields))
	for _, f := range fields {
		out = append(out, ColumnDef{Name: f.Name, Type: f.Type})
	}
	return out
}

func arrayOf(d chtype.TypeDesc) (chtype.TypeDesc, error) {
	return chtype.Parse("Array(" + d.String() + ")")
}

func (r *renderer) fanOut(value any, fields []ColumnDef) [][]any {
	items := reflect.ValueOf(value)
	if items.Kind() != reflect.Array && items.Kind() != reflect.Slice {
		r.fail("Nested value requires a slice of records")
		return nil
	}
	out := make([][]any, len(fields))
	for i := range out {
		out[i] = make([]any, 0, items.Len())
	}
	for i := range items.Len() {
		item, _, err := unwrap(items.Index(i).Interface())
		if err != nil {
			r.check(err)
			return nil
		}
		v := reflect.ValueOf(item)
		if v.Kind() != reflect.Map || v.Type().Key().Kind() != reflect.String {
			r.fail("Nested item %d requires a string-keyed record", i)
			return nil
		}
		for pos, f := range fields {
			get := func(key string) reflect.Value {
				return v.MapIndex(reflect.ValueOf(key).Convert(v.Type().Key()))
			}
			field := get(f.Name)
			if f.Key != "" && f.Key != f.Name {
				logical := get(f.Key)
				if logical.IsValid() {
					if field.IsValid() {
						r.fail("duplicate logical and physical names for Nested field %q", f.Name)
						return nil
					}
					field = logical
				}
			}
			if !field.IsValid() {
				r.fail("Nested item %d is missing field %q", i, f.Name)
				return nil
			}
			out[pos] = append(out[pos], field.Interface())
		}
	}
	return out
}

func (c Compiler) CompileInsertValues(plan *InsertValuesPlan) (CompiledQuery, error) {
	r := c.renderer()
	if plan == nil || len(plan.Rows) == 0 {
		r.fail("VALUES requires at least one row")
		return r.result(ModeInsert, "", "")
	}
	target := r.insertTarget(plan.Table, plan.Database, plan.TableName)
	var columns []ColumnDef
	if len(plan.Columns) == 0 {
		for _, col := range target.columns {
			if !col.generated() {
				columns = append(columns, col)
			}
		}
	} else {
		for _, key := range plan.Columns {
			columns = append(columns, r.targetColumn(target, key))
		}
	}
	if len(columns) == 0 && target.byName != nil {
		r.fail("VALUES requires writable columns")
	}
	fields := make([][]ColumnDef, len(columns))
	var names []string
	seen := make(map[string]bool)
	for i, col := range columns {
		seen[col.Name] = true
		fields[i] = nestedFields(col)
		if len(fields[i]) == 0 {
			names = append(names, col.Name)
		}
		for _, f := range fields[i] {
			names = append(names, col.Name+"."+f.Name)
		}
	}
	for _, col := range target.columns {
		if col.RequiredOnInsert && !col.generated() && !seen[col.Name] {
			r.fail("missing required insert column %q", col.Name)
		}
	}
	stmt := r.insertHeader(target, names) + " FORMAT Values"
	var body strings.Builder
	width := len(columns)
	if width == 0 {
		width = len(plan.Rows[0])
	}
	for rowIndex, row := range plan.Rows {
		if r.err != nil {
			break
		}
		if len(row) == 0 || len(row) != width {
			r.fail("VALUES row %d has %d cells, want %d", rowIndex, len(row), width)
			break
		}
		var items []string
		for i, cell := range row {
			var col ColumnDef
			var nested []ColumnDef
			if len(columns) != 0 {
				col, nested = columns[i], fields[i]
			}
			items = append(items, r.insertCell(cell, col, nested)...)
		}
		if rowIndex > 0 {
			body.WriteString(", ")
		}
		body.WriteString("(" + joinComma(items) + ")")
	}
	r.force("input_format_values_interpret_expressions", 0)
	r.force("input_format_values_deduce_templates_of_expressions", 0)
	return r.result(ModeInsert, stmt, body.String())
}

func (r *renderer) insertCell(cell InsertCell, col ColumnDef, fields []ColumnDef) []string {
	if cell.State > CellValue || cell.State != CellValue && cell.Value != nil {
		return []string{r.fail("invalid insert cell state")}
	}
	value, omitted, err := unwrap(cell.Value)
	if err != nil {
		r.check(err)
		return nil
	}
	if cell.State == CellDefault || omitted {
		if col.RequiredOnInsert {
			r.fail("column %q is required on insert", col.Name)
		}
		out := make([]string, max(1, len(fields)))
		for i := range out {
			out[i] = "DEFAULT"
		}
		return out
	}
	if len(fields) == 0 {
		return []string{r.valuesLiteral(col.Type, value)}
	}
	if value == nil {
		return []string{r.fail("Nested column %q does not accept NULL", col.Name)}
	}
	values := r.fanOut(value, fields)
	out := make([]string, 0, len(values))
	for i, values := range values {
		typ, err := arrayOf(fields[i].Type)
		r.check(err)
		out = append(out, r.valuesLiteral(typ, values))
	}
	return out
}

func (r *renderer) valuesLiteral(d chtype.TypeDesc, value any) string {
	if !r.enter() {
		return ""
	}
	defer func() { r.depth-- }()
	if _, ok := value.(ExprNode); ok {
		return r.fail("VALUES cells require data values")
	}
	value, omitted, err := unwrap(value)
	if err != nil || omitted {
		r.check(err)
		return r.fail("invalid nested VALUES value")
	}
	if value == nil {
		if d.Kind() != chtype.Invalid && !chtype.IsNullable(d) {
			return r.fail("%s does not accept NULL", d)
		}
		return "NULL"
	}
	base := chtype.UnwrapValueType(d)
	switch base.Kind() {
	case chtype.DateTime, chtype.DateTime64:
		ticks, instant, err := instantTicks(base, value)
		r.check(err)
		if instant {
			return strconv.FormatInt(ticks, 10)
		}
		v := reflect.ValueOf(value)
		switch v.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return sqllex.QuoteSQLString(strconv.FormatInt(v.Int(), 10))
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			return sqllex.QuoteSQLString(strconv.FormatUint(v.Uint(), 10))
		}
	case chtype.JSON, chtype.Object:
		if _, ok := value.(cktype.JSONDoc); !ok {
			data, err := jsonv2.Marshal(value, jsonv2.Deterministic(true))
			if err != nil {
				r.check(err)
				return ""
			}
			value, err = cktype.ParseJSONDoc(data)
			r.check(err)
		}
	case chtype.Array, chtype.Tuple:
		v := reflect.ValueOf(value)
		f := base.TupleFields()
		if v.Kind() != reflect.Array && v.Kind() != reflect.Slice || base.Kind() == chtype.Tuple && v.Len() != len(f) {
			return r.fail("invalid %s value", base.Kind())
		}
		parts := make([]string, 0, v.Len())
		for i := range v.Len() {
			child := base.Elem()
			if base.Kind() == chtype.Tuple {
				child = f[i].Type
			}
			parts = append(parts, r.valuesLiteral(child, v.Index(i).Interface()))
		}
		if base.Kind() == chtype.Tuple {
			return "(" + joinComma(parts) + ")"
		}
		return "[" + joinComma(parts) + "]"
	case chtype.Dynamic, chtype.Variant, chtype.Invalid:
		if tagged, ok := value.(interface {
			Type() string
			Value() any
			IsNull() bool
		}); ok {
			switch value.(type) {
			case cktype.Dynamic, cktype.Variant:
				if tagged.IsNull() {
					return "NULL"
				}
				typ, err := chtype.Parse(tagged.Type())
				r.check(err)
				if base.Kind() == chtype.Variant && !slices.ContainsFunc(base.Variants(), typ.Equal) {
					return r.fail("tag %s is not a member of %s", typ, base)
				}
				payload := tagged.Value()
				if raw, ok := payload.(jsontext.Value); ok {
					decoder := json.NewDecoder(strings.NewReader(string(raw)))
					decoder.UseNumber()
					if err := decoder.Decode(&payload); err != nil {
						r.check(err)
						return ""
					}
				}
				return r.valuesLiteral(typ, payload)
			}
		}
		if base.Kind() == chtype.Dynamic || base.Kind() == chtype.Variant {
			inferred, err := InferType(value)
			r.check(err)
			return r.valuesLiteral(inferred, value)
		}
	}
	return r.literal(d, paramValue(value))
}

func instantTicks(d chtype.TypeDesc, value any) (int64, bool, error) {
	var instant time.Time
	switch v := value.(type) {
	case time.Time:
		instant = v
	case cktype.DateTime64:
		instant = v.Time()
	default:
		return 0, false, nil
	}
	q, err := cktype.NewDateTime64(instant, d.Precision())
	if err != nil {
		return 0, true, err
	}
	ticks := q.Ticks()
	if instant.Unix() < 0 && instant.Nanosecond()%int(pow10(9-d.Precision())) != 0 {
		ticks++ // Values and JSONEachRow drop excess fractional ticks toward zero.
	}
	return ticks, true, nil
}

func pow10(n uint8) int64 {
	v := int64(1)
	for range n {
		v *= 10
	}
	return v
}

func (c Compiler) CompileInsertJSONEachRow(plan *InsertJSONEachRowPlan) (CompiledQuery, error) {
	r := c.renderer()
	if plan == nil || len(plan.Rows) == 0 {
		r.fail("JSONEachRow requires at least one row")
		return r.result(ModeInsert, "", "")
	}
	target := r.insertTarget(plan.Table, plan.Database, plan.TableName)
	if plan.Table == nil {
		r.defaults["date_time_input_format"] = "best_effort"
	}
	stmt := r.insertHeader(target, nil) + " FORMAT JSONEachRow"
	var body strings.Builder
	for _, row := range plan.Rows {
		if r.err != nil {
			break
		}
		value := r.jsonRow(target, row)
		data, err := jsonv2.Marshal(value, jsonv2.Deterministic(true))
		r.check(err)
		body.Write(data)
		body.WriteByte('\n')
	}
	return r.result(ModeInsert, stmt, body.String())
}

func (r *renderer) jsonRow(target insertTarget, row map[string]any) map[string]any {
	if row == nil {
		r.fail("JSONEachRow requires a non-nil record")
	}
	out := make(map[string]any, len(row))
	seen := make(map[string]bool)
	for _, key := range slices.Sorted(maps.Keys(row)) {
		col := ColumnDef{Name: key}
		if _, ok := target.byName[key]; ok {
			col = r.targetColumn(target, key)
		} else if parent, child, dotted := strings.Cut(key, "."); dotted {
			if _, ok := target.byName[parent]; ok {
				p := r.targetColumn(target, parent)
				for _, f := range nestedFields(p) {
					if f.Name == child {
						col.Name = p.Name + "." + child
						var err error
						col.Type, err = arrayOf(f.Type)
						r.check(err)
						break
					}
				}
			}
		}
		if seen[col.Name] {
			r.fail("duplicate logical and physical names for column %q", col.Name)
		}
		seen[col.Name] = true
		value, omitted, err := unwrap(row[key])
		r.check(err)
		if omitted {
			continue
		}
		fields := nestedFields(col)
		if len(fields) == 0 {
			r.jsonField(out, col.Name, col.Type, value)
			continue
		}
		for i, values := range r.fanOut(value, fields) {
			typ, err := arrayOf(fields[i].Type)
			r.check(err)
			r.jsonField(out, col.Name+"."+fields[i].Name, typ, values)
		}
	}
	return out
}

func (r *renderer) jsonField(out map[string]any, name string, typ chtype.TypeDesc, value any) {
	if _, exists := out[name]; exists {
		r.fail("duplicate JSONEachRow field %q", name)
	}
	out[name] = r.jsonValue(typ, value)
}

func (r *renderer) jsonValue(typ chtype.TypeDesc, value any) any {
	if !r.enter() {
		return nil
	}
	defer func() { r.depth-- }()
	value, omitted, err := unwrap(value)
	r.check(err)
	if omitted {
		r.fail("cannot omit an array or tuple item")
	}
	if value == nil {
		if typ.Kind() != chtype.Invalid && !chtype.IsNullable(typ) {
			r.fail("%s does not accept NULL", typ)
		}
		return nil
	}
	typ = chtype.UnwrapValueType(typ)
	switch typ.Kind() {
	case chtype.DateTime, chtype.DateTime64:
		if ticks, ok, err := instantTicks(typ, value); ok {
			r.check(err)
			return ticks
		}
	case chtype.Array, chtype.Tuple:
		v := reflect.ValueOf(value)
		fields := typ.TupleFields()
		if v.Kind() != reflect.Array && v.Kind() != reflect.Slice || typ.Kind() == chtype.Tuple && len(fields) != v.Len() {
			r.fail("invalid JSONEachRow %s value", typ.Kind())
			return nil
		}
		out := make([]any, v.Len())
		for i := range out {
			elem := typ.Elem()
			if typ.Kind() == chtype.Tuple {
				elem = fields[i].Type
			}
			out[i] = r.jsonValue(elem, v.Index(i).Interface())
		}
		return out
	case chtype.Map:
		v := reflect.ValueOf(value)
		if v.Kind() == reflect.Map && v.Type().Key().Kind() == reflect.String {
			out := make(map[string]any, v.Len())
			for key, item := range v.Seq2() {
				out[key.String()] = r.jsonValue(typ.Value(), item.Interface())
			}
			return out
		}
	}
	return value
}

func (c Compiler) CompileInsertFromSelect(plan *InsertFromSelectPlan) (CompiledQuery, error) {
	r := c.renderer()
	if plan == nil || plan.Select == nil {
		r.fail("INSERT SELECT requires a SELECT plan")
		return r.result(ModeInsert, "", "")
	}
	target := r.insertTarget(plan.Table, plan.Database, plan.TableName)
	projections := effectiveProjections(plan.Select)
	if len(projections) == 0 && (target.byName != nil || len(plan.TargetColumns) != 0 || len(plan.TargetMap) != 0) {
		r.fail("mapped INSERT SELECT requires known projections")
	}
	if len(plan.TargetColumns) != 0 && len(plan.TargetColumns) != len(projections) {
		r.fail("INSERT SELECT projection count does not match target columns")
	}
	var names, inner []string
	fanOut := false
	seen := make(map[string]bool)
	usedMap := make(map[string]bool)
	for i, p := range projections {
		key, alias := projectionName(p)
		name := key
		if mapped, ok := plan.TargetMap[key]; ok {
			name, usedMap[key] = mapped, true
		}
		if len(plan.TargetColumns) == len(projections) {
			if usedMap[key] && name != plan.TargetColumns[i] {
				r.fail("conflicting INSERT SELECT mapping for %q", key)
			}
			name = plan.TargetColumns[i]
		}
		if target.byName == nil && len(plan.TargetColumns) == 0 && len(plan.TargetMap) == 0 {
			continue
		}
		col := r.targetColumn(target, name)
		seen[col.Name] = true
		fields := nestedFields(col)
		if len(fields) == 0 {
			names = append(names, col.Name)
			inner = append(inner, alias)
			continue
		}
		fanOut = true
		source, ok := directColumn(p.Expr)
		if !ok || source.Computed || source.Type.Kind() != chtype.Nested {
			r.fail("Nested insert column %q requires a direct Nested reference", name)
			continue
		}
		sourceFields := source.Type.NestedFields()
		for _, f := range fields {
			field := f.Name
			match := slices.IndexFunc(sourceFields, func(s chtype.Field) bool { return s.Name == field })
			if match < 0 && f.Key != "" {
				field = f.Key
				match = slices.IndexFunc(sourceFields, func(s chtype.Field) bool { return s.Name == field })
			}
			if match < 0 {
				r.fail("Nested source column %q is missing field %q", source.Name, f.Name)
			}
			names = append(names, col.Name+"."+f.Name)
			inner = append(inner, alias+"\x00"+field)
		}
	}
	if len(usedMap) != len(plan.TargetMap) {
		r.fail("INSERT SELECT target map contains an unknown projection")
	}
	for _, col := range target.columns {
		required := col.RequiredOnInsert || col.DefaultMode == DefaultNone && col.Role != ColumnEphemeral && len(nestedFields(col)) == 0
		if required && !col.generated() && !seen[col.Name] {
			r.fail("INSERT SELECT is missing required column %q", col.Name)
		}
	}
	stmt := r.insertHeader(target, names)
	selectSQL := r.selectSQL(plan.Select, false)
	if fanOut {
		const alias = "`__ck_inner`"
		for i, part := range inner {
			name, field, nested := strings.Cut(part, "\x00")
			inner[i] = alias + "." + r.physical(name)
			if nested {
				inner[i] += "." + r.ident(field)
			}
		}
		selectSQL = "SELECT " + joinComma(inner) + " FROM (" + selectSQL + ") AS " + alias
	}
	return r.result(ModeInsert, stmt+" "+selectSQL, "")
}
