//go:build e2e

package e2e_test

import (
	"encoding"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

type toStatus string

var (
	_ encoding.TextMarshaler   = toStatus("")
	_ encoding.TextUnmarshaler = (*toStatus)(nil)
)

func (s toStatus) MarshalText() ([]byte, error) {
	switch s {
	case "admin", "user":
		return []byte(s), nil
	default:
		return nil, fmt.Errorf("status %q: expected admin or user", s)
	}
}

func (s *toStatus) UnmarshalText(text []byte) error {
	value := toStatus(text)
	if _, err := value.MarshalText(); err != nil {
		return err
	}
	*s = value
	return nil
}

func toNotSent(t *testing.T, err error, diagnostic string) {
	t.Helper()
	got, ok := errors.AsType[*ckom.Error](err)
	if !ok || got.Kind != ckom.ErrorKindClientValidation || got.ExecutionState != ckom.ExecutionStateNotSent ||
		!strings.Contains(err.Error(), diagnostic) {
		t.Fatalf("expected a pre-send validation error containing %q, got %#v (error: %v)", diagnostic, got, err)
	}
}

func TestTypeOverridesValidation(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		ref := sddlOwnedRef(t, client, "override_validation")
		statusType, err := ckom.DataTypeFromInfo[toStatus](ckom.String().TypeInfo())
		sddlOK(t, err)
		b := ckom.NewTableBuilder(ref.Name, ckom.NewMemory())
		id := addColumn(b, "id", ckom.Int32())
		status := addColumn(b, "status", statusType)
		table := b.Build()
		sddlOK(t, client.CreateTable(ctx, table))
		sddlOK(t, ckom.InsertJSONEachRow(ctx, client, table, []map[string]any{
			{"id": 1, "status": toStatus("admin")}, {"id": 2, "status": toStatus("user")},
		}, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})))

		query := ckom.From(table).OrderBy(ckom.Asc(id))
		rows, err := query.Select1(status).All(ctx, client)
		if err != nil || !slices.Equal(rows, []toStatus{"admin", "user"}) {
			t.Fatalf("valid statuses = %v (error: %v)", rows, err)
		}

		bad := []map[string]any{{"id": 500, "status": toStatus("invalid")}}
		toNotSent(t, ckom.InsertJSONEachRow(ctx, client, table, bad), "expected admin or user")
		if count, err := query.CountRows().One(ctx, client); err != nil || count != 2 {
			t.Fatalf("row count after validation failure = %d, want 2 (error: %v)", count, err)
		}

		sddlOK(t, client.ExecFragment(ctx, cksql.Build("INSERT INTO ", ref, " (id, status) VALUES (999, 'banned')"),
			ckom.WithExecSettings(ckom.Settings{"async_insert": 0})))
		_, err = query.Where(ckom.Eq(id, 999)).Select1(status).One(ctx, client)
		decode, ok := errors.AsType[*ckom.DecodeError](err)
		if !ckom.IsDecodeError(err) || !ok || decode.ExecutionState != ckom.ExecutionStateRejected ||
			decode.Column != "status" || !strings.Contains(fmt.Sprint(decode.Unwrap()), "expected admin or user") {
			t.Fatalf("expected a status decode error with the validator diagnostic, got %#v (error: %v)", decode, err)
		}
	})
}

type toTimestamp time.Time

func (stamp toTimestamp) MarshalText() ([]byte, error) {
	return time.Time(stamp).UTC().MarshalText()
}

func (stamp *toTimestamp) UnmarshalText(data []byte) error {
	at, err := time.Parse(time.RFC3339Nano, string(data))
	if err != nil {
		return err
	}
	*stamp = toTimestamp(at.UTC())
	return nil
}

