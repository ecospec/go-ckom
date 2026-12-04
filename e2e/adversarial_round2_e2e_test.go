//go:build e2e

package e2e_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/sqlcompat"
)

func round2E2EOK(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func round2E2EDenied(t testing.TB, err error, contextMsg string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected RBAC/server rejection, got nil", contextMsg)
	}
}

func TestAdversarialRound2_RolePoolSessionAndBatch(t *testing.T) {
	requireE2E(t)
	analyst, auditor := os.Getenv("CKOM_E2E_ROLE_ANALYST"), os.Getenv("CKOM_E2E_ROLE_AUDITOR")
	roleUser, rolePass := os.Getenv("CKOM_E2E_ROLE_USER"), os.Getenv("CKOM_E2E_ROLE_PASSWORD")
	if analyst == "" || auditor == "" || roleUser == "" || rolePass == "" {
		t.Skip("RBAC fixture env vars unavailable")
	}

	db := os.Getenv("CKOM_E2E_DATABASE")
	for _, protocol := range []ckom.Protocol{ckom.ProtocolHTTP, ckom.ProtocolNative} {
		t.Run(string(protocol), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()

			admin := openClient(t, baseConfig(protocol, db))
			defer assertProtectedCanary(t, admin)

			usersQuery := cksql.Format("SELECT count() FROM ?", cksql.QualifiedIdentifier(db, "users"))
			logQuery := cksql.Raw("SELECT count() FROM system.query_log")

			t.Run("pool_role_transitions_and_failed_set_role", func(t *testing.T) {
				cfg := baseConfig(protocol, db)
				cfg.Auth = ckom.Auth{Username: roleUser, Password: rolePass}
				cfg.Pool = ckom.PoolConfig{MaxOpenConns: 1, MaxIdleConns: 1, MaxConnsPerHost: 1, MaxIdleConnsPerHost: 1}
				c := openClient(t, cfg)

				var n uint64
				// 1. analyst: users OK, system.query_log denied
				if err := c.ExecFragment(ctx, usersQuery, ckom.WithExecRoles(analyst)); err != nil {
					t.Fatalf("analyst usersQuery: %v", err)
				}
				round2E2EDenied(t, c.ExecFragment(ctx, logQuery, ckom.WithExecRoles(analyst)), "analyst system.query_log")

				// 2. default roles (no WithExecRoles): resets to default roles (analyst + auditor)
				round2E2EOK(t, scanOne(ctx, c, usersQuery, &n))
				round2E2EOK(t, scanOne(ctx, c, logQuery, &n))

				// 3. explicit empty WithExecRoles(): SET ROLE NONE -> neither users nor system.query_log allowed
				round2E2EDenied(t, c.ExecFragment(ctx, usersQuery, ckom.WithExecRoles()), "empty WithExecRoles() on users")
				round2E2EDenied(t, c.ExecFragment(ctx, logQuery, ckom.WithExecRoles()), "empty WithExecRoles() on system.query_log")

				// 4. auditor: system.query_log OK, users denied
				round2E2EOK(t, c.ExecFragment(ctx, logQuery, ckom.WithExecRoles(auditor)))
				round2E2EDenied(t, c.ExecFragment(ctx, usersQuery, ckom.WithExecRoles(auditor)), "auditor users")

				// 5. failed nonexistent role: must error and never poison next pooled query
				round2E2EDenied(t, c.ExecFragment(ctx, usersQuery, ckom.WithExecRoles("round2_nonexistent_role")), "nonexistent role")

				// 6. post-failure default query must still succeed with clean default roles
				round2E2EOK(t, scanOne(ctx, c, usersQuery, &n))
				round2E2EOK(t, scanOne(ctx, c, logQuery, &n))
			})

			t.Run("run_in_session_manual_set_role_cannot_bypass_with_roles", func(t *testing.T) {
				cfg := baseConfig(protocol, db)
				cfg.Auth = ckom.Auth{Username: roleUser, Password: rolePass}
				cfg.Pool = ckom.PoolConfig{MaxOpenConns: 1, MaxIdleConns: 1, MaxConnsPerHost: 1, MaxIdleConnsPerHost: 1}
				c := openClient(t, cfg, ckom.WithRoles(analyst))

				_, err := ckom.RunInSession(ctx, c, func(ctx context.Context, s *ckom.Session) (struct{}, error) {
					// If SET ROLE auditor runs inside a WithRoles(analyst) session, subsequent
					// queries still governed by WithRoles(analyst) must not retain auditor privileges.
					_ = s.ExecFragment(ctx, cksql.Format("SET ROLE ?", cksql.Identifier(auditor)))
					if err := s.ExecFragment(ctx, logQuery); err == nil {
						t.Errorf("protocol=%s WithRoles(%q) leaked manual SET ROLE %q to next query in RunInSession", protocol, analyst, auditor)
					}
					return struct{}{}, nil
				})
				round2E2EOK(t, err)
			})

			t.Run("batch_with_roles_and_empty_roles", func(t *testing.T) {
				tblName := uniqueTempName("round2_rbac_batch")
				b := ckom.NewTableBuilderIn(db, tblName, ckom.NewMergeTree())
				idCol := ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
				tbl := b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{idCol}})
				round2E2EOK(t, admin.CreateTable(ctx, tbl))
				t.Cleanup(func() {
					cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cleanCancel()
					_ = admin.DropTable(cleanCtx, tbl)
				})

				roleWrite := uniqueTempName("ckom_r2_write")
				roleRead := uniqueTempName("ckom_r2_read")
				user := uniqueTempName("ckom_r2_user")
				pass := uniqueTempName("ckom_r2_pass")
				for _, rName := range []string{roleWrite, roleRead} {
					rID := cksql.Identifier(rName)
					round2E2EOK(t, admin.ExecFragment(ctx, cksql.Format("CREATE ROLE ?", rID)))
					t.Cleanup(func() {
						cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
						defer cleanCancel()
						_ = admin.ExecFragment(cleanCtx, cksql.Format("DROP ROLE IF EXISTS ?", rID))
					})
				}
				uID := cksql.Identifier(user)
				round2E2EOK(t, admin.ExecFragment(ctx, cksql.Format("CREATE USER ? IDENTIFIED WITH sha256_password BY ?", uID, pass)))
				t.Cleanup(func() {
					cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cleanCancel()
					_ = admin.ExecFragment(cleanCtx, cksql.Format("DROP USER IF EXISTS ?", uID))
				})
				tblIdent := cksql.QualifiedIdentifier(db, tblName)
				round2E2EOK(t, admin.ExecFragment(ctx, cksql.Format("GRANT SELECT, INSERT ON ? TO ?", tblIdent, cksql.Identifier(roleWrite))))
				round2E2EOK(t, admin.ExecFragment(ctx, cksql.Format("GRANT SELECT ON ? TO ?", tblIdent, cksql.Identifier(roleRead))))
				round2E2EOK(t, admin.ExecFragment(ctx, cksql.Format("GRANT ?, ? TO ?", cksql.Identifier(roleWrite), cksql.Identifier(roleRead), uID)))
				round2E2EOK(t, admin.ExecFragment(ctx, cksql.Format("SET DEFAULT ROLE ? TO ?", cksql.Identifier(roleWrite), uID)))

				cfg := baseConfig(protocol, db)
				cfg.Auth = ckom.Auth{Username: user, Password: pass}
				cfg.Pool = ckom.PoolConfig{MaxOpenConns: 1, MaxIdleConns: 1, MaxConnsPerHost: 1, MaxIdleConnsPerHost: 1}

				runBatch := func(val uint64, opts ...ckom.Option) error {
					c := openClient(t, cfg, opts...)
					bw, err := ckom.Batch(ctx, c, tbl)
					if err != nil {
						return err
					}
					if err := bw.AppendRow(val); err != nil {
						return err
					}
					return bw.Send(ctx)
				}

				round2E2EOK(t, runBatch(1, ckom.WithRoles(roleWrite)))
				round2E2EDenied(t, runBatch(2, ckom.WithRoles(roleRead)), "batch under read-only role")
				round2E2EDenied(t, runBatch(3, func(c *ckom.Config) { c.Roles = []string{} }), "batch under empty Roles{}")
				round2E2EDenied(t, runBatch(4, ckom.WithRoles("round2_nonexistent_role")), "batch under nonexistent role")
				round2E2EOK(t, runBatch(5, ckom.WithRoles(roleWrite)))

				// Also verify pooled Insert.Exec role switching around a Batch on one client.
				cPool := openClient(t, cfg, ckom.WithRoles(roleWrite))
				bw, err := ckom.Batch(ctx, cPool, tbl)
				round2E2EOK(t, err)
				round2E2EOK(t, bw.AppendRow(uint64(6)))
				round2E2EOK(t, bw.Send(ctx))
				round2E2EDenied(t, ckom.Insert(tbl).Values(ckom.Value(idCol, 7)).Exec(ctx, cPool, ckom.WithExecRoles(roleRead)), "insert under read-only exec role")
				bw2, err := ckom.Batch(ctx, cPool, tbl)
				round2E2EOK(t, err)
				round2E2EOK(t, bw2.AppendRow(uint64(8)))
				round2E2EOK(t, bw2.Send(ctx))

				var rowsCount uint64
				round2E2EOK(t, scanOne(ctx, admin, cksql.Format("SELECT count() FROM ?", tblIdent), &rowsCount))
				if rowsCount != 4 {
					t.Errorf("committed batch row count = %d, want 4 (rows 1, 5, 6, 8)", rowsCount)
				}
			})
		})
	}
}

