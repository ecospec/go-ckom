package nativeblock

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/MunMunMiao/go-ckom/cktype"
)

func TestJSONAppendRepresentations(t *testing.T) {
	const raw = `{"n":9007199254740993}`
	const number = uint64(9007199254740993)
	doc := cktype.MustParseJSONDoc([]byte(raw))
	inputs := []any{doc, map[string]any{"n": number}, json.RawMessage(raw), struct {
		Number uint64 `json:"n"`
	}{Number: number}}
	for _, revision := range []int{RevisionTCP, RevisionHTTP} {
		for _, input := range inputs {
			column := col(t, "Nullable(JSON(max_dynamic_paths=1))")
			appendRows(t, column, input, nil)
			b, err := NewBlock(NamedColumn{Name: "payload", Column: column})
			block := must(t, b, err)
			var data bytes.Buffer
			ok(t, block.EncodeTo(&data, revision))
			var decoded Block
			ok(t, decoded.DecodeFrom(&data, revision))
			assertRows(t, decoded.Columns[0].Column, doc, nil)
		}
	}
}

func TestJSONFlattenedClickHouseNullable(t *testing.T) {
	// ClickHouse 26.3 FORMAT Native at revision 54460, from a nullable JSON
	// column with max_dynamic_paths=1 and two populated paths.
	data := fromHex(t, "010002ffffffff00 0102 077061796c6f6164 234e756c6c61626c65284a534f4e286d61785f64796e616d69635f70617468733d312929 00 "+
		"0300000000000000 02026869016e 0300000000000000 0106537472696e67 0300000000000000 0105496e743634 "+
		"0001 000004746573740474657374 0000 0100000000002000 0100000000002000")
	var block Block
	ok(t, block.DecodeFrom(bytes.NewReader(data), RevisionTCP))
	assertRows(t, block.Columns[0].Column, cktype.MustParseJSONDoc([]byte(`{"hi":"test","n":9007199254740993}`)), nil)
}