func TestTypeOverridesTimeTransform(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		ref := sddlOwnedRef(t, client, "override_transform")
		timestampType, err := ckom.DataTypeFromInfo[toTimestamp](ckom.String().TypeInfo())
		sddlOK(t, err)
		b := ckom.NewTableBuilder(ref.Name, ckom.NewMemory())
		id := addColumn(b, "id", ckom.Int32())
		occurred := addColumn(b, "occurred_at", timestampType)
		created := addColumn(b, "created_at", ckom.DateTime("UTC"))
		table := b.Build()
		sddlOK(t, client.CreateTable(ctx, table))

		sddlOK(t, client.ExecFragment(ctx, cksql.Build("INSERT INTO ", ref,
			" (id, occurred_at, created_at) VALUES (1, '2026-04-20T20:00:00-04:00', '2026-04-21 00:00:00')"),
			ckom.WithExecSettings(ckom.Settings{"async_insert": 0})))
		second := time.Date(2026, 5, 15, 12, 34, 56, 0, time.UTC)
		sddlOK(t, ckom.InsertJSONEachRow(ctx, client, table, []map[string]any{
			{"id": 2, "occurred_at": toTimestamp(second.In(time.FixedZone("UTC-4", -4*60*60))), "created_at": second},
			{"id": 3, "occurred_at": toTimestamp(second), "created_at": "2026-04-23 00:00:00"},
		}, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})))
		var stored string
		sddlOK(t, scanOne(ctx, client, cksql.Build("SELECT occurred_at FROM ", ref, " WHERE id = 2"), &stored))
		if stored != "2026-05-15T12:34:56Z" {
			t.Fatalf("transformed String = %q", stored)
		}

		rows, err := ckom.From(table).OrderBy(ckom.Asc(id)).Select3(id, occurred, created).All(ctx, client)
		sddlOK(t, err)
		first := time.Date(2026, 4, 21, 0, 0, 0, 0, time.UTC)
		thirdCreated := first.AddDate(0, 0, 2)
		want := [][2]time.Time{{first, first}, {second, second}, {second, thirdCreated}}
		if len(rows) != len(want) {
			t.Fatalf("transform rows = %+v, want %d", rows, len(want))
		}
		for i, row := range rows {
			at := time.Time(row.V2)
			if row.V1 != int32(i+1) || !at.Equal(want[i][0]) || at.Location() != time.UTC || !row.V3.Equal(want[i][1]) {
				t.Errorf("row %d = (%v, %v), want %v", row.V1, at, row.V3, want[i])
			}
		}
	})
}