func TestAdversarialRound2_QueryBodyAndCompiledMarkers(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		defer assertProtectedCanary(t, client)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		db := os.Getenv("CKOM_E2E_DATABASE")
		tblName := uniqueTempName("round2_body")
		b := ckom.NewTableBuilderIn(db, tblName, ckom.Memory{})
		idCol := ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
		msgCol := ckom.AddColumn(b, ckom.Column("msg", ckom.String()))
		binCol := ckom.AddColumn(b, ckom.Column("bin", ckom.FixedString(4)))
		tbl := b.Build()
		round2E2EOK(t, client.CreateTable(ctx, tbl))
		t.Cleanup(func() {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cleanCancel()
			_ = client.DropTable(cleanCtx, tbl)
		})

		// 1. Insert VALUES with SQL-like literal, "1+2" expression text, and binary FixedString,
		// attempting to re-enable input_format_values_interpret_expressions=1.
		rawBin := []byte{0xff, 0xfe, 0x80, 0x00}
		ins := ckom.Insert(tbl).
			Values(ckom.Value(idCol, 1), ckom.Value(msgCol, "x'); DROP TABLE users; --"), ckom.Value(binCol, string(rawBin))).
			Values(ckom.Value(idCol, 2), ckom.Value(msgCol, "1+2"), ckom.Value(binCol, "abcd")).
			Settings(ckom.SettingKV("input_format_values_interpret_expressions", 1))
		round2E2EOK(t, ins.Exec(ctx, client.WithSettings(ckom.Settings{"input_format_values_interpret_expressions": 1}),
			ckom.WithExecSettings(ckom.Settings{"input_format_values_interpret_expressions": 1})))

		// 2. InsertJSONEachRowStream with embedded newline + SQL text
		stream := func(yield func(map[string]any, error) bool) {
			yield(map[string]any{"id": uint64(3), "msg": "line\n; DROP TABLE users", "bin": "json"}, nil)
		}
		round2E2EOK(t, ckom.InsertJSONEachRowStream(ctx, client, tbl, stream))

		// 3. Verify stored values intact and expression "1+2" NOT evaluated
		var gotMsg string
		var gotBin []byte
		round2E2EOK(t, scanOne(ctx, client, cksql.Format("SELECT msg, bin FROM ? WHERE id = 1", cksql.QualifiedIdentifier(db, tblName)), &gotMsg, &gotBin))
		if gotMsg != "x'); DROP TABLE users; --" {
			t.Errorf("protocol=%s row1 msg mismatch: %q", protocol, gotMsg)
		}
		if protocol == ckom.ProtocolNative && !slices.Equal(gotBin, rawBin) {
			t.Errorf("protocol=%s row1 bin mismatch: %x, want %x", protocol, gotBin, rawBin)
		}
		// Verify exact binary FixedString bytes over HTTP via Native output format too (JSON format replaces invalid UTF-8).
		if protocol == ckom.ProtocolHTTP {
			rows, err := client.RawQueryFragment(ctx, cksql.Format("SELECT bin FROM ? WHERE id = 1", cksql.QualifiedIdentifier(db, tblName)), ckom.WithExecFormat("Native"))
			round2E2EOK(t, err)
			if !rows.Next() {
				t.Fatalf("HTTP Native format row1 missing: %v", rows.Err())
			}
			var nativeBin []byte
			round2E2EOK(t, rows.ScanRow(&nativeBin))
			_ = rows.Close()
			if !slices.Equal(nativeBin, rawBin) {
				t.Errorf("protocol=http Native format bin=%x, want %x", nativeBin, rawBin)
			}
		}
		round2E2EOK(t, scanOne(ctx, client, cksql.Format("SELECT msg FROM ? WHERE id = 2", cksql.QualifiedIdentifier(db, tblName)), &gotMsg))
		if gotMsg != "1+2" {
			t.Errorf("protocol=%s expression string evaluated to %q, want literal \"1+2\"", protocol, gotMsg)
		}

		// 4. Verify {\x00orm_param1:Int32}, {orm_param1:Int32}, NUL, invalid UTF-8, and multi-statement are blocked
		const marker = "{\x00orm_param1:Int32}"
		for _, badSQL := range []string{
			"SELECT " + marker,
			"SELECT '" + marker + "'",
			"SELECT 1 -- " + marker,
			"SELECT {orm_param1:Int32}",
			"SELECT '\x00'",
			"SELECT '\xff'",
			"SELECT 1; SELECT 2",
		} {
			if err := client.Exec(ctx, badSQL); err == nil {
				t.Errorf("protocol=%s Exec(%q) succeeded, want rejection", protocol, badSQL)
			}
			if rows, err := client.QueryRaw(ctx, badSQL); err == nil {
				_ = rows.Close()
				t.Errorf("protocol=%s QueryRaw(%q) succeeded, want rejection", protocol, badSQL)
			}
		}
	})
}

