package ir

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

// --- Databases & Views ---

type DatabaseDef struct {
	Name        string
	IfNotExists bool
	OnCluster   string
	Engine      EngineDef
	Comment     string
}

type AlterDatabasePlan struct {
	Name      string
	OnCluster string
	Settings  []Setting
}

type ViewDef struct {
	Database, Name string
	OrReplace      bool
	IfNotExists    bool
	OnCluster      string
	Select         *SelectPlan
	Comment        string
}

func (d DDLCompiler) CompileCreateDatabase(db DatabaseDef) (CompiledQuery, error) {
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	w.WriteString("CREATE DATABASE ")
	if db.IfNotExists {
		w.WriteString("IF NOT EXISTS ")
	}
	w.write(r.ident(db.Name), r.cluster(db.OnCluster, false))
	if !db.Engine.IsZero() {
		w.write(" ENGINE = ", r.engine(db.Engine))
	}
	if db.Comment != "" {
		w.write(" COMMENT ", sqllex.QuoteSQLString(db.Comment))
	}
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileDropDatabase(name string, options ...DropOptions) (CompiledQuery, error) {
	var opts DropOptions
	if len(options) != 0 {
		opts = options[0]
	}
	if opts.Temporary {
		return CompiledQuery{}, fmt.Errorf("ir: DROP DATABASE does not support TEMPORARY")
	}
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	w.WriteString("DROP DATABASE ")
	if opts.IfExists {
		w.WriteString("IF EXISTS ")
	}
	w.write(r.ident(name), r.cluster(opts.OnCluster, false))
	if opts.Sync {
		w.WriteString(" SYNC")
	}
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileAlterDatabase(plan AlterDatabasePlan) (CompiledQuery, error) {
	r := d.renderer()
	if len(plan.Settings) == 0 {
		r.fail("ALTER DATABASE requires at least one setting")
		return r.result(ModeCommand, "", "")
	}
	w := borrowSQL()
	defer w.release()
	w.write("ALTER DATABASE ", r.ident(plan.Name), r.cluster(plan.OnCluster, false))
	r.writeSettings(w, " MODIFY SETTING ", plan.Settings)
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileCreateView(view ViewDef) (CompiledQuery, error) {
	r := d.renderer()
	if view.OrReplace && view.IfNotExists {
		r.fail("CREATE OR REPLACE VIEW cannot combine with IF NOT EXISTS")
		return r.result(ModeCommand, "", "")
	}
	if view.Select == nil {
		r.fail("CREATE VIEW requires a SELECT plan")
		return r.result(ModeCommand, "", "")
	}
	w := borrowSQL()
	defer w.release()
	if view.OrReplace {
		w.WriteString("CREATE OR REPLACE VIEW ")
	} else {
		w.WriteString("CREATE VIEW ")
	}
	if view.IfNotExists {
		w.WriteString("IF NOT EXISTS ")
	}
	ref := TableRef{Database: view.Database, Name: view.Name}
	w.write(r.relation(ref), r.cluster(view.OnCluster, false), "\nAS ", r.selectSQL(view.Select, false))
	if view.Comment != "" {
		w.write("\nCOMMENT ", sqllex.QuoteSQLString(view.Comment))
	}
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileDropView(view TableRef, options ...DropOptions) (CompiledQuery, error) {
	var opts DropOptions
	if len(options) != 0 {
		opts = options[0]
	}
	if opts.Temporary {
		return CompiledQuery{}, fmt.Errorf("ir: DROP VIEW does not support TEMPORARY")
	}
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	w.WriteString("DROP VIEW ")
	if opts.IfExists {
		w.WriteString("IF EXISTS ")
	}
	w.write(r.relation(view), r.cluster(opts.OnCluster, false))
	if opts.Sync {
		w.WriteString(" SYNC")
	}
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileRefreshView(view TableRef) (CompiledQuery, error) {
	r := d.renderer()
	return r.result(ModeCommand, "SYSTEM REFRESH VIEW "+r.relation(view), "")
}

// --- Dictionaries & Functions ---

type DictionaryAttribute struct {
	Name         string
	Type         chtype.TypeDesc
	Default      any
	HasDefault   bool
	Expression   ExprNode
	Hierarchical bool
	Injective    bool
	IsObjectID   bool
}

type DictionaryDef struct {
	Database, Name string
	OrReplace      bool
	IfNotExists    bool
	OnCluster      string
	Attributes     []DictionaryAttribute
	PrimaryKey     []string
	SourceName     string
	SourceArgs     []Setting
	LifetimeMin    uint64
	LifetimeMax    uint64
	LayoutName     string
	LayoutArgs     []Setting
	RangeMin       string
	RangeMax       string
	Settings       []Setting
	Comment        string
}

type FunctionDef struct {
	Name        string
	OrReplace   bool
	IfNotExists bool
	OnCluster   string
	Params      []string
	Body        ExprNode
}

func (d DDLCompiler) CompileCreateDictionary(dict DictionaryDef) (CompiledQuery, error) {
	r := d.renderer()
	if dict.OrReplace && dict.IfNotExists {
		r.fail("CREATE OR REPLACE DICTIONARY cannot combine with IF NOT EXISTS")
		return r.result(ModeCommand, "", "")
	}
	if len(dict.Attributes) == 0 || len(dict.PrimaryKey) == 0 || dict.SourceName == "" || dict.LayoutName == "" {
		r.fail("CREATE DICTIONARY requires attributes, primary key, source, and layout")
		return r.result(ModeCommand, "", "")
	}
	w := borrowSQL()
	defer w.release()
	if dict.OrReplace {
		w.WriteString("CREATE OR REPLACE DICTIONARY ")
	} else {
		w.WriteString("CREATE DICTIONARY ")
	}
	if dict.IfNotExists {
		w.WriteString("IF NOT EXISTS ")
	}
	w.write(r.relation(TableRef{Database: dict.Database, Name: dict.Name}), r.cluster(dict.OnCluster, false))
	w.WriteString(" (\n  ")
	for i, attr := range dict.Attributes {
		if i > 0 {
			w.WriteString(",\n  ")
		}
		w.write(r.ident(attr.Name), " ", r.typ(attr.Type))
		if attr.HasDefault {
			w.write(" DEFAULT ", r.literal(attr.Type, attr.Default))
		}
		if attr.Expression != nil {
			w.WriteString(" EXPRESSION ")
			r.writeRequired(w, attr.Expression)
		}
		if attr.Hierarchical {
			w.WriteString(" HIERARCHICAL")
		}
		if attr.Injective {
			w.WriteString(" INJECTIVE")
		}
		if attr.IsObjectID {
			w.WriteString(" IS_OBJECT_ID")
		}
	}
	w.WriteString("\n)\nPRIMARY KEY ")
	for i, k := range dict.PrimaryKey {
		w.separator(i)
		w.WriteString(r.ident(k))
	}
	r.check(sqllex.ValidateIdentifierRole(dict.SourceName, "dictionary source"))
	w.write("\nSOURCE(", strings.ToUpper(dict.SourceName), "(")
	for i, arg := range dict.SourceArgs {
		if i > 0 {
			w.WriteByte(' ')
		}
		r.writeKeySpaceValue(w, arg)
	}
	w.WriteString("))")
	w.write("\nLIFETIME(MIN ", strconv.FormatUint(dict.LifetimeMin, 10), " MAX ", strconv.FormatUint(dict.LifetimeMax, 10), ")")
	r.check(sqllex.ValidateIdentifierRole(dict.LayoutName, "dictionary layout"))
	w.write("\nLAYOUT(", strings.ToUpper(dict.LayoutName), "(")
	for i, arg := range dict.LayoutArgs {
		if i > 0 {
			w.WriteByte(' ')
		}
		r.writeKeySpaceValue(w, arg)
	}
	w.WriteString("))")
	if dict.RangeMin != "" || dict.RangeMax != "" {
		w.write("\nRANGE(MIN ", r.ident(dict.RangeMin), " MAX ", r.ident(dict.RangeMax), ")")
	}
	if len(dict.Settings) != 0 {
		r.writeSettings(w, "\nSETTINGS(", dict.Settings)
		w.WriteByte(')')
	}
	if dict.Comment != "" {
		w.write("\nCOMMENT ", sqllex.QuoteSQLString(dict.Comment))
	}
	return r.result(ModeCommand, w.String(), "")
}

func (r *renderer) writeKeySpaceValue(w sqlWriter, s Setting) {
	r.check(sqllex.ValidateIdentifierRole(s.Key, "setting"))
	w.write(s.Key, " ")
	if s.Expr != nil {
		r.writeRequired(w, s.Expr)
	} else {
		v, err := settingValue(s.Value)
		r.check(err)
		w.WriteString(v)
	}
}

func (d DDLCompiler) CompileDropDictionary(dict TableRef, options ...DropOptions) (CompiledQuery, error) {
	var opts DropOptions
	if len(options) != 0 {
		opts = options[0]
	}
	if opts.Temporary {
		return CompiledQuery{}, fmt.Errorf("ir: DROP DICTIONARY does not support TEMPORARY")
	}
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	w.WriteString("DROP DICTIONARY ")
	if opts.IfExists {
		w.WriteString("IF EXISTS ")
	}
	w.write(r.relation(dict), r.cluster(opts.OnCluster, false))
	if opts.Sync {
		w.WriteString(" SYNC")
	}
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileCreateFunction(fn FunctionDef) (CompiledQuery, error) {
	r := d.renderer()
	if fn.OrReplace && fn.IfNotExists {
		r.fail("CREATE OR REPLACE FUNCTION cannot combine with IF NOT EXISTS")
		return r.result(ModeCommand, "", "")
	}
	w := borrowSQL()
	defer w.release()
	if fn.OrReplace {
		w.WriteString("CREATE OR REPLACE FUNCTION ")
	} else {
		w.WriteString("CREATE FUNCTION ")
	}
	if fn.IfNotExists {
		w.WriteString("IF NOT EXISTS ")
	}
	w.write(r.ident(fn.Name), r.cluster(fn.OnCluster, false), " AS ")
	r.writeLambda(w, Lambda{Params: fn.Params, Body: fn.Body})
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileDropFunction(name string, options ...DropOptions) (CompiledQuery, error) {
	var opts DropOptions
	if len(options) != 0 {
		opts = options[0]
	}
	if opts.Temporary {
		return CompiledQuery{}, fmt.Errorf("ir: DROP FUNCTION does not support TEMPORARY")
	}
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	w.WriteString("DROP FUNCTION ")
	if opts.IfExists {
		w.WriteString("IF EXISTS ")
	}
	w.write(r.ident(name), r.cluster(opts.OnCluster, false))
	return r.result(ModeCommand, w.String(), "")
}

// --- ALTER TABLE ---

type AlterTableAction interface{ alterAction() }

type ColumnAssignment struct {
	Column string
	Expr   ExprNode
}

type AlterAddColumn struct {
	Column      ColumnDef
	IfNotExists bool
	After       string
	First       bool
}
type AlterDropColumn struct {
	Name     string
	IfExists bool
}
type AlterModifyColumn struct {
	Column   ColumnDef
	IfExists bool
	Remove   string
}
type AlterRenameColumn struct {
	From, To string
	IfExists bool
}
type AlterClearColumn struct {
	Name, InPartition string
	IfExists          bool
}
type AlterCommentColumn struct {
	Name, Comment string
	IfExists      bool
}
type AlterAddIndex struct {
	Index       IndexDef
	IfNotExists bool
	After       string
	First       bool
}
type AlterDropIndex struct {
	Name     string
	IfExists bool
}
type AlterMaterializeIndex struct {
	Name, InPartition string
	IfExists          bool
}
type AlterClearIndex struct {
	Name, InPartition string
	IfExists          bool
}
type AlterAddProjection struct {
	Projection  ProjectionDef
	IfNotExists bool
	After       string
	First       bool
}
type AlterDropProjection struct {
	Name     string
	IfExists bool
}
type AlterMaterializeProjection struct {
	Name, InPartition string
	IfExists          bool
}
type AlterClearProjection struct {
	Name, InPartition string
	IfExists          bool
}
type AlterAddConstraint struct {
	Constraint  ConstraintDef
	IfNotExists bool
}
type AlterDropConstraint struct {
	Name     string
	IfExists bool
}
type AlterAddStatistics struct {
	Columns     []string
	Types       []string
	IfNotExists bool
}
type AlterModifyStatistics struct {
	Columns []string
	Types   []string
}
type AlterDropStatistics struct {
	Columns  []string
	IfExists bool
}
type AlterMaterializeStatistics struct {
	Columns     []string
	InPartition string
	IfExists    bool
}
type AlterClearStatistics struct {
	Columns     []string
	InPartition string
	IfExists    bool
}
type AlterModifyTTL struct{ TTL []ExprNode }
type AlterRemoveTTL struct{}
type AlterMaterializeTTL struct{ InPartition string }
type AlterModifyOrderBy struct{ Exprs []ExprNode }
type AlterModifySampleBy struct{ Expr ExprNode }
type AlterRemoveSampleBy struct{}
type AlterModifySetting struct{ Settings []Setting }
type AlterResetSetting struct{ Keys []string }
type AlterModifyComment struct{ Comment string }
type AlterDeleteWhere struct {
	Where       ExprNode
	InPartition string
}
type AlterUpdateWhere struct {
	Assignments []ColumnAssignment
	Where       ExprNode
	InPartition string
}
type AlterDropPartition struct {
	Partition string
	Part      bool
}
type AlterDetachPartition struct {
	Partition string
	Part      bool
}
type AlterAttachPartition struct {
	Partition string
	Part      bool
}
type AlterReplacePartition struct {
	Partition string
	From      TableRef
}
type AlterMovePartition struct {
	Partition string
	Part      bool
	ToDisk    string
	ToVolume  string
	ToTable   *TableRef
}
type AlterFetchPartition struct {
	Partition string
	Part      bool
	FromPath  string
}
type AlterFreeze struct{ Partition, WithName string }
type AlterUnfreeze struct{ Partition, WithName string }
type AlterApplyDeletedMask struct{ InPartition string }
type AlterApplyPatches struct{ InPartition string }

func (AlterAddColumn) alterAction()             {}
func (AlterDropColumn) alterAction()            {}
func (AlterModifyColumn) alterAction()          {}
func (AlterRenameColumn) alterAction()          {}
func (AlterClearColumn) alterAction()           {}
func (AlterCommentColumn) alterAction()         {}
func (AlterAddIndex) alterAction()              {}
func (AlterDropIndex) alterAction()             {}
func (AlterMaterializeIndex) alterAction()      {}
func (AlterClearIndex) alterAction()            {}
func (AlterAddProjection) alterAction()         {}
func (AlterDropProjection) alterAction()        {}
func (AlterMaterializeProjection) alterAction() {}
func (AlterClearProjection) alterAction()       {}
func (AlterAddConstraint) alterAction()         {}
func (AlterDropConstraint) alterAction()        {}
func (AlterAddStatistics) alterAction()         {}
func (AlterModifyStatistics) alterAction()      {}
func (AlterDropStatistics) alterAction()        {}
func (AlterMaterializeStatistics) alterAction() {}
func (AlterClearStatistics) alterAction()       {}
func (AlterModifyTTL) alterAction()             {}
func (AlterRemoveTTL) alterAction()             {}
func (AlterMaterializeTTL) alterAction()        {}
func (AlterModifyOrderBy) alterAction()         {}
func (AlterModifySampleBy) alterAction()        {}
func (AlterRemoveSampleBy) alterAction()        {}
func (AlterModifySetting) alterAction()         {}
func (AlterResetSetting) alterAction()          {}
func (AlterModifyComment) alterAction()         {}
func (AlterDeleteWhere) alterAction()           {}
func (AlterUpdateWhere) alterAction()           {}
func (AlterDropPartition) alterAction()         {}
func (AlterDetachPartition) alterAction()       {}
func (AlterAttachPartition) alterAction()       {}
func (AlterReplacePartition) alterAction()      {}
func (AlterMovePartition) alterAction()         {}
func (AlterFetchPartition) alterAction()        {}
func (AlterFreeze) alterAction()                {}
func (AlterUnfreeze) alterAction()              {}
func (AlterApplyDeletedMask) alterAction()      {}
func (AlterApplyPatches) alterAction()          {}

type AlterTablePlan struct {
	Table     TableRef
	OnCluster string
	Actions   []AlterTableAction
}

func (d DDLCompiler) CompileAlterTable(plan AlterTablePlan) (CompiledQuery, error) {
	r := d.renderer()
	if len(plan.Actions) == 0 {
		r.fail("ALTER TABLE requires at least one action")
		return r.result(ModeCommand, "", "")
	}
	w := borrowSQL()
	defer w.release()
	w.write("ALTER TABLE ", r.relation(plan.Table), r.cluster(plan.OnCluster, false), " ")
	for i, action := range plan.Actions {
		w.separator(i)
		r.writeAlterAction(w, action)
	}
	return r.result(ModeCommand, w.String(), "")
}

func (r *renderer) writePosition(w sqlWriter, first bool, after string) {
	if first && after != "" {
		r.fail("ALTER action cannot combine FIRST and AFTER")
		return
	}
	if first {
		w.WriteString(" FIRST")
	} else if after != "" {
		w.write(" AFTER ", r.physical(after))
	}
}

func (r *renderer) writeInPartition(w sqlWriter, part string) {
	if part != "" {
		w.write(" IN PARTITION ", sqllex.QuoteSQLString(part))
	}
}

func (r *renderer) writeIdentList(w sqlWriter, names []string) {
	if len(names) == 0 {
		r.fail("expected non-empty identifier list")
		return
	}
	for i, name := range names {
		w.separator(i)
		w.WriteString(r.ident(name))
	}
}

func (r *renderer) writeAlterAction(w sqlWriter, action AlterTableAction) {
	switch a := action.(type) {
	case AlterAddColumn:
		w.WriteString("ADD COLUMN ")
		if a.IfNotExists {
			w.WriteString("IF NOT EXISTS ")
		}
		r.writeColumnDDL(w, a.Column)
		r.writePosition(w, a.First, a.After)
	case AlterDropColumn:
		w.WriteString("DROP COLUMN ")
		if a.IfExists {
			w.WriteString("IF EXISTS ")
		}
		w.WriteString(r.physical(a.Name))
	case AlterModifyColumn:
		w.WriteString("MODIFY COLUMN ")
		if a.IfExists {
			w.WriteString("IF EXISTS ")
		}
		if a.Remove != "" {
			switch strings.ToUpper(a.Remove) {
			case "DEFAULT", "MATERIALIZED", "ALIAS", "EPHEMERAL", "COMMENT", "CODEC", "TTL", "SETTINGS":
				w.write(r.physical(a.Column.Name), " REMOVE ", strings.ToUpper(a.Remove))
			default:
				r.fail("invalid MODIFY COLUMN REMOVE property %q", a.Remove)
			}
			return
		}
		r.writeColumnDDL(w, a.Column)
	case AlterRenameColumn:
		w.WriteString("RENAME COLUMN ")
		if a.IfExists {
			w.WriteString("IF EXISTS ")
		}
		w.write(r.physical(a.From), " TO ", r.physical(a.To))
	case AlterClearColumn:
		w.WriteString("CLEAR COLUMN ")
		if a.IfExists {
			w.WriteString("IF EXISTS ")
		}
		w.WriteString(r.physical(a.Name))
		r.writeInPartition(w, a.InPartition)
	case AlterCommentColumn:
		w.WriteString("COMMENT COLUMN ")
		if a.IfExists {
			w.WriteString("IF EXISTS ")
		}
		w.write(r.physical(a.Name), " ", sqllex.QuoteSQLString(a.Comment))
	case AlterAddIndex:
		if a.Index.Granularity == 0 {
			r.fail("index requires positive granularity")
			return
		}
		r.check(sqllex.ValidateIdentifierRole(a.Index.Type, "index type"))
		w.WriteString("ADD INDEX ")
		if a.IfNotExists {
			w.WriteString("IF NOT EXISTS ")
		}
		w.write(r.ident(a.Index.Name), " ")
		r.writeRequired(w, a.Index.Expr)
		w.write(" TYPE ", a.Index.Type)
		r.writeArguments(w, a.Index.Args)
		w.write(" GRANULARITY ", strconv.FormatUint(a.Index.Granularity, 10))
		r.writePosition(w, a.First, a.After)
	case AlterDropIndex:
		w.WriteString("DROP INDEX ")
		if a.IfExists {
			w.WriteString("IF EXISTS ")
		}
		w.WriteString(r.ident(a.Name))
	case AlterMaterializeIndex:
		w.WriteString("MATERIALIZE INDEX ")
		if a.IfExists {
			w.WriteString("IF EXISTS ")
		}
		w.WriteString(r.ident(a.Name))
		r.writeInPartition(w, a.InPartition)
	case AlterClearIndex:
		w.WriteString("CLEAR INDEX ")
		if a.IfExists {
			w.WriteString("IF EXISTS ")
		}
		w.WriteString(r.ident(a.Name))
		r.writeInPartition(w, a.InPartition)
	case AlterAddProjection:
		w.WriteString("ADD PROJECTION ")
		if a.IfNotExists {
			w.WriteString("IF NOT EXISTS ")
		}
		w.write(r.ident(a.Projection.Name), " ")
		r.writeSubquery(w, a.Projection.Select)
		r.writePosition(w, a.First, a.After)
	case AlterDropProjection:
		w.WriteString("DROP PROJECTION ")
		if a.IfExists {
			w.WriteString("IF EXISTS ")
		}
		w.WriteString(r.ident(a.Name))
	case AlterMaterializeProjection:
		w.WriteString("MATERIALIZE PROJECTION ")
		if a.IfExists {
			w.WriteString("IF EXISTS ")
		}
		w.WriteString(r.ident(a.Name))
		r.writeInPartition(w, a.InPartition)
	case AlterClearProjection:
		w.WriteString("CLEAR PROJECTION ")
		if a.IfExists {
			w.WriteString("IF EXISTS ")
		}
		w.WriteString(r.ident(a.Name))
		r.writeInPartition(w, a.InPartition)
	case AlterAddConstraint:
		w.WriteString("ADD CONSTRAINT ")
		if a.IfNotExists {
			w.WriteString("IF NOT EXISTS ")
		}
		var kind string
		switch a.Constraint.Kind {
		case ConstraintCheck:
			kind = " CHECK "
		case ConstraintAssume:
			kind = " ASSUME "
		default:
			r.fail("invalid constraint kind")
			return
		}
		w.write(r.ident(a.Constraint.Name), kind)
		r.writeRequired(w, a.Constraint.Expr)
	case AlterDropConstraint:
		w.WriteString("DROP CONSTRAINT ")
		if a.IfExists {
			w.WriteString("IF EXISTS ")
		}
		w.WriteString(r.ident(a.Name))
	case AlterAddStatistics:
		w.WriteString("ADD STATISTICS ")
		if a.IfNotExists {
			w.WriteString("IF NOT EXISTS ")
		}
		r.writeIdentList(w, a.Columns)
		w.WriteString(" TYPE ")
		r.writeStatisticsTypes(w, a.Types)
	case AlterModifyStatistics:
		w.WriteString("MODIFY STATISTICS ")
		r.writeIdentList(w, a.Columns)
		w.WriteString(" TYPE ")
		r.writeStatisticsTypes(w, a.Types)
	case AlterDropStatistics:
		w.WriteString("DROP STATISTICS ")
		if a.IfExists {
			w.WriteString("IF EXISTS ")
		}
		r.writeIdentList(w, a.Columns)
	case AlterMaterializeStatistics:
		w.WriteString("MATERIALIZE STATISTICS ")
		if a.IfExists {
			w.WriteString("IF EXISTS ")
		}
		r.writeIdentList(w, a.Columns)
		r.writeInPartition(w, a.InPartition)
	case AlterClearStatistics:
		w.WriteString("CLEAR STATISTICS ")
		if a.IfExists {
			w.WriteString("IF EXISTS ")
		}
		r.writeIdentList(w, a.Columns)
		r.writeInPartition(w, a.InPartition)
	case AlterModifyTTL:
		if len(a.TTL) == 0 {
			r.fail("MODIFY TTL requires expressions")
			return
		}
		w.WriteString("MODIFY TTL ")
		r.writeList(w, a.TTL)
	case AlterRemoveTTL:
		w.WriteString("REMOVE TTL")
	case AlterMaterializeTTL:
		w.WriteString("MATERIALIZE TTL")
		r.writeInPartition(w, a.InPartition)
	case AlterModifyOrderBy:
		w.WriteString("MODIFY ORDER BY ")
		if len(a.Exprs) == 0 {
			w.WriteString("tuple()")
		} else {
			if len(a.Exprs) > 1 {
				w.WriteByte('(')
			}
			r.writeList(w, a.Exprs)
			if len(a.Exprs) > 1 {
				w.WriteByte(')')
			}
		}
	case AlterModifySampleBy:
		w.WriteString("MODIFY SAMPLE BY ")
		r.writeRequired(w, a.Expr)
	case AlterRemoveSampleBy:
		w.WriteString("REMOVE SAMPLE BY")
	case AlterModifySetting:
		if len(a.Settings) == 0 {
			r.fail("MODIFY SETTING requires settings")
			return
		}
		r.writeSettings(w, "MODIFY SETTING ", a.Settings)
	case AlterResetSetting:
		if len(a.Keys) == 0 {
			r.fail("RESET SETTING requires setting names")
			return
		}
		w.WriteString("RESET SETTING ")
		for i, k := range a.Keys {
			w.separator(i)
			r.check(sqllex.ValidateIdentifierRole(k, "setting"))
			w.WriteString(k)
		}
	case AlterModifyComment:
		w.write("MODIFY COMMENT ", sqllex.QuoteSQLString(a.Comment))
	case AlterDeleteWhere:
		w.WriteString("DELETE")
		r.writeInPartition(w, a.InPartition)
		w.WriteString(" WHERE ")
		r.writeRequired(w, a.Where)
	case AlterUpdateWhere:
		if len(a.Assignments) == 0 {
			r.fail("UPDATE requires at least one assignment")
			return
		}
		w.WriteString("UPDATE ")
		r.writeAssignments(w, a.Assignments)
		r.writeInPartition(w, a.InPartition)
		w.WriteString(" WHERE ")
		r.writeRequired(w, a.Where)
	case AlterDropPartition:
		w.write("DROP ", partitionOrPart(a.Part), " ", sqllex.QuoteSQLString(a.Partition))
	case AlterDetachPartition:
		w.write("DETACH ", partitionOrPart(a.Part), " ", sqllex.QuoteSQLString(a.Partition))
	case AlterAttachPartition:
		w.write("ATTACH ", partitionOrPart(a.Part), " ", sqllex.QuoteSQLString(a.Partition))
	case AlterReplacePartition:
		w.write("REPLACE PARTITION ", sqllex.QuoteSQLString(a.Partition), " FROM ", r.relation(a.From))
	case AlterMovePartition:
		w.write("MOVE ", partitionOrPart(a.Part), " ", sqllex.QuoteSQLString(a.Partition))
		targets := 0
		for _, set := range []bool{a.ToDisk != "", a.ToVolume != "", a.ToTable != nil} {
			if set {
				targets++
			}
		}
		if targets != 1 {
			r.fail("MOVE PARTITION requires exactly one target (disk, volume, or table)")
			return
		}
		switch {
		case a.ToDisk != "":
			w.write(" TO DISK ", sqllex.QuoteSQLString(a.ToDisk))
		case a.ToVolume != "":
			w.write(" TO VOLUME ", sqllex.QuoteSQLString(a.ToVolume))
		case a.ToTable != nil:
			w.write(" TO TABLE ", r.relation(*a.ToTable))
		}
	case AlterFetchPartition:
		w.write("FETCH ", partitionOrPart(a.Part), " ", sqllex.QuoteSQLString(a.Partition), " FROM ", sqllex.QuoteSQLString(a.FromPath))
	case AlterFreeze:
		w.WriteString("FREEZE")
		if a.Partition != "" {
			w.write(" PARTITION ", sqllex.QuoteSQLString(a.Partition))
		}
		if a.WithName != "" {
			w.write(" WITH NAME ", sqllex.QuoteSQLString(a.WithName))
		}
	case AlterUnfreeze:
		w.WriteString("UNFREEZE")
		if a.Partition != "" {
			w.write(" PARTITION ", sqllex.QuoteSQLString(a.Partition))
		}
		if a.WithName != "" {
			w.write(" WITH NAME ", sqllex.QuoteSQLString(a.WithName))
		}
	case AlterApplyDeletedMask:
		w.WriteString("APPLY DELETED MASK")
		r.writeInPartition(w, a.InPartition)
	case AlterApplyPatches:
		w.WriteString("APPLY PATCHES")
		r.writeInPartition(w, a.InPartition)
	default:
		r.fail("invalid ALTER TABLE action %T", action)
	}
}

func partitionOrPart(part bool) string {
	if part {
		return "PART"
	}
	return "PARTITION"
}

func (r *renderer) writeStatisticsTypes(w sqlWriter, types []string) {
	if len(types) == 0 {
		r.fail("statistics action requires at least one type")
		return
	}
	for i, typ := range types {
		w.separator(i)
		r.check(sqllex.ValidateIdentifierRole(typ, "statistics type"))
		w.WriteString(typ)
	}
}

func (r *renderer) writeAssignments(w sqlWriter, assignments []ColumnAssignment) {
	for i, asgn := range assignments {
		w.separator(i)
		w.write(r.physical(asgn.Column), " = ")
		r.writeRequired(w, asgn.Expr)
	}
}

// --- DML Mutations (allow bound parameters) ---

type DeletePlan struct {
	Table     TableRef
	OnCluster string
	Where     ExprNode
	Settings  []Setting
}

type UpdatePlan struct {
	Table       TableRef
	OnCluster   string
	Assignments []ColumnAssignment
	Where       ExprNode
	Settings    []Setting
}

func (c Compiler) CompileDeleteFrom(plan DeletePlan) (CompiledQuery, error) {
	r := c.renderer()
	r.unqualified = true
	w := borrowSQL()
	defer w.release()
	w.write("DELETE FROM ", r.relation(plan.Table), r.cluster(plan.OnCluster, false), " WHERE ")
	r.writeRequired(w, plan.Where)
	if len(plan.Settings) != 0 {
		r.writeSettings(w, " SETTINGS ", plan.Settings)
	}
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileDeleteFrom(plan DeletePlan) (CompiledQuery, error) {
	return d.compiler.CompileDeleteFrom(plan)
}

func (c Compiler) CompileUpdate(plan UpdatePlan) (CompiledQuery, error) {
	r := c.renderer()
	r.unqualified = true
	if len(plan.Assignments) == 0 {
		r.fail("UPDATE requires at least one SET assignment")
		return r.result(ModeCommand, "", "")
	}
	w := borrowSQL()
	defer w.release()
	w.write("UPDATE ", r.relation(plan.Table), r.cluster(plan.OnCluster, false), " SET ")
	r.writeAssignments(w, plan.Assignments)
	w.WriteString(" WHERE ")
	r.writeRequired(w, plan.Where)
	if len(plan.Settings) != 0 {
		r.writeSettings(w, " SETTINGS ", plan.Settings)
	}
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileUpdate(plan UpdatePlan) (CompiledQuery, error) {
	return d.compiler.CompileUpdate(plan)
}

// --- Table / DB Admin ---

type RenamePair struct {
	From TableRef
	To   TableRef
}

type RenamePlan struct {
	Pairs     []RenamePair
	OnCluster string
}

type OptimizePlan struct {
	Table             TableRef
	OnCluster         string
	Partition         string
	Final             bool
	Deduplicate       bool
	DeduplicateBy     []string
	DeduplicateExcept []string
}

type CheckTablePlan struct {
	Table     TableRef
	Partition string
}

type AttachPlan struct {
	Table       TableRef
	IfNotExists bool
	OnCluster   string
}

type DetachPlan struct {
	Table       TableRef
	IfExists    bool
	OnCluster   string
	Permanently bool
	Sync        bool
}

type UndropPlan struct {
	Table     TableRef
	OnCluster string
	UUID      string
}

func (d DDLCompiler) CompileTruncateTable(table TableRef, options ...DropOptions) (CompiledQuery, error) {
	var opts DropOptions
	if len(options) != 0 {
		opts = options[0]
	}
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	w.WriteString("TRUNCATE TABLE ")
	if opts.IfExists {
		w.WriteString("IF EXISTS ")
	}
	w.write(r.relation(table), r.cluster(opts.OnCluster, false))
	if opts.Sync {
		w.WriteString(" SYNC")
	}
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileTruncateDatabase(name string, options ...DropOptions) (CompiledQuery, error) {
	var opts DropOptions
	if len(options) != 0 {
		opts = options[0]
	}
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	w.WriteString("TRUNCATE DATABASE ")
	if opts.IfExists {
		w.WriteString("IF EXISTS ")
	}
	w.write(r.ident(name), r.cluster(opts.OnCluster, false))
	if opts.Sync {
		w.WriteString(" SYNC")
	}
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileRenameTable(plan RenamePlan) (CompiledQuery, error) {
	return d.compileRename("RENAME TABLE ", plan)
}

func (d DDLCompiler) CompileRenameDictionary(plan RenamePlan) (CompiledQuery, error) {
	return d.compileRename("RENAME DICTIONARY ", plan)
}

func (d DDLCompiler) compileRename(prefix string, plan RenamePlan) (CompiledQuery, error) {
	r := d.renderer()
	if len(plan.Pairs) == 0 {
		r.fail("RENAME requires at least one source/target pair")
		return r.result(ModeCommand, "", "")
	}
	w := borrowSQL()
	defer w.release()
	w.WriteString(prefix)
	for i, p := range plan.Pairs {
		w.separator(i)
		w.write(r.relation(p.From), " TO ", r.relation(p.To))
	}
	w.WriteString(r.cluster(plan.OnCluster, false))
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileRenameDatabase(from, to, onCluster string) (CompiledQuery, error) {
	r := d.renderer()
	return r.result(ModeCommand, "RENAME DATABASE "+r.ident(from)+" TO "+r.ident(to)+r.cluster(onCluster, false), "")
}

func (d DDLCompiler) CompileExchangeTables(a, b TableRef, onCluster string) (CompiledQuery, error) {
	r := d.renderer()
	return r.result(ModeCommand, "EXCHANGE TABLES "+r.relation(a)+" AND "+r.relation(b)+r.cluster(onCluster, false), "")
}

func (d DDLCompiler) CompileExchangeDictionaries(a, b TableRef, onCluster string) (CompiledQuery, error) {
	r := d.renderer()
	return r.result(ModeCommand, "EXCHANGE DICTIONARIES "+r.relation(a)+" AND "+r.relation(b)+r.cluster(onCluster, false), "")
}

func (d DDLCompiler) CompileOptimizeTable(plan OptimizePlan) (CompiledQuery, error) {
	r := d.renderer()
	if len(plan.DeduplicateBy) != 0 && len(plan.DeduplicateExcept) != 0 {
		r.fail("DEDUPLICATE cannot combine BY and EXCEPT")
		return r.result(ModeCommand, "", "")
	}
	w := borrowSQL()
	defer w.release()
	w.write("OPTIMIZE TABLE ", r.relation(plan.Table), r.cluster(plan.OnCluster, false))
	if plan.Partition != "" {
		w.write(" PARTITION ", sqllex.QuoteSQLString(plan.Partition))
	}
	if plan.Final {
		w.WriteString(" FINAL")
	}
	if plan.Deduplicate || len(plan.DeduplicateBy) != 0 || len(plan.DeduplicateExcept) != 0 {
		w.WriteString(" DEDUPLICATE")
		if len(plan.DeduplicateBy) != 0 {
			w.WriteString(" BY ")
			r.writeIdentList(w, plan.DeduplicateBy)
		} else if len(plan.DeduplicateExcept) != 0 {
			w.WriteString(" BY * EXCEPT (")
			r.writeIdentList(w, plan.DeduplicateExcept)
			w.WriteByte(')')
		}
	}
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileCheckTable(plan CheckTablePlan) (CompiledQuery, error) {
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	w.write("CHECK TABLE ", r.relation(plan.Table))
	if plan.Partition != "" {
		w.write(" PARTITION ", sqllex.QuoteSQLString(plan.Partition))
	}
	return r.result(ModeQuery, w.String(), "")
}

func (d DDLCompiler) CompileCheckAllTables() (CompiledQuery, error) {
	r := d.renderer()
	return r.result(ModeQuery, "CHECK ALL TABLES", "")
}

func (d DDLCompiler) CompileCheckDatabase(name string) (CompiledQuery, error) {
	r := d.renderer()
	return r.result(ModeQuery, "CHECK DATABASE "+r.ident(name), "")
}

func (d DDLCompiler) CompileAttachTable(plan AttachPlan) (CompiledQuery, error) {
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	w.WriteString("ATTACH TABLE ")
	if plan.IfNotExists {
		w.WriteString("IF NOT EXISTS ")
	}
	w.write(r.relation(plan.Table), r.cluster(plan.OnCluster, false))
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileDetachTable(plan DetachPlan) (CompiledQuery, error) {
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	w.WriteString("DETACH TABLE ")
	if plan.IfExists {
		w.WriteString("IF EXISTS ")
	}
	w.write(r.relation(plan.Table), r.cluster(plan.OnCluster, false))
	if plan.Permanently {
		w.WriteString(" PERMANENTLY")
	}
	if plan.Sync {
		w.WriteString(" SYNC")
	}
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileUndropTable(plan UndropPlan) (CompiledQuery, error) {
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	w.write("UNDROP TABLE ", r.relation(plan.Table), r.cluster(plan.OnCluster, false))
	if plan.UUID != "" {
		w.write(" UUID ", sqllex.QuoteSQLString(plan.UUID))
	}
	return r.result(ModeCommand, w.String(), "")
}

// --- Introspection & Utility Queries (ModeQuery) ---

type ObjectKind uint8

const (
	ObjectTable ObjectKind = iota
	ObjectDatabase
	ObjectDictionary
	ObjectView
	ObjectTemporaryTable
)

type ExistsPlan struct {
	Kind   ObjectKind
	Target TableRef
}

type ShowKind uint8

const (
	ShowTables ShowKind = iota
	ShowDatabases
	ShowDictionaries
	ShowFunctions
	ShowSettings
	ShowEngines
	ShowClusters
	ShowProcesslist
	ShowGrants
	ShowRoles
	ShowUsers
	ShowCreateTable
	ShowCreateDatabase
	ShowCreateView
	ShowCreateDictionary
	ShowColumns
)

type ShowPlan struct {
	Kind   ShowKind
	Target TableRef
	From   string
	Like   string
	ILike  string
	Where  ExprNode
	Limit  ExprNode
}

type DescribePlan struct {
	Target    *TableRef
	TableFunc *FuncCall
	Select    *SelectPlan
}

type ExplainKind uint8

const (
	ExplainPlanKind ExplainKind = iota
	ExplainAST
	ExplainSyntax
	ExplainQueryTree
	ExplainPipeline
	ExplainEstimate
	ExplainTableOverride
)

type ExplainPlan struct {
	Kind         ExplainKind
	Settings     []Setting
	Select       *SelectPlan
	RawStatement string
}

func (d DDLCompiler) CompileExists(plan ExistsPlan) (CompiledQuery, error) {
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	w.WriteString("EXISTS ")
	switch plan.Kind {
	case ObjectTable:
		w.WriteString("TABLE ")
		w.WriteString(r.relation(plan.Target))
	case ObjectTemporaryTable:
		w.WriteString("TEMPORARY TABLE ")
		w.WriteString(r.ident(plan.Target.Name))
	case ObjectDatabase:
		w.WriteString("DATABASE ")
		w.WriteString(r.ident(cmp.Or(plan.Target.Database, plan.Target.Name)))
	case ObjectDictionary:
		w.WriteString("DICTIONARY ")
		w.WriteString(r.relation(plan.Target))
	case ObjectView:
		w.WriteString("VIEW ")
		w.WriteString(r.relation(plan.Target))
	default:
		r.fail("invalid EXISTS object kind")
	}
	return r.result(ModeQuery, w.String(), "")
}

func (d DDLCompiler) CompileShow(plan ShowPlan) (CompiledQuery, error) {
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	switch plan.Kind {
	case ShowTables:
		w.WriteString("SHOW TABLES")
	case ShowDatabases:
		w.WriteString("SHOW DATABASES")
	case ShowDictionaries:
		w.WriteString("SHOW DICTIONARIES")
	case ShowFunctions:
		w.WriteString("SHOW FUNCTIONS")
	case ShowSettings:
		w.WriteString("SHOW SETTINGS")
	case ShowEngines:
		w.WriteString("SHOW ENGINES")
	case ShowClusters:
		w.WriteString("SHOW CLUSTERS")
	case ShowProcesslist:
		w.WriteString("SHOW PROCESSLIST")
	case ShowGrants:
		w.WriteString("SHOW GRANTS")
	case ShowRoles:
		w.WriteString("SHOW ROLES")
	case ShowUsers:
		w.WriteString("SHOW USERS")
	case ShowCreateTable:
		w.write("SHOW CREATE TABLE ", r.relation(plan.Target))
	case ShowCreateDatabase:
		w.write("SHOW CREATE DATABASE ", r.ident(cmp.Or(plan.Target.Database, plan.Target.Name)))
	case ShowCreateView:
		w.write("SHOW CREATE VIEW ", r.relation(plan.Target))
	case ShowCreateDictionary:
		w.write("SHOW CREATE DICTIONARY ", r.relation(plan.Target))
	case ShowColumns:
		w.write("SHOW COLUMNS FROM ", r.relation(plan.Target))
	default:
		r.fail("invalid SHOW kind")
	}
	if plan.From != "" {
		w.write(" FROM ", r.ident(plan.From))
	}
	if plan.Like != "" && plan.ILike != "" {
		r.fail("SHOW cannot combine LIKE and ILIKE")
	} else if plan.Like != "" {
		w.write(" LIKE ", sqllex.QuoteSQLString(plan.Like))
	} else if plan.ILike != "" {
		w.write(" ILIKE ", sqllex.QuoteSQLString(plan.ILike))
	}
	if plan.Where != nil {
		w.WriteString(" WHERE ")
		r.writeRequired(w, plan.Where)
	}
	if plan.Limit != nil {
		r.writeLimit(w, " LIMIT ", plan.Limit)
	}
	return r.result(ModeQuery, w.String(), "")
}

func (d DDLCompiler) CompileDescribe(plan DescribePlan) (CompiledQuery, error) {
	r := d.renderer()
	kinds := 0
	for _, set := range []bool{plan.Target != nil, plan.TableFunc != nil, plan.Select != nil} {
		if set {
			kinds++
		}
	}
	if kinds != 1 {
		r.fail("DESCRIBE requires exactly one target, table function, or SELECT")
		return r.result(ModeQuery, "", "")
	}
	w := borrowSQL()
	defer w.release()
	w.WriteString("DESCRIBE ")
	switch {
	case plan.Target != nil:
		w.write("TABLE ", r.relation(*plan.Target))
	case plan.TableFunc != nil:
		r.writeRequired(w, plan.TableFunc)
	case plan.Select != nil:
		r.writeSubquery(w, plan.Select)
	}
	return r.result(ModeQuery, w.String(), "")
}

func (d DDLCompiler) CompileExplain(plan ExplainPlan) (CompiledQuery, error) {
	r := d.renderer()
	if (plan.Select == nil) == (plan.RawStatement == "") {
		r.fail("EXPLAIN requires either Select or RawStatement")
		return r.result(ModeQuery, "", "")
	}
	w := borrowSQL()
	defer w.release()
	switch plan.Kind {
	case ExplainPlanKind:
		w.WriteString("EXPLAIN")
	case ExplainAST:
		w.WriteString("EXPLAIN AST")
	case ExplainSyntax:
		w.WriteString("EXPLAIN SYNTAX")
	case ExplainQueryTree:
		w.WriteString("EXPLAIN QUERY TREE")
	case ExplainPipeline:
		w.WriteString("EXPLAIN PIPELINE")
	case ExplainEstimate:
		w.WriteString("EXPLAIN ESTIMATE")
	case ExplainTableOverride:
		w.WriteString("EXPLAIN TABLE OVERRIDE")
	default:
		r.fail("invalid EXPLAIN kind")
	}
	if len(plan.Settings) != 0 {
		r.writeSettings(w, " ", plan.Settings)
	}
	w.WriteByte(' ')
	if plan.Select != nil {
		w.WriteString(r.selectSQL(plan.Select, false))
	} else {
		w.WriteString(r.rawText(plan.RawStatement))
	}
	return r.result(ModeQuery, w.String(), "")
}

// --- Operational & Session Commands ---

type SystemPlan struct {
	Action string
	Target *TableRef
}

var allowedSystemActions = map[string]bool{
	"FLUSH LOGS":                       true,
	"FLUSH DISTRIBUTED":                true,
	"STOP MERGES":                      true,
	"START MERGES":                     true,
	"STOP TTL MERGES":                  true,
	"START TTL MERGES":                 true,
	"STOP MOVES":                       true,
	"START MOVES":                      true,
	"STOP FETCHES":                     true,
	"START FETCHES":                    true,
	"STOP REPLICATED SENDS":            true,
	"START REPLICATED SENDS":           true,
	"STOP REPLICATION QUEUES":          true,
	"START REPLICATION QUEUES":         true,
	"STOP DISTRIBUTED SENDS":           true,
	"START DISTRIBUTED SENDS":          true,
	"RELOAD DICTIONARIES":              true,
	"RELOAD DICTIONARY":                true,
	"RELOAD EMBEDDED DICTIONARIES":     true,
	"RELOAD MODELS":                    true,
	"RELOAD FUNCTIONS":                 true,
	"RELOAD CONFIG":                    true,
	"RELOAD USERS":                     true,
	"DROP DNS CACHE":                   true,
	"DROP MARK CACHE":                  true,
	"DROP UNCOMPRESSED CACHE":          true,
	"DROP COMPILED EXPRESSION CACHE":   true,
	"DROP QUERY CACHE":                 true,
	"DROP FILESYSTEM CACHE":            true,
	"SYNC REPLICA":                     true,
	"REFRESH VIEW":                     true,
	"WAIT LOADING DUMPS":               true,
}

func (d DDLCompiler) CompileSystem(plan SystemPlan) (CompiledQuery, error) {
	r := d.renderer()
	act := strings.Join(strings.Fields(strings.ToUpper(plan.Action)), " ")
	if !allowedSystemActions[act] {
		r.fail("unsupported SYSTEM action %q", plan.Action)
		return r.result(ModeCommand, "", "")
	}
	w := borrowSQL()
	defer w.release()
	w.write("SYSTEM ", act)
	if plan.Target != nil {
		w.write(" ", r.relation(*plan.Target))
	}
	return r.result(ModeCommand, w.String(), "")
}

type KillTarget uint8

const (
	KillQuery KillTarget = iota
	KillMutation
)

type KillMode uint8

const (
	KillDefault KillMode = iota
	KillSync
	KillAsync
	KillTest
)

type KillPlan struct {
	Target    KillTarget
	OnCluster string
	Where     ExprNode
	Mode      KillMode
}

func (d DDLCompiler) CompileKill(plan KillPlan) (CompiledQuery, error) {
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	switch plan.Target {
	case KillQuery:
		w.WriteString("KILL QUERY")
	case KillMutation:
		w.WriteString("KILL MUTATION")
	default:
		r.fail("invalid KILL target")
	}
	w.write(r.cluster(plan.OnCluster, false), " WHERE ")
	r.writeRequired(w, plan.Where)
	switch plan.Mode {
	case KillDefault:
	case KillSync:
		w.WriteString(" SYNC")
	case KillAsync:
		w.WriteString(" ASYNC")
	case KillTest:
		w.WriteString(" TEST")
	default:
		r.fail("invalid KILL mode")
	}
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileSet(settings []Setting) (CompiledQuery, error) {
	r := d.renderer()
	if len(settings) == 0 {
		r.fail("SET requires at least one setting")
		return r.result(ModeCommand, "", "")
	}
	w := borrowSQL()
	defer w.release()
	r.writeSettings(w, "SET ", settings)
	return r.result(ModeCommand, w.String(), "")
}

type SetRoleMode uint8

const (
	SetRoleList SetRoleMode = iota
	SetRoleNone
	SetRoleDefault
	SetRoleAll
	SetRoleAllExcept
)

type SetRolePlan struct {
	Mode  SetRoleMode
	Roles []string
}

type SetDefaultRolePlan struct {
	Mode        SetRoleMode
	Roles       []string
	Users       []string
	CurrentUser bool
}

func (d DDLCompiler) CompileSetRole(plan SetRolePlan) (CompiledQuery, error) {
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	w.WriteString("SET ROLE ")
	r.writeRoleTarget(w, plan.Mode, plan.Roles, true)
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileSetDefaultRole(plan SetDefaultRolePlan) (CompiledQuery, error) {
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	w.WriteString("SET DEFAULT ROLE ")
	r.writeRoleTarget(w, plan.Mode, plan.Roles, false)
	w.WriteString(" TO ")
	if plan.CurrentUser {
		w.WriteString("CURRENT_USER")
	} else {
		r.writeIdentList(w, plan.Users)
	}
	return r.result(ModeCommand, w.String(), "")
}

func (r *renderer) writeRoleTarget(w sqlWriter, mode SetRoleMode, roles []string, allowDefault bool) {
	switch mode {
	case SetRoleList:
		r.writeIdentList(w, roles)
	case SetRoleNone:
		w.WriteString("NONE")
	case SetRoleDefault:
		if !allowDefault {
			r.fail("SET DEFAULT ROLE cannot use DEFAULT mode")
			return
		}
		w.WriteString("DEFAULT")
	case SetRoleAll:
		w.WriteString("ALL")
	case SetRoleAllExcept:
		w.WriteString("ALL EXCEPT ")
		r.writeIdentList(w, roles)
	default:
		r.fail("invalid role mode")
	}
}

func (d DDLCompiler) CompileUse(database string) (CompiledQuery, error) {
	r := d.renderer()
	return r.result(ModeCommand, "USE "+r.ident(database), "")
}

// --- RBAC ---

type CreateRolePlan struct {
	Names       []string
	OrReplace   bool
	IfNotExists bool
	OnCluster   string
	Settings    []Setting
}

type DropRBACPlan struct {
	Names     []string
	IfExists  bool
	OnCluster string
}

type CreateUserPlan struct {
	Name           string
	OrReplace      bool
	IfNotExists    bool
	OnCluster      string
	IdentifiedWith string
	IdentifiedBy   string
	Host           string
	DefaultRoles   []string
	DefaultRoleAll bool
	Settings       []Setting
}

type AlterUserPlan struct {
	Name            string
	IfExists        bool
	OnCluster       string
	RenameTo        string
	IdentifiedWith  string
	IdentifiedBy    string
	DefaultRoles    []string
	DefaultRoleAll  bool
	DefaultRoleNone bool
	Settings        []Setting
}

type QuotaInterval struct {
	Interval         cktype.Interval
	Randomized       bool
	MaxQueries       uint64
	MaxErrors        uint64
	MaxResultRows    uint64
	MaxResultBytes   uint64
	MaxReadRows      uint64
	MaxReadBytes     uint64
	MaxExecutionTime uint64
}

type CreateQuotaPlan struct {
	Name        string
	OrReplace   bool
	IfNotExists bool
	OnCluster   string
	KeyedBy     string
	NotKeyed    bool
	Intervals   []QuotaInterval
	ToRoles     []string
	ToAll       bool
	ToAllExcept []string
}

type CreateRowPolicyPlan struct {
	Name        string
	Table       TableRef
	OrReplace   bool
	IfNotExists bool
	OnCluster   string
	Restrictive bool
	Using       ExprNode
	ToRoles     []string
	ToAll       bool
	ToAllExcept []string
}

type DropRowPolicyPlan struct {
	Name      string
	Table     TableRef
	IfExists  bool
	OnCluster string
}

type CreateSettingsProfilePlan struct {
	Name        string
	OrReplace   bool
	IfNotExists bool
	OnCluster   string
	Settings    []Setting
	ToRoles     []string
	ToAll       bool
	ToAllExcept []string
}

type GrantRevokePlan struct {
	OnCluster         string
	Privileges        []string
	Roles             []string
	On                *TableRef
	OnDatabase        string
	OnGlobal          bool
	Grantees          []string
	WithGrantOption   bool
	WithReplaceOption bool
}

func (d DDLCompiler) CompileCreateRole(plan CreateRolePlan) (CompiledQuery, error) {
	r := d.renderer()
	if plan.OrReplace && plan.IfNotExists {
		r.fail("CREATE OR REPLACE ROLE cannot combine with IF NOT EXISTS")
		return r.result(ModeCommand, "", "")
	}
	w := borrowSQL()
	defer w.release()
	if plan.OrReplace {
		w.WriteString("CREATE OR REPLACE ROLE ")
	} else {
		w.WriteString("CREATE ROLE ")
	}
	if plan.IfNotExists {
		w.WriteString("IF NOT EXISTS ")
	}
	r.writeIdentList(w, plan.Names)
	w.WriteString(r.cluster(plan.OnCluster, false))
	if len(plan.Settings) != 0 {
		r.writeSettings(w, " SETTINGS ", plan.Settings)
	}
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileDropRole(plan DropRBACPlan) (CompiledQuery, error) {
	return d.compileDropRBAC("ROLE", plan)
}
func (d DDLCompiler) CompileDropUser(plan DropRBACPlan) (CompiledQuery, error) {
	return d.compileDropRBAC("USER", plan)
}
func (d DDLCompiler) CompileDropQuota(plan DropRBACPlan) (CompiledQuery, error) {
	return d.compileDropRBAC("QUOTA", plan)
}
func (d DDLCompiler) CompileDropSettingsProfile(plan DropRBACPlan) (CompiledQuery, error) {
	return d.compileDropRBAC("SETTINGS PROFILE", plan)
}

func (d DDLCompiler) compileDropRBAC(kind string, plan DropRBACPlan) (CompiledQuery, error) {
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	w.write("DROP ", kind, " ")
	if plan.IfExists {
		w.WriteString("IF EXISTS ")
	}
	r.writeIdentList(w, plan.Names)
	w.WriteString(r.cluster(plan.OnCluster, false))
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileCreateUser(plan CreateUserPlan) (CompiledQuery, error) {
	r := d.renderer()
	if plan.OrReplace && plan.IfNotExists {
		r.fail("CREATE OR REPLACE USER cannot combine with IF NOT EXISTS")
		return r.result(ModeCommand, "", "")
	}
	w := borrowSQL()
	defer w.release()
	if plan.OrReplace {
		w.WriteString("CREATE OR REPLACE USER ")
	} else {
		w.WriteString("CREATE USER ")
	}
	if plan.IfNotExists {
		w.WriteString("IF NOT EXISTS ")
	}
	w.write(r.ident(plan.Name), r.cluster(plan.OnCluster, false))
	if plan.Host != "" {
		w.write(" HOST IP ", sqllex.QuoteSQLString(plan.Host))
	}
	if plan.IdentifiedWith != "" {
		r.check(sqllex.ValidateIdentifierRole(plan.IdentifiedWith, "auth method"))
		w.write(" IDENTIFIED WITH ", plan.IdentifiedWith)
		if plan.IdentifiedBy != "" {
			w.write(" BY ", sqllex.QuoteSQLString(plan.IdentifiedBy))
		}
	} else if plan.IdentifiedBy != "" {
		w.write(" IDENTIFIED BY ", sqllex.QuoteSQLString(plan.IdentifiedBy))
	}
	if plan.DefaultRoleAll {
		w.WriteString(" DEFAULT ROLE ALL")
	} else if len(plan.DefaultRoles) != 0 {
		w.WriteString(" DEFAULT ROLE ")
		r.writeIdentList(w, plan.DefaultRoles)
	}
	if len(plan.Settings) != 0 {
		r.writeSettings(w, " SETTINGS ", plan.Settings)
	}
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileAlterUser(plan AlterUserPlan) (CompiledQuery, error) {
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	w.WriteString("ALTER USER ")
	if plan.IfExists {
		w.WriteString("IF EXISTS ")
	}
	w.write(r.ident(plan.Name), r.cluster(plan.OnCluster, false))
	if plan.RenameTo != "" {
		w.write(" RENAME TO ", r.ident(plan.RenameTo))
	}
	if plan.IdentifiedWith != "" {
		r.check(sqllex.ValidateIdentifierRole(plan.IdentifiedWith, "auth method"))
		w.write(" IDENTIFIED WITH ", plan.IdentifiedWith)
		if plan.IdentifiedBy != "" {
			w.write(" BY ", sqllex.QuoteSQLString(plan.IdentifiedBy))
		}
	} else if plan.IdentifiedBy != "" {
		w.write(" IDENTIFIED BY ", sqllex.QuoteSQLString(plan.IdentifiedBy))
	}
	switch {
	case plan.DefaultRoleNone:
		w.WriteString(" DEFAULT ROLE NONE")
	case plan.DefaultRoleAll:
		w.WriteString(" DEFAULT ROLE ALL")
	case len(plan.DefaultRoles) != 0:
		w.WriteString(" DEFAULT ROLE ")
		r.writeIdentList(w, plan.DefaultRoles)
	}
	if len(plan.Settings) != 0 {
		r.writeSettings(w, " SETTINGS ", plan.Settings)
	}
	return r.result(ModeCommand, w.String(), "")
}

func (r *renderer) writeToClause(w sqlWriter, toAll bool, toRoles, toAllExcept []string) {
	switch {
	case toAll && len(toAllExcept) != 0:
		w.WriteString(" TO ALL EXCEPT ")
		r.writeIdentList(w, toAllExcept)
	case toAll:
		w.WriteString(" TO ALL")
	case len(toRoles) != 0:
		w.WriteString(" TO ")
		r.writeIdentList(w, toRoles)
	}
}

func (d DDLCompiler) CompileCreateQuota(plan CreateQuotaPlan) (CompiledQuery, error) {
	r := d.renderer()
	if plan.OrReplace && plan.IfNotExists {
		r.fail("CREATE OR REPLACE QUOTA cannot combine with IF NOT EXISTS")
		return r.result(ModeCommand, "", "")
	}
	w := borrowSQL()
	defer w.release()
	if plan.OrReplace {
		w.WriteString("CREATE OR REPLACE QUOTA ")
	} else {
		w.WriteString("CREATE QUOTA ")
	}
	if plan.IfNotExists {
		w.WriteString("IF NOT EXISTS ")
	}
	w.write(r.ident(plan.Name), r.cluster(plan.OnCluster, false))
	if plan.NotKeyed {
		w.WriteString(" NOT KEYED")
	} else if plan.KeyedBy != "" {
		r.check(sqllex.ValidateIdentifierRole(plan.KeyedBy, "quota key"))
		w.write(" KEYED BY ", plan.KeyedBy)
	}
	for _, iv := range plan.Intervals {
		if err := iv.Interval.Validate(); err != nil {
			r.check(err)
			break
		}
		w.WriteString(" FOR ")
		if iv.Randomized {
			w.WriteString("RANDOMIZED ")
		}
		w.write("INTERVAL ", strconv.FormatInt(iv.Interval.Int64(), 10), " ", iv.Interval.Unit().SQLUnit())
		limits := 0
		appendLimit := func(label string, val uint64) {
			if val == 0 {
				return
			}
			if limits == 0 {
				w.WriteString(" MAX ")
			} else {
				w.WriteString(", ")
			}
			limits++
			w.write(label, " = ", strconv.FormatUint(val, 10))
		}
		appendLimit("QUERIES", iv.MaxQueries)
		appendLimit("ERRORS", iv.MaxErrors)
		appendLimit("RESULT ROWS", iv.MaxResultRows)
		appendLimit("RESULT BYTES", iv.MaxResultBytes)
		appendLimit("READ ROWS", iv.MaxReadRows)
		appendLimit("READ BYTES", iv.MaxReadBytes)
		appendLimit("EXECUTION TIME", iv.MaxExecutionTime)
		if limits == 0 {
			w.WriteString(" NO LIMITS")
		}
	}
	r.writeToClause(w, plan.ToAll, plan.ToRoles, plan.ToAllExcept)
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileCreateRowPolicy(plan CreateRowPolicyPlan) (CompiledQuery, error) {
	r := d.renderer()
	if plan.OrReplace && plan.IfNotExists {
		r.fail("CREATE OR REPLACE ROW POLICY cannot combine with IF NOT EXISTS")
		return r.result(ModeCommand, "", "")
	}
	w := borrowSQL()
	defer w.release()
	if plan.OrReplace {
		w.WriteString("CREATE OR REPLACE ROW POLICY ")
	} else {
		w.WriteString("CREATE ROW POLICY ")
	}
	if plan.IfNotExists {
		w.WriteString("IF NOT EXISTS ")
	}
	w.write(r.ident(plan.Name), " ON ", r.relation(plan.Table), r.cluster(plan.OnCluster, false), " FOR SELECT")
	if plan.Using != nil {
		w.WriteString(" USING ")
		r.writeRequired(w, plan.Using)
	}
	if plan.Restrictive {
		w.WriteString(" AS RESTRICTIVE")
	} else {
		w.WriteString(" AS PERMISSIVE")
	}
	r.writeToClause(w, plan.ToAll, plan.ToRoles, plan.ToAllExcept)
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileDropRowPolicy(plan DropRowPolicyPlan) (CompiledQuery, error) {
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	w.WriteString("DROP ROW POLICY ")
	if plan.IfExists {
		w.WriteString("IF EXISTS ")
	}
	w.write(r.ident(plan.Name), " ON ", r.relation(plan.Table), r.cluster(plan.OnCluster, false))
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileCreateSettingsProfile(plan CreateSettingsProfilePlan) (CompiledQuery, error) {
	r := d.renderer()
	if plan.OrReplace && plan.IfNotExists {
		r.fail("CREATE OR REPLACE SETTINGS PROFILE cannot combine with IF NOT EXISTS")
		return r.result(ModeCommand, "", "")
	}
	w := borrowSQL()
	defer w.release()
	if plan.OrReplace {
		w.WriteString("CREATE OR REPLACE SETTINGS PROFILE ")
	} else {
		w.WriteString("CREATE SETTINGS PROFILE ")
	}
	if plan.IfNotExists {
		w.WriteString("IF NOT EXISTS ")
	}
	w.write(r.ident(plan.Name), r.cluster(plan.OnCluster, false))
	if len(plan.Settings) != 0 {
		r.writeSettings(w, " SETTINGS ", plan.Settings)
	}
	r.writeToClause(w, plan.ToAll, plan.ToRoles, plan.ToAllExcept)
	return r.result(ModeCommand, w.String(), "")
}

func (d DDLCompiler) CompileGrant(plan GrantRevokePlan) (CompiledQuery, error) {
	return d.compileGrantRevoke(true, plan)
}

func (d DDLCompiler) CompileRevoke(plan GrantRevokePlan) (CompiledQuery, error) {
	return d.compileGrantRevoke(false, plan)
}

func (d DDLCompiler) compileGrantRevoke(grant bool, plan GrantRevokePlan) (CompiledQuery, error) {
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	if grant {
		w.WriteString("GRANT")
	} else {
		w.WriteString("REVOKE")
	}
	w.WriteString(r.cluster(plan.OnCluster, false))
	w.WriteByte(' ')
	switch {
	case len(plan.Privileges) != 0 && len(plan.Roles) == 0:
		for i, priv := range plan.Privileges {
			w.separator(i)
			for j, word := range strings.Fields(priv) {
				if j > 0 {
					w.WriteByte(' ')
				}
				r.check(sqllex.ValidateIdentifierRole(word, "privilege"))
				w.WriteString(strings.ToUpper(word))
			}
		}
		switch {
		case plan.OnGlobal:
			w.WriteString(" ON *.*")
		case plan.OnDatabase != "":
			w.write(" ON ", r.ident(plan.OnDatabase), ".*")
		case plan.On != nil:
			w.write(" ON ", r.relation(*plan.On))
		default:
			r.fail("privilege grant/revoke requires ON target")
		}
	case len(plan.Roles) != 0 && len(plan.Privileges) == 0:
		r.writeIdentList(w, plan.Roles)
	default:
		r.fail("GRANT/REVOKE requires either privileges or roles")
	}
	if grant {
		w.WriteString(" TO ")
	} else {
		w.WriteString(" FROM ")
	}
	r.writeIdentList(w, plan.Grantees)
	if grant && plan.WithGrantOption {
		w.WriteString(" WITH GRANT OPTION")
	}
	if grant && plan.WithReplaceOption {
		w.WriteString(" WITH REPLACE OPTION")
	}
	return r.result(ModeCommand, w.String(), "")
}

// --- Transactions & Backup ---

func (d DDLCompiler) CompileBeginTransaction() (CompiledQuery, error) {
	return d.renderer().result(ModeCommand, "BEGIN TRANSACTION", "")
}

func (d DDLCompiler) CompileCommit() (CompiledQuery, error) {
	return d.renderer().result(ModeCommand, "COMMIT", "")
}

func (d DDLCompiler) CompileRollback() (CompiledQuery, error) {
	return d.renderer().result(ModeCommand, "ROLLBACK", "")
}

func (d DDLCompiler) CompileSetTransactionSnapshot(csn uint64) (CompiledQuery, error) {
	return d.renderer().result(ModeCommand, "SET TRANSACTION SNAPSHOT "+strconv.FormatUint(csn, 10), "")
}

type BackupTargetKind uint8

const (
	BackupTable BackupTargetKind = iota
	BackupDatabase
	BackupAll
)

type BackupEntity struct {
	Kind       BackupTargetKind
	Table      TableRef
	Database   string
	Partitions []string
}

type BackupRestorePlan struct {
	Entities    []BackupEntity
	Destination ExprNode
	Settings    []Setting
	Async       bool
}

func (d DDLCompiler) CompileBackup(plan BackupRestorePlan) (CompiledQuery, error) {
	return d.compileBackupRestore(true, plan)
}

func (d DDLCompiler) CompileRestore(plan BackupRestorePlan) (CompiledQuery, error) {
	return d.compileBackupRestore(false, plan)
}

func (d DDLCompiler) compileBackupRestore(backup bool, plan BackupRestorePlan) (CompiledQuery, error) {
	r := d.renderer()
	if len(plan.Entities) == 0 {
		r.fail("BACKUP/RESTORE requires at least one entity")
		return r.result(ModeCommand, "", "")
	}
	w := borrowSQL()
	defer w.release()
	if backup {
		w.WriteString("BACKUP ")
	} else {
		w.WriteString("RESTORE ")
	}
	for i, ent := range plan.Entities {
		w.separator(i)
		switch ent.Kind {
		case BackupTable:
			w.write("TABLE ", r.relation(ent.Table))
			if len(ent.Partitions) != 0 {
				w.WriteString(" PARTITIONS ")
				for j, part := range ent.Partitions {
					w.separator(j)
					w.WriteString(sqllex.QuoteSQLString(part))
				}
			}
		case BackupDatabase:
			w.write("DATABASE ", r.ident(ent.Database))
		case BackupAll:
			w.WriteString("ALL")
		default:
			r.fail("invalid backup entity kind")
		}
	}
	if backup {
		w.WriteString(" TO ")
	} else {
		w.WriteString(" FROM ")
	}
	r.writeRequired(w, plan.Destination)
	if len(plan.Settings) != 0 {
		r.writeSettings(w, " SETTINGS ", plan.Settings)
	}
	if plan.Async {
		w.WriteString(" ASYNC")
	}
	return r.result(ModeCommand, w.String(), "")
}
