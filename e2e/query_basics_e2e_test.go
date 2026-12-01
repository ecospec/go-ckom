//go:build e2e

package e2e_test

import (
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"testing"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/fn"
)

func TestQueryBasics(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		u := usersTable
		type userRow struct {
			ID        int32  `db:"id"`
			UpperName string `db:"upper_name"`
		}

		t.Run("health", func(t *testing.T) {
			ctx := t.Context()
			if err := client.Ping(ctx); err != nil {
				t.Fatal(err)
			}
			if protocol == ckom.ProtocolHTTP {
				qbCheckReplicasEndpoint(t)
				return
			}
			var unhealthy uint64
			if err := scanOne(ctx, client, cksql.Raw("SELECT count() FROM system.replicas WHERE is_readonly OR is_session_expired"), &unhealthy); err != nil || unhealthy != 0 {
				t.Fatalf("unhealthy replicas = %d, want 0 (error: %v)", unhealthy, err)
			}
		})

		t.Run("raw SQL factories", func(t *testing.T) {
			ctx := t.Context()
			for _, test := range []struct {
				sql  string
				want uint8
			}{
				{"SELECT 1 AS one", 1},
				{"SELECT 2 AS two", 2},
			} {
				var got uint8
				if err := scanOne(ctx, client, cksql.Format(test.sql), &got); err != nil || got != test.want {
					t.Fatalf("%s = %d, want %d (error: %v)", test.sql, got, test.want, err)
				}
			}

			projections := cksql.Join(", ", cksql.Raw("1 AS one"), cksql.Raw("2 AS two"))
			var one, two, three uint8
			query := cksql.Format("SELECT ?, 3 AS three", projections)
			if err := scanOne(ctx, client, query, &one, &two, &three); err != nil || one != 1 || two != 2 || three != 3 {
				t.Fatalf("joined projection = (%d, %d, %d), want (1, 2, 3) (error: %v)", one, two, three, err)
			}

			var total uint64
			query = cksql.Format("SELECT count() AS total FROM ? WHERE ? <= ?",
				cksql.Identifier("users"), cksql.Identifier("id"), int32(3))
			if err := scanOne(ctx, client, query, &total); err != nil || total != 3 {
				t.Fatalf("filtered count = %d, want 3 (error: %v)", total, err)
			}
		})

		t.Run("interpolation", func(t *testing.T) {
			source := u.Table.As("u")
			id, name := ckom.ColFrom(source, u.ID), ckom.ColFrom(source, u.Name)
			query := cksql.Format("SELECT ? AS id, ? AS upper_name FROM ? WHERE ? > ? ORDER BY ? LIMIT ?",
				id, fn.Call[string]("upper", name), source, id, int32(0), id, uint64(3))
			rows, err := client.RawQueryFragment(t.Context(), query)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()

			var got []userRow
			for rows.Next() {
				var row userRow
				if err := rows.ScanRow(&row.ID, &row.UpperName); err != nil {
					t.Fatal(err)
				}
				got = append(got, row)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			want := []userRow{{1, "ALICE"}, {2, "BOB"}, {3, "CHARLIE"}}
			if !slices.Equal(got, want) {
				t.Fatalf("rows = %+v, want %+v", got, want)
			}
		})

		upper := ckom.As(cksql.Expr(cksql.Format("upper(?)", u.Name), ckom.String()), "upper_name")

		t.Run("builder execution with session ID", func(t *testing.T) {
			sessionID := ckom.CreateSessionID()
			if matched, _ := regexp.MatchString(`^ckom_[0-9a-f_]+$`, sessionID); !matched {
				t.Fatalf("unexpected session ID %q", sessionID)
			}
			query := ckom.From(u.Table).Where(ckom.Gt(u.ID, 0)).
				OrderBy(ckom.Asc(u.ID), ckom.Desc(u.Name)).Limit(3).Offset(1).
				ScanStructs[userRow](u.ID, upper)
			got, err := query.All(t.Context(), client, ckom.WithExecSessionID(sessionID))
			want := []userRow{{2, "BOB"}, {3, "CHARLIE"}, {4, "USER_4"}}
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("rows = %+v, want %+v (error: %v)", got, want, err)
			}
		})

		t.Run("compiled projection decoding", func(t *testing.T) {
			ctx := t.Context()
			query := ckom.From(u.Table).OrderBy(ckom.Asc(u.ID)).Limit(1).ScanStructs[userRow](u.ID, upper)
			compiled, err := query.ToSQL()
			if err != nil {
				t.Fatal(err)
			}
			columns := compiled.Metadata.Projections
			if len(columns) != 2 || columns[0].Alias != "id" || columns[0].Type.String() != "Int32" ||
				columns[1].Alias != "upper_name" || columns[1].Type.String() != "String" {
				t.Fatalf("unexpected compiled projections %+v", columns)
			}

			raw := cksql.Format("SELECT ? AS ?, upper(?) AS ? FROM ? ORDER BY ? LIMIT 1",
				u.ID, cksql.Identifier(columns[0].Alias), u.Name, cksql.Identifier(columns[1].Alias), u.Table, u.ID)
			var rawRow userRow
			if err := scanOne(ctx, client, raw, &rawRow.ID, &rawRow.UpperName); err != nil {
				t.Fatal(err)
			}
			want := userRow{1, "ALICE"}
			got, err := query.One(ctx, client)
			if err != nil || rawRow != want || got != want {
				t.Fatalf("raw row = %+v, decoded row = %+v, want %+v (error: %v)", rawRow, got, want, err)
			}
		})
	})
}

func qbCheckReplicasEndpoint(t *testing.T) {
	t.Helper()
	cfg := baseConfig(ckom.ProtocolHTTP, "")
	endpoint, err := url.JoinPath(cfg.Host, "replicas_status")
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(cfg.Auth.Username, cfg.Auth.Password)
	resp, err := (&http.Client{Timeout: cfg.RequestTimeout}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("replicas status endpoint returned %s, want 200 OK", resp.Status)
	}
}