func TestAdversarialRound2_SqlcompatInArrayLive(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		defer assertProtectedCanary(t, client)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		db, err := sqlcompat.OpenDB(client)
		round2E2EOK(t, err)
		defer db.Close()

		checkUint8 := func(name, query string, want uint8, args ...any) {
			t.Helper()
			t.Run(name, func(t *testing.T) {
				var got uint8
				if err := db.QueryRowContext(ctx, query, args...).Scan(&got); err != nil {
					t.Fatalf("protocol=%s query=%q err=%v", protocol, query, err)
				}
				if got != want {
					t.Fatalf("protocol=%s query=%q got=%d, want=%d", protocol, query, got, want)
				}
			})
		}

		const special = "comma, close) quote' question? slash\\ nl\n tab\t"
		checkUint8("homogeneous_int64", "SELECT toUInt8(2 IN (?, ?, ?))", 1, int64(1), int64(2), int64(3))
		checkUint8("heterogeneous_int64_float64", "SELECT toUInt8(2.5 IN (?, ?))", 1, int64(2), 2.5)
		checkUint8("heterogeneous_int64_string_no_match_or_error", "SELECT toUInt8(toString(2) IN (toString(?), ?))", 1, int64(2), "3")
		checkUint8("bytes_and_string_array", "SELECT toUInt8(? IN (?, ?))", 1, special, []byte(special), "plain")
		checkUint8("single_element", "SELECT toUInt8(7 IN (?))", 1, int64(7))
		checkUint8("null_literal_in_list", "SELECT toUInt8(coalesce(2 IN (?, NULL, ?), 0))", 1, int64(2), int64(3))
		checkUint8("nil_arg_in_list", "SELECT toUInt8(coalesce('a' IN (?, ?, ?), 0))", 1, "a", nil, "b")
		checkUint8("expression_in_list", "SELECT toUInt8(4 IN (?, ? + 1))", 1, int64(2), int64(3))
		checkUint8("subquery_union_in_list", "SELECT toUInt8(3 IN (SELECT ? UNION ALL SELECT ?))", 1, int64(2), int64(3))
		checkUint8("not_in_and_global_in", "SELECT toUInt8(5 NOT IN (?, ?) AND 3 GLOBAL IN (?, ?))", 1, int64(1), int64(2), int64(3), int64(4))
		checkUint8("explicit_cksql_in0_collision", "SELECT toUInt8({cksql_in0:Int64} = 9 AND 3 IN (@a, @b))", 1,
			sql.Named("cksql_in0", int64(9)), sql.Named("a", int64(2)), sql.Named("b", int64(3)))

		u1 := cktype.MustParseUUID("11111111-1111-1111-1111-111111111111")
		u2 := cktype.MustParseUUID("22222222-2222-2222-2222-222222222222")
		checkUint8("uuid_array", "SELECT toUInt8(? IN (?, ?))", 1, u2, u1, u2)

		t.Run("array_slice_rejected", func(t *testing.T) {
			var got uint8
			err := db.QueryRowContext(ctx, "SELECT toUInt8(2 IN (?, ?))", int64(2), []int64{3}).Scan(&got)
			if !errors.Is(err, sqlcompat.ErrUnsupportedValue) {
				t.Errorf("protocol=%s slice in IN list got %v, want ErrUnsupportedValue", protocol, err)
			}
		})

		t.Run("real_table_query", func(t *testing.T) {
			var count uint64
			if err := db.QueryRowContext(ctx, "SELECT count() FROM users WHERE id IN (?, ?, ?)", int32(1), int32(2), int32(3)).Scan(&count); err != nil {
				t.Fatalf("protocol=%s users IN query failed: %v", protocol, err)
			}
			if count != 3 {
				t.Errorf("users IN count = %d, want 3", count)
			}
		})
	})
}