func TestTypeOverridesDDLBrands(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		ref := sddlOwnedRef(t, client, "override_ddl")
		b := ckom.NewTableBuilder(ref.Name, ckom.NewMergeTree())
		id := addColumn(b, "id", ckom.Int32())
		role := ckom.AddColumn(b, ckom.Column("default_role", ckom.String()).Default("guest"))
		scratch := ckom.AddColumn(b, ckom.Column("scratch", ckom.String()).Ephemeral(ckom.Literal(ckom.String(), "auto")))
		computed := ckom.AddColumn(b, ckom.Column("computed_label", ckom.String()).
			Materialized(fn.Concat(ckom.Literal(ckom.String(), "user-"), ckom.TypedFuncExpr[string]("toString", ckom.String().TypeInfo(), id))))
		alias := ckom.AddColumn(b, ckom.Column("aliased_search", ckom.String()).Alias(fn.Upper(role)))
		status := ckom.AddColumn(b, ckom.Column("status", ckom.String()).Comment("status label").Codec(ckom.CodecZSTD(3)).Default("a"))
		category := ckom.AddColumn(b, ckom.Column("category", ckom.String()).DefaultExpr(scratch.Ref()))
		table := b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})
		ddl, err := ckom.CompileCreateTable(table)
		sddlOK(t, err)
		for _, want := range []string{
			"`default_role` String DEFAULT 'guest'",
			"`scratch` String EPHEMERAL 'auto'",
			"`computed_label` String MATERIALIZED concat('user-', toString(`id`))",
			"`aliased_search` String ALIAS upper(`default_role`)",
			"`status` String DEFAULT 'a' COMMENT 'status label' CODEC(ZSTD(3))",
			"`category` String DEFAULT `scratch`",
		} {
			if !strings.Contains(ddl.Statement, want) {
				t.Errorf("compiled DDL lacks %q: %s", want, ddl.Statement)
			}
		}
		sddlOK(t, client.CreateTable(ctx, table))
		stored := sddlShowCreate(t, client, ref)
		for _, want := range []string{"DEFAULT 'guest'", "EPHEMERAL", "MATERIALIZED concat", "ALIAS upper", "COMMENT 'status label'", "CODEC(ZSTD(3))"} {
			if !strings.Contains(stored, want) {
				t.Errorf("stored DDL lacks %q: %s", want, stored)
			}
		}

		sddlOK(t, ckom.Insert(table).Columns(id, role, status, scratch).
			Values(ckom.Value(id, 10001), ckom.DefaultValue(role, cktype.None[string]()),
				ckom.DefaultValue(status, cktype.None[string]()), ckom.EphemeralDefaultValue(scratch, cktype.None[string]())).
			Values(ckom.Value(id, 10002), ckom.DefaultValue(role, cktype.Some("explicit")),
				ckom.Value(status, "b"), ckom.EphemeralValue(scratch, "music")).
			Exec(ctx, client, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})))
		type values struct {
			ID       int32  `db:"id"`
			Role     string `db:"default_role"`
			Label    string `db:"computed_label"`
			Search   string `db:"aliased_search"`
			Status   string `db:"status"`
			Category string `db:"category"`
		}
		rows, err := ckom.From(table).OrderBy(ckom.Asc(id)).ScanStructs[values](id, role, computed, alias, status, category).All(ctx, client)
		want := []values{
			{ID: 10001, Role: "guest", Label: "user-10001", Search: "GUEST", Status: "a", Category: "auto"},
			{ID: 10002, Role: "explicit", Label: "user-10002", Search: "EXPLICIT", Status: "b", Category: "music"},
		}
		if err != nil || !slices.Equal(rows, want) {
			t.Fatalf("DDL role/default rows = %+v, want %+v (error: %v)", rows, want, err)
		}
	})
}

type toUserID int32
type toRole string
type toAction string

func toNewRole(label string) (toRole, error) {
	switch label {
	case "guest", "user", "admin":
		return toRole(label), nil
	default:
		return "", fmt.Errorf("invalid role %q", label)
	}
}

