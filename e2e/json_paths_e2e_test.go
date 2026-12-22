//go:build e2e

package e2e_test

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

func jpCheckDDL(t *testing.T, ddl string) {
	t.Helper()
	for _, pattern := range []string{
		`max_dynamic_paths\s*=\s*128`, `max_dynamic_types\s*=\s*8`,
		"\x60?nested\\.score\x60?\\s+UInt32", "\x60?user_id\x60?\\s+UInt64",
		"SKIP\\s+\x60?debug\x60?", `SKIP REGEXP\s+'\^_tmp'`,
	} {
		if !regexp.MustCompile(pattern).MatchString(ddl) {
			t.Errorf("JSON DDL lacks %q: %s", pattern, ddl)
		}
	}
}

func TestJSONPathsRead(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		j := schemaJSONAdvancedTable
		jpCheckDDL(t, sddlShowCreate(t, client, j.Table.Ref()))

		uid := ckom.JSONPathExpr[uint64](j.Payload, "user_id")
		score := ckom.JSONPathExpr[uint32](j.Payload, "nested.score")
		tag := ckom.JSONPathExpr(j.Payload, "tag", ckom.Dynamic())
		cast := ckom.JSONDynamicCastExpr(j.Payload, "tag", ckom.String())
		query := ckom.From(j.Table).OrderBy(ckom.Asc(j.ID))
		rows, err := query.Select4(j.ID, uid, score, tag).All(ctx, client, ckom.WithExecFormat("Native"))
		sddlOK(t, err)
		if len(rows) != 2 {
			t.Fatalf("path rows = %+v, want two", rows)
		}
		for i, want := range []struct {
			uid   uint64
			score uint32
			tag   string
		}{{999, 42, "alpha"}, {1000, 5, "beta"}} {
			row := rows[i]
			value, ok := cktype.DynamicAs[string](row.V4, "String")
			if row.V1 != int32(i+1) || row.V2 != want.uid || row.V3 != want.score || !ok || value != want.tag {
				t.Fatalf("path row %d = %+v, want %+v", i, row, want)
			}
		}

		ids, err := query.Where(ckom.Gt(score, 10)).Select1(j.ID).All(ctx, client)
		if err != nil || !slices.Equal(ids, []int32{1}) {
			t.Fatalf("path filter = %v, want [1] (error: %v)", ids, err)
		}

		subobject := ckom.JSONSubobjectExpr(j.Payload, "nested")
		fnUID := fn.JSONPath[uint64](j.Payload, "user_id")
		fnTag := fn.JSONPath(j.Payload, "tag", ckom.Dynamic())
		parts, err := query.Select5(j.ID, fnUID, cast, subobject, fn.DynamicType(fnTag)).All(ctx, client)
		sddlOK(t, err)
		if len(parts) != 2 {
			t.Fatalf("JSON helper rows = %+v, want two", parts)
		}
		for i, want := range []struct {
			uid   uint64
			tag   string
			score string
		}{{999, "alpha", "42"}, {1000, "beta", "5"}} {
			row := parts[i]
			if row.V1 != int32(i+1) || row.V2 != want.uid || row.V3 != want.tag || row.V5 != "String" {
				t.Fatalf("JSON helper row %d = %+v", i, row)
			}
			srJSONPath(t, row.V4, want.score, "score")
		}
	})
}

func TestJSONPathsInsert(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		ref := sddlOwnedRef(t, client, "json_paths")
		b := ckom.NewTableBuilder(ref.Name, ckom.NewMemory())
		id := addColumn(b, "id", ckom.Int32())
		j := schemaJSONAdvancedTable
		payloadType, err := ckom.DataTypeFromInfo[cktype.JSONDoc](j.Payload.TypeInfo())
		sddlOK(t, err)
		payload := addColumn(b, "payload", payloadType)
		note := addColumn(b, "payload_with_default", ckom.JSON())
		table := b.Build()
		sddlOK(t, client.CreateTable(ctx, table))
		jpCheckDDL(t, sddlShowCreate(t, client, ref))

		untypedJSON, err := ckom.DataTypeFromInfo[any](payload.TypeInfo())
		sddlOK(t, err)
		untyped := ckom.Column("payload", untypedJSON)
		for _, invalid := range []any{[]string{"wrong"}, "raw"} {
			err := ckom.Insert(table).Values(ckom.Value(id, 1), ckom.Value(untyped, invalid), ckom.Value(note, cktype.JSONDoc{})).Exec(ctx, client)
			got, ok := errors.AsType[*ckom.Error](err)
			if !ok || got.Kind != ckom.ErrorKindClientValidation || got.ExecutionState != ckom.ExecutionStateNotSent ||
				!strings.Contains(err.Error(), "requires an object") {
				t.Fatalf("insert of %T = %v, want a pre-send JSON object error", invalid, err)
			}
		}
		query := ckom.From(table)
		count, err := query.CountRows().One(ctx, client)
		if err != nil || count != 0 {
			t.Fatalf("rejected inserts left %d rows (error: %v)", count, err)
		}

		const uid uint64 = 9007199254740993
		doc := cktype.MustParseJSONDoc([]byte(`{"user_id":9007199254740993,"tag":"gamma","nested":{"score":7},"debug":{"trace":1},"_tmp_local":1}`))
		sddlOK(t, ckom.Insert(table).Values(
			ckom.Value(id, 1001), ckom.Value(payload, doc),
			ckom.Value(note, cktype.MustParseJSONDoc([]byte(`{"note":"via builder"}`))),
		).Exec(ctx, client, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})))

		row, err := query.Where(ckom.Eq(id, 1001)).Select5(
			id, payload, note, ckom.JSONPathExpr[uint64](payload, "user_id"),
			ckom.JSONPathExpr[uint32](payload, "nested.score"),
		).One(ctx, client)
		if err != nil || row.V1 != 1001 || row.V4 != uid || row.V5 != 7 {
			t.Fatalf("inserted JSON row = %+v (error: %v)", row, err)
		}
		srJSONPath(t, row.V2, `"gamma"`, "tag")
		srJSONPath(t, row.V3, `"via builder"`, "note")
		for _, path := range []string{"debug", "_tmp_local"} {
			if value, found, err := row.V2.Path(path); err != nil || found {
				t.Errorf("skipped path %q = %s (found: %t, error: %v)", path, value, found, err)
			}
		}
	})
}
