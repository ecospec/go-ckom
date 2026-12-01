//go:build e2e

package e2e_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/fn"
)

type inji_dispatchCounter struct{ starts atomic.Int64 }

func (p *inji_dispatchCounter) Start(context.Context, ckom.QueryStart) ckom.QueryScope {
	p.starts.Add(1)
	return ckom.QueryScope{}
}

func TestInjectionIdentifiersRejectedBeforeDispatch(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		defer assertProtectedCanary(t, client)
		counter := new(inji_dispatchCounter)
		open := newHTTPClient
		if protocol == ckom.ProtocolNative {
			open = newNativeClient
		}
		observed := open(t, ckom.WithPlugins(counter))
		ctx := t.Context()
		var one uint8
		if err := scanOne(ctx, observed, cksql.Raw("SELECT 1"), &one); err != nil || one != 1 {
			t.Fatalf("dispatch control = %d, want 1 (error: %v)", one, err)
		}
		if starts := counter.starts.Swap(0); starts != 1 {
			t.Fatalf("dispatch control started %d queries, want 1", starts)
		}

		const badFunction = "sum; SELECT 2"
		cases := []struct {
			name, diagnostic string
			run              func() error
		}{
			{"table", "identifier", func() error {
				var got int32
				return scanOne(ctx, observed, cksql.Format("SELECT 1 FROM ?", cksql.Identifier("users; SELECT 2")), &got)
			}},
			{"column", "identifier", func() error {
				var got int32
				return scanOne(ctx, observed, cksql.Format("SELECT ? FROM ?",
					cksql.QualifiedIdentifier("users", "id--comment"), usersTable.Table), &got)
			}},
			{"alias", "identifier", func() error {
				_, err := ckom.From(usersTable.Table.As("users--comment")).Select1(ckom.Literal(ckom.Int32(), 1)).One(ctx, observed)
				return err
			}},
			{"temporary-table", "temporary table name", func() error {
				_, err := ckom.RunInSession(ctx, observed, func(ctx context.Context, session *ckom.Session) (struct{}, error) {
					sql := "CREATE TEMPORARY TABLE " + uniqueTempName("inji_unused") + " (id Int32)"
					return struct{}{}, session.CreateTemporaryTableRaw(ctx, "tmp; SELECT 2", sql)
				})
				return err
			}},
			{"parametric-function", "function", func() error {
				expr := fn.ParametricCall[uint64](badFunction, []ckom.AnyExpr{ckom.Literal(ckom.Float64(), 0.95)}, usersTable.ID)
				_, err := ckom.From(usersTable.Table).Select1(expr).One(ctx, observed)
				return err
			}},
			{"table-function", "identifier", func() error {
				source := ckom.NewTableFn(badFunction, ckom.Literal(ckom.UInt64(), 1)).As("source")
				_, err := ckom.FromTableFn(source).Select1(ckom.Literal(ckom.Int32(), 1)).One(ctx, observed)
				return err
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := tc.run()
				got, ok := ckom.AsClickHouseError(err)
				if !ok || got.ExecutionState != ckom.ExecutionStateNotSent ||
					(got.Kind != ckom.ErrorKindClientValidation && got.Kind != ckom.ErrorKindSession) ||
					!strings.Contains(strings.ToLower(got.Error()), tc.diagnostic) {
					t.Errorf("error = %v, want pre-send %s validation", err, tc.diagnostic)
				}
				if starts := counter.starts.Swap(0); starts != 0 {
					t.Errorf("invalid identifier started %d queries, want 0", starts)
				}
			})
		}
	})
}