func TestTypeOverridesNamedEnumAndID(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		ref := sddlOwnedRef(t, client, "override_enum")
		userIDType, err := ckom.DataTypeFromInfo[toUserID](ckom.Int32().TypeInfo())
		sddlOK(t, err)
		roleMembers := []ckom.EnumMember{{Label: "guest", Value: 1}, {Label: "user", Value: 2}, {Label: "admin", Value: 3}}
		actionMembers := []ckom.EnumMember{
			{Label: "login", Value: 1}, {Label: "logout", Value: 2}, {Label: "password_reset", Value: 3}, {Label: "role_change", Value: 4},
		}
		id := ckom.Column("id", ckom.Int32())
		actor := ckom.Column("actor_id", userIDType)
		role := ckom.Column("actor_role", ckom.Enum8As[toRole](roleMembers...))
		action := ckom.Column("action", ckom.Enum8As[toAction](actionMembers...))
		at := ckom.Column("created_at", ckom.DateTime64(3, "UTC"))
		note := ckom.Column("note", ckom.String()).Default("")
		build := func(actor, action, role ckom.AnyColumn) ckom.Table[ckom.MergeTree] {
			return ckom.NewTable(ref.Name, ckom.NewMergeTree(), ckom.TableOptions{
				Columns: []ckom.AnyColumn{id, actor, action, role, at, note}, OrderBy: []ckom.AnyExpr{id},
			})
		}
		table := build(actor, action, role)
		plain := build(ckom.Column("actor_id", ckom.Int32()), ckom.Column("action", ckom.Enum8(actionMembers...)),
			ckom.Column("actor_role", ckom.Enum8(roleMembers...)))
		id = ckom.BindWritable(table, id)
		actor = ckom.BindWritable(table, actor)
		action = ckom.BindWritable(table, action)
		role = ckom.BindWritable(table, role)
		at = ckom.BindWritable(table, at)
		note = ckom.BindWritable(table, note)
		refinedDDL, err := ckom.CompileCreateTable(table)
		sddlOK(t, err)
		plainDDL, err := ckom.CompileCreateTable(plain)
		sddlOK(t, err)
		if refinedDDL.Statement != plainDDL.Statement {
			t.Fatalf("named Go types changed DDL:\n%s\n%s", refinedDDL.Statement, plainDDL.Statement)
		}
		for _, want := range []string{
			"`actor_id` Int32",
			"`actor_role` Enum8('guest' = 1, 'user' = 2, 'admin' = 3)",
			"`action` Enum8('login' = 1, 'logout' = 2, 'password_reset' = 3, 'role_change' = 4)",
			"`note` String DEFAULT ''",
		} {
			if !strings.Contains(refinedDDL.Statement, want) {
				t.Errorf("audit DDL lacks %q: %s", want, refinedDDL.Statement)
			}
		}
		sddlOK(t, client.CreateTable(ctx, table))
		admin, err := toNewRole("admin")
		sddlOK(t, err)
		user, err := toNewRole("user")
		sddlOK(t, err)
		guest, err := toNewRole("guest")
		sddlOK(t, err)
		if _, err := toNewRole("owner"); err == nil {
			t.Fatal("role constructor accepted owner")
		}
		stamp := cktype.MustParseDateTime64("2026-05-10T12:00:00Z", 3)
		sddlOK(t, ckom.Insert(table).
			Values(ckom.Value(id, 1), ckom.Value(actor, toUserID(2000)), ckom.Value(action, toAction("login")),
				ckom.Value(role, admin), ckom.Value(at, stamp), ckom.Value(note, "first login of the day")).
			Values(ckom.Value(id, 2), ckom.Value(actor, toUserID(2002)), ckom.Value(action, toAction("password_reset")),
				ckom.Value(role, guest), ckom.Value(at, stamp)).
			Values(ckom.Value(id, 100), ckom.Value(actor, toUserID(2001)), ckom.Value(action, toAction("logout")),
				ckom.Value(role, user), ckom.Value(at, stamp)).
			Exec(ctx, client, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})))
		for _, tc := range []struct {
			action toAction
			role   toRole
		}{{"login", "owner"}, {"delete", user}} {
			err := ckom.Insert(table).Values(ckom.Value(id, 999), ckom.Value(actor, toUserID(2002)),
				ckom.Value(action, tc.action), ckom.Value(role, tc.role), ckom.Value(at, stamp)).Exec(ctx, client)
			toNotSent(t, err, "unknown Enum8")
		}

		rows, err := ckom.From(table).OrderBy(ckom.Asc(id)).Select5(id, actor, action, role, note).All(ctx, client)
		want := []ckom.Row5[int32, toUserID, toAction, toRole, string]{
			{V1: 1, V2: 2000, V3: "login", V4: admin, V5: "first login of the day"},
			{V1: 2, V2: 2002, V3: "password_reset", V4: guest, V5: ""},
			{V1: 100, V2: 2001, V3: "logout", V4: user, V5: ""},
		}
		if err != nil || !slices.Equal(rows, want) {
			t.Fatalf("typed audit rows = %+v, want %+v (error: %v)", rows, want, err)
		}
	})
}

type toTheme string

type toPreferences struct {
	Theme        toTheme  `json:"theme"`
	Locale       string   `json:"locale"`
	BetaFeatures []string `json:"betaFeatures"`
}

func (p *toPreferences) UnmarshalJSON(data []byte) error {
	type wirePreferences toPreferences
	var decoded wirePreferences
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if decoded.Theme != "light" && decoded.Theme != "dark" {
		return fmt.Errorf("invalid theme %q", decoded.Theme)
	}
	*p = toPreferences(decoded)
	return nil
}

