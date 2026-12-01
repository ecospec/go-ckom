//go:build e2e

package e2e_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
)

func TestInjectionTransportAndBoundariesPreflight(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		defer assertProtectedCanary(t, client)
		ctx := t.Context()
		reject := func(t *testing.T, err error, diagnostic string) {
			t.Helper()
			e, ok := ckom.AsClickHouseError(err)
			if !ok || e.Kind != ckom.ErrorKindClientValidation || e.ExecutionState != ckom.ExecutionStateNotSent ||
				!strings.Contains(e.Error(), diagnostic) {
				t.Errorf("error = %v, want pre-send validation containing %q", err, diagnostic)
			}
		}

		for _, tc := range []struct {
			name, diagnostic string
			opt              ckom.ExecOption
		}{
			{"reserved-parameter", "reserved query parameter", ckom.WithExecParams(map[string]any{"orm_param1": 999})},
			{"reserved-parameter-case", "reserved query parameter", ckom.WithExecParams(map[string]any{"ORM_param1": 999})},
			{"parameter-key", "invalid query parameter key", ckom.WithExecParams(map[string]any{"bad-key": 999})},
			{"query-id", "invalid query ID", ckom.WithQueryID("bad query id")},
			{"session-id", "invalid session options", ckom.WithExecSessionID("bad session id")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reject(t, client.ExecFragment(ctx, cksql.Format("SELECT ?", int32(1)), tc.opt), tc.diagnostic)
			})
		}
		reject(t, client.ExecFragment(ctx, cksql.Format("SELECT ?, {orm_param1:Int32}", int32(1))),
			"reserved or colliding query parameter")

		for _, separator := range []string{";", "a;b", "--", "/* comment */"} {
			fragment := cksql.Join(separator, cksql.Raw("SELECT 1"), cksql.Raw("SELECT 2"))
			reject(t, client.ExecFragment(ctx, fragment), "invalid SQL join separator")
		}

		name := uniqueTempName("injt_boundary")
		_, err := ckom.RunInSession(ctx, client, func(ctx context.Context, session *ckom.Session) (struct{}, error) {
			ddl := "CREATE TEMPORARY TABLE " + name + " (id Int32)"
			reject(t, session.CreateTemporaryTableRaw(ctx, name, ddl+"; SELECT 2"), "multiple statements")

			ddl = "CREATE TEMPORARY TABLE " + name + " (id Int32, note String DEFAULT ';')"
			if err := session.CreateTemporaryTableRaw(ctx, name, ddl); err != nil {
				return struct{}{}, err
			}
			if err := session.Exec(ctx, "INSERT INTO "+name+" (id) VALUES (1)", ckom.WithExecSettings(ckom.Settings{"async_insert": 0})); err != nil {
				return struct{}{}, err
			}
			table := ckom.NewTableBuilder(name, ckom.NewMemory())
			note := addColumn(table, "note", ckom.String())
			got, err := ckom.From(table.Build()).Select1(note).One(ctx, session)
			if err != nil || got != ";" {
				t.Errorf("quoted default = %q, want semicolon (error: %v)", got, err)
			}
			return struct{}{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestInjectionTransportAndBoundariesSessionDDL(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		defer assertProtectedCanary(t, client)
		builder := ckom.NewTableBuilder(uniqueTempName("injt_structured"), ckom.NewMemory())
		base := addColumn(builder, "base", ckom.Int32())
		note := ckom.AddColumn(builder, ckom.Column("note", ckom.String()).Default("auto"))
		doubled := ckom.AddColumn(builder, ckom.Column("doubled", ckom.Int32()).
			Materialized(cksql.Expr(cksql.Raw("base * 2"), ckom.Int32())))
		label := ckom.AddColumn(builder, ckom.Column("label", ckom.String()).
			Alias(cksql.Expr(cksql.Raw("concat('n=', toString(base))"), ckom.String())))
		table := builder.Build(ckom.TableOptions{Temporary: true})

		_, err := ckom.RunInSession(t.Context(), client, func(ctx context.Context, session *ckom.Session) (struct{}, error) {
			if err := session.CreateTemporaryTable(ctx, table); err != nil {
				return struct{}{}, err
			}
			if err := ckom.Insert(table).Values(ckom.Value(base, 7)).Exec(ctx, session,
				ckom.WithExecSettings(ckom.Settings{"async_insert": 0})); err != nil {
				return struct{}{}, err
			}
			got, err := ckom.From(table).Select4(base, note, doubled, label).One(ctx, session)
			want := ckom.Row4[int32, string, int32, string]{V1: 7, V2: "auto", V3: 14, V4: "n=7"}
			if err != nil || got != want {
				return struct{}{}, fmt.Errorf("structured row = %+v, want %+v (error: %v)", got, want, err)
			}
			return struct{}{}, nil
		}, ckom.WithSessionTimeout(30))
		if err != nil {
			t.Fatal(err)
		}

		// HTTP resumes server sessions by ID. Native temp tables belong to the pinned connection.
		if protocol == ckom.ProtocolHTTP {
			t.Run("http-continuation", func(t *testing.T) {
				name := uniqueTempName("injt_continued")
				id := ckom.CreateSessionID()
				ctx := t.Context()
				continued := []ckom.ExecOption{ckom.WithExecSessionID(id), ckom.WithExecSessionTimeout(30), ckom.WithExecSessionCheck(true)}
				err := client.Exec(ctx, "SELECT 1", continued...)
				if e, ok := ckom.AsClickHouseError(err); !ok || e.ClickHouseCode != 372 || e.ExecutionState != ckom.ExecutionStateRejected {
					t.Fatalf("checking a fresh session returned %v, want SESSION_NOT_FOUND", err)
				}
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					if err := client.Exec(ctx, "DROP TEMPORARY TABLE IF EXISTS "+name,
						ckom.WithExecSessionID(id), ckom.WithExecSessionTimeout(30)); err != nil {
						t.Errorf("drop %s: %v", name, err)
					}
				})
				if err := client.Exec(ctx, "CREATE TEMPORARY TABLE "+name+" (id Int32)",
					ckom.WithExecSessionID(id), ckom.WithExecSessionTimeout(30)); err != nil {
					t.Fatal(err)
				}
				if err := client.Exec(ctx, "INSERT INTO "+name+" VALUES (1)",
					append(continued, ckom.WithExecSettings(ckom.Settings{"async_insert": 0}))...); err != nil {
					t.Fatal(err)
				}
				builder := ckom.NewTableBuilder(name, ckom.NewMemory())
				column := addColumn(builder, "id", ckom.Int32())
				got, err := ckom.From(builder.Build()).Select1(column).One(ctx, client, continued...)
				if err != nil || got != 1 {
					t.Fatalf("continued session returned %d, want 1 (error: %v)", got, err)
				}
			})
		}
	})
}