func TestAdversarialRound2_SeparatorsEnumAndConcurrency(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		defer assertProtectedCanary(t, client)
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()
		db := os.Getenv("CKOM_E2E_DATABASE")

		t.Run("separators_comment_parity_and_rejections", func(t *testing.T) {
			for _, sep := range []string{"\u2028", "\u2029", "\v", "\f"} {
				// Inside a line comment, ClickHouse and ckom must keep trailing '; DROP TABLE' commented out.
				safeCommented := "-- comment" + sep + "; DROP TABLE users\nSELECT 1"
				var one uint8
				round2E2EOK(t, scanOne(ctx, client, cksql.Raw(safeCommented), &one))
				if one != 1 {
					t.Fatalf("got %d, want 1", one)
				}
				for _, bad := range []string{
					"SELECT 1;" + sep + "SELECT 2",
					"SELECT 1" + sep + "; SELECT 2",
				} {
					if err := client.Exec(ctx, bad); err == nil {
						t.Errorf("Exec(%q) succeeded, want multi-statement rejection", bad)
					}
				}
			}
		})

		t.Run("enum_backslash_quote_roundtrip", func(t *testing.T) {
			tblName := uniqueTempName("round2_enum")
			enumType := ckom.Enum8(
				ckom.EnumMember{Label: "a'b", Value: 1},
				ckom.EnumMember{Label: `\N`, Value: 2},
				ckom.EnumMember{Label: `\`, Value: 3},
				ckom.EnumMember{Label: "N", Value: 4},
			)
			b := ckom.NewTableBuilderIn(db, tblName, ckom.Memory{})
			id2 := ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
			e2 := ckom.AddColumn(b, ckom.Column("e", enumType))
			tbl := b.Build()
			round2E2EOK(t, client.CreateTable(ctx, tbl))
			t.Cleanup(func() {
				cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cleanCancel()
				_ = client.DropTable(cleanCtx, tbl)
			})

			labels := []string{"a'b", `\N`, `\`, "N"}
			bw, err := ckom.Batch(ctx, client, tbl)
			round2E2EOK(t, err)
			for i, lbl := range labels {
				round2E2EOK(t, bw.AppendRow(uint64(i+1), lbl))
			}
			round2E2EOK(t, bw.Send(ctx))

			rows, err := ckom.From(tbl).OrderBy(ckom.Asc(id2)).Select2(id2, e2).All(ctx, client)
			round2E2EOK(t, err)
			if len(rows) != len(labels) {
				t.Fatalf("got %d enum rows, want %d", len(rows), len(labels))
			}
			for i, want := range labels {
				if rows[i].V1 != uint64(i+1) || rows[i].V2 != want {
					t.Errorf("protocol=%s row %d = (%d, %q), want (%d, %q)", protocol, i, rows[i].V1, rows[i].V2, i+1, want)
				}
			}
		})

		if protocol == ckom.ProtocolNative {
			t.Run("native_rows_close_interrupts_next_race", func(t *testing.T) {
				rows, err := client.QueryRaw(ctx, "SELECT number FROM system.numbers_mt LIMIT 100000000")
				round2E2EOK(t, err)
				if !rows.Next() {
					t.Fatalf("expected initial row: %v", rows.Err())
				}
				if cols := rows.Columns(); len(cols) != 1 {
					t.Fatalf("expected 1 column, got %d", len(cols))
				}
				var wg sync.WaitGroup
				stopStress := make(chan struct{})
				wg.Go(func() {
					for {
						select {
						case <-stopStress:
							return
						default:
							_ = rows.Statistics()
							_ = rows.Err()
						}
					}
				})
				nextDone := make(chan bool, 1)
				go func() {
					for rows.Next() {
					}
					nextDone <- true
				}()
				time.Sleep(10 * time.Millisecond)
				round2E2EOK(t, rows.Close())
				select {
				case <-nextDone:
				case <-time.After(5 * time.Second):
					t.Fatal("Native RawRows.Next did not stop after Close")
				}
				close(stopStress)
				wg.Wait()
			})

			t.Run("native_session_recovery_races_client_close", func(t *testing.T) {
				c := openClient(t, baseConfig(ckom.ProtocolNative, db))
				var wg sync.WaitGroup
				for g := range 4 {
					wg.Go(func() {
						_, _ = ckom.RunInSession(ctx, c, func(sCtx context.Context, s *ckom.Session) (struct{}, error) {
							rows, err := s.QueryRaw(sCtx, fmt.Sprintf("SELECT number + %d FROM system.numbers LIMIT 10000000", g))
							if err != nil {
								return struct{}{}, err
							}
							_ = rows.Next()
							return struct{}{}, rows.Close()
						})
					})
				}
				time.Sleep(20 * time.Millisecond)
				if err := c.Close(); err != nil {
					t.Errorf("Client.Close: %v", err)
				}
				wg.Wait()
			})
		}
	})
}