func (p *toPreferences) Scan(src any) error {
	doc, ok := src.(cktype.JSONDoc)
	if !ok {
		return fmt.Errorf("expected native JSON document, got %T", src)
	}
	return p.UnmarshalJSON(doc.Bytes())
}

func TestTypeOverridesTypedJSON(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		ref := sddlOwnedRef(t, client, "override_profile")
		prefType, err := ckom.DataTypeFromInfo[toPreferences](ckom.JSON().TypeInfo())
		sddlOK(t, err)
		b := ckom.NewTableBuilder(ref.Name, ckom.NewMemory())
		id := addColumn(b, "id", ckom.Int32())
		name := addColumn(b, "display_name", ckom.String())
		prefs := addColumn(b, "preferences", prefType)
		signup := addColumn(b, "signup_at", ckom.DateTime64(3, "UTC"))
		table := b.Build()
		sddlOK(t, client.CreateTable(ctx, table))

		want := []struct {
			id   int32
			name string
			pref toPreferences
		}{
			{1, "alice", toPreferences{Theme: "dark", Locale: "en-US", BetaFeatures: []string{"search-v2", "inline-edit"}}},
			{2, "bob", toPreferences{Theme: "light", Locale: "en-GB", BetaFeatures: []string{}}},
			{100, "carol", toPreferences{Theme: "dark", Locale: "ja-JP", BetaFeatures: []string{"alpha-only"}}},
		}
		at := cktype.MustParseDateTime64("2026-03-01T00:00:00Z", 3)
		var input []map[string]any
		for _, row := range want {
			input = append(input, map[string]any{"id": row.id, "display_name": row.name, "preferences": row.pref, "signup_at": at})
		}
		sddlOK(t, ckom.InsertJSONEachRow(ctx, client, table, input, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})))
		rows, err := ckom.From(table).OrderBy(ckom.Asc(id)).Select4(id, name, prefs, signup).All(ctx, client)
		sddlOK(t, err)
		if len(rows) != len(want) {
			t.Fatalf("typed profile rows = %+v, want %d", rows, len(want))
		}
		for i, row := range rows {
			if row.V1 != want[i].id || row.V2 != want[i].name || !reflect.DeepEqual(row.V3, want[i].pref) || !row.V4.Equal(at) {
				t.Errorf("profile row %d = %+v, want %+v signed up at %v", i, row, want[i], at)
			}
		}
	})
}

func TestTypeOverridesCKGen(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "go", "env", "GOMOD")
	modulePath, err := cmd.Output()
	sddlOK(t, err)
	root := filepath.Dir(strings.TrimSpace(string(modulePath)))
	dir := t.TempDir()
	write := func(t *testing.T, name, source string) {
		t.Helper()
		sddlOK(t, os.WriteFile(filepath.Join(dir, name), []byte(source), 0o600))
	}
	write(t, "go.mod", "module overridetest\n\ngo 1.27\n\nrequire github.com/MunMunMiao/go-ckom v0.0.0\nreplace github.com/MunMunMiao/go-ckom => "+strconv.Quote(root)+"\n")
	write(t, "schema.go", `package overridetest

import c "github.com/MunMunMiao/go-ckom"

type UserID int32
type Role string
type Action string
type Theme string
type Preferences struct {
	Theme Theme
	Locale string
	BetaFeatures []string
}

func fromInfo[T any](info c.TypeInfo) c.DataType[T] {
	typ, err := c.DataTypeFromInfo[T](info)
	if err != nil { panic(err) }
	return typ
}

var RoleCol = c.Column("role", c.Enum8As[Role](c.EnumMember{Label:"admin", Value:1})).Default(Role("admin"))
var Scratch = c.Column("scratch", c.String()).Ephemeral()
var Computed = c.Column("computed", c.String()).Materialized(c.Literal(c.String(), "stored"))
var Alias = c.Column("alias", c.String()).Alias(c.Literal(c.String(), "virtual"))
var Records = c.NewTable("records", c.NewMemory(), c.TableOptions{Columns: []c.AnyColumn{
	c.Column("actor_id", fromInfo[UserID](c.Int32().TypeInfo())),
	c.Column("action", c.Enum8As[Action](c.EnumMember{Label:"login", Value:1})),
	c.Column("preferences", fromInfo[Preferences](c.JSON().TypeInfo())),
	c.Column("created_at", c.DateTime("UTC")),
	RoleCol, Scratch, Computed, Alias,
}})
`)
	run := func(t *testing.T, workdir string, args ...string) (string, error) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "go", args...)
		cmd.Dir = workdir
		cmd.Env = append(cmd.Environ(), "GOWORK=off")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if output, err := run(t, root, "run", "./cmd/ckgen", "-dir", dir); err != nil {
		t.Fatalf("ckgen: %v\n%s", err, output)
	}
	build := func(t *testing.T, body string) (string, error) {
		t.Helper()
		write(t, "guards.go", `package overridetest

import (
	"time"
	c "github.com/MunMunMiao/go-ckom"
	o "github.com/MunMunMiao/go-ckom/cktype"
)

var (
	_ time.Time
	_ c.WriteColumn
	_ o.Option[Role]
)

func guards() {
`+body+`
}
`)
		return run(t, dir, "build", ".")
	}

	baseline := `
		input := RecordsInsertRow{ActorID: UserID(42), Action: Action("login"), Scratch: "hint",
			Preferences: Preferences{Theme: Theme("light")}, CreatedAt: time.Unix(1, 0)}
		var omitted o.Option[Role] = input.Role
		_ = c.DefaultValue(RoleCol, omitted)
		_ = c.DefaultValue(RoleCol, o.Some(Role("admin")))
		_ = c.EphemeralValue(Scratch, input.Scratch)
		output := RecordsSelectRow{ActorID: input.ActorID, Action: input.Action, Role: Role("admin"),
			Preferences: input.Preferences, CreatedAt: input.CreatedAt, Computed: "stored", Alias: "virtual"}
		var _ time.Time = output.CreatedAt
		var _ Role = output.Role
	`
	if output, err := build(t, baseline); err != nil {
		t.Fatalf("generated positive contract failed: %v\n%s", err, output)
	}
	for _, tc := range []struct{ name, body, diagnostic string }{
		{"materialized write", `_ = RecordsInsertRow{Computed: "stored"}`, "unknown field Computed"},
		{"alias write", `_ = RecordsInsertRow{Alias: "virtual"}`, "unknown field Alias"},
		{"ephemeral read", `_ = RecordsSelectRow{Scratch: "hint"}`, "unknown field Scratch"},
		{"default option", `_ = RecordsInsertRow{Role: Role("admin")}`, "cktype.Option[Role]"},
		{"plain ID", `id := int32(42); _ = RecordsInsertRow{ActorID: id}`, "as UserID value"},
		{"wrong role type", `role := "owner"; _ = RecordsInsertRow{Role: o.Some(role)}`, "cktype.Option[Role]"},
		{"wrong action type", `action := "delete"; _ = RecordsInsertRow{Action: action}`, "as Action value"},
		{"wrong JSON theme type", `theme := "neon"; _ = RecordsInsertRow{Preferences: Preferences{Theme: theme}}`, "as Theme value"},
		{"wrong read datetime type", `_ = RecordsSelectRow{CreatedAt: "2026-04-21T00:00:00Z"}`, `"time".Time`},
		{"computed assignment", `_ = c.Value(Computed, "stored")`, "WritableCol"},
		{"ephemeral projection", `_ = c.From(Records).Select1(Scratch)`, "Expr"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output, err := build(t, tc.body)
			if err == nil || !strings.Contains(output, "guards.go:") || !strings.Contains(output, tc.diagnostic) {
				t.Fatalf("expected compile error containing %q, got %v\n%s", tc.diagnostic, err, output)
			}
		})
	}
}
