// Copyright (c) 2018 tenfy
// Copyright (c) 2011 Google, Inc.
// SPDX-License-Identifier: MIT
//
// testdata/city128.json retains all ClickHouse128 and ClickHouse128Seed vectors
// from go-faster/city at 558942b0ebab5336bf2c81345d08de71d0d1a656,
// _testdata/data.json, and a length-selected subset of _testdata/ch128.csv.
// Fields were reduced and the vectors consolidated. TestLittleEndian also
// uses the Moscow vector from _testdata/data.json. See city128.go and
// ../../LICENSES/go-faster-city-MIT.txt for MIT terms.

package cityhash

import (
	"encoding/hex"
	"encoding/json/v2"
	"os"
	"testing"
)

func TestUpstreamVectors(t *testing.T) {
	var vectors struct {
		Seed, MoscowGeneric128 U128
		Entries                []struct {
			Input         string
			Plain, Seeded U128
		}
		CSV []struct {
			Input string
			Plain U128
		}
	}
	data, err := os.ReadFile("testdata/city128.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Entries) != 57 || len(vectors.CSV) != 27 {
		t.Fatalf("fixture counts: JSON=%d CSV=%d", len(vectors.Entries), len(vectors.CSV))
	}
	for i, v := range vectors.Entries {
		if got := CH128([]byte(v.Input)); got != v.Plain {
			t.Errorf("JSON entry %d, len %d: got %s, want %s", i, len(v.Input), got, v.Plain)
		}
		if got := CH128WithSeed([]byte(v.Input), vectors.Seed); got != v.Seeded {
			t.Errorf("seeded JSON entry %d, len %d: got %s, want %s", i, len(v.Input), got, v.Seeded)
		}
	}
	for _, v := range vectors.CSV {
		if got := CH128([]byte(v.Input)); got != v.Plain {
			t.Errorf("CSV len %d: got %s, want %s", len(v.Input), got, v.Plain)
		}
	}
	if CH128([]byte("Moscow")) == vectors.MoscowGeneric128 {
		t.Fatal("ClickHouse and generic CityHash128 checksums matched")
	}
}

func TestLittleEndian(t *testing.T) {
	got := CH128([]byte("Moscow"))
	if want := (U128{Low: 3377444358654451565, High: 2499202049363713365}); got != want {
		t.Fatalf("checksum = %s, want %s", got, want)
	}
	const want = "6ddf3eeebf17df2e559d40c605f3ae22"
	raw := got.Bytes()
	if got.String() != want || hex.EncodeToString(raw[:]) != want {
		t.Fatalf("bytes = %x, string = %q", raw, got.String())
	}
	prefixed := got.AppendLittleEndian([]byte{0x42})
	if hex.EncodeToString(prefixed) != "42"+want {
		t.Fatalf("appended = %x", prefixed)
	}
}

// Expected values generated with ClickHouse/clickhouse-go at
// 8d1e509ce57219472232d909ea16176470ea36b1, lib/cityhash102/cityhash.go:298-383.
// The independent implementation was used to calculate vectors only.
func TestBinaryBoundaryVectors(t *testing.T) {
	seed := U128{5577006791947779410, 8674665223082153551}
	input := make([]byte, 400)
	for i := range input {
		input[i] = byte(i*169+137) ^ byte(i>>8)
	}
	for _, v := range []struct {
		n             int
		plain, seeded U128
	}{
		{0, U128{0x3df09dfc64c09a2b, 0x3cb540c392e51e29}, U128{0x1ada98bae1526e73, 0x00d8bf1a664e8d63}},
		{1, U128{0x6c9c055ff69ae10d, 0x552bee91e77be6f3}, U128{0x6a4b0ada12a61cb5, 0x4b2b6c4645714db3}},
		{2, U128{0xc37287132ae922bd, 0x7ce18ddb26631376}, U128{0xb6b1fbaa8d8b5d51, 0xcd3be113c6cb46a8}},
		{3, U128{0x0d5055bfbef4af5d, 0xf0b0fbe6b486b35d}, U128{0x7203c95ab1f8f1bd, 0x85e8da300a495ffa}},
		{4, U128{0xe66dce5207dcdee5, 0x1ee4f5d5e6afc721}, U128{0x802dc11b2319fdf6, 0xbd38af9c91577632}},
		{7, U128{0xd2a3f6f26f3f5565, 0xfb30ca4ceca32cd7}, U128{0xe3a2bdc62b7e1d35, 0xca4b44d643d652a7}},
		{8, U128{0x23c564c3160861c0, 0x0b7f61590c39c3db}, U128{0xaf9a441fd6e6a3dc, 0x1534355b9903f024}},
		{9, U128{0xb1f852cc8632ca13, 0xd22036de4c50e2d4}, U128{0xb60a6f8cdb91ad84, 0xdf7d96acb95f0b99}},
		{15, U128{0x4f569b1c5380e0cb, 0xbf623ec676c714ff}, U128{0x4b4aaf6e509ce2ad, 0x7276089c888205ee}},
		{16, U128{0x2ea6ca8090f05f69, 0x58cf63df29eeaaf9}, U128{0xc8b391c20ca786a4, 0x0aae9f28b678fd4e}},
		{17, U128{0xccb763de539cf37a, 0x2edfd0ec92145c1b}, U128{0x0f09c21f7b35114e, 0x53b85ebe719856c7}},
		{31, U128{0x55cd0965dbd78fb8, 0x3c66d09f9a5c4f61}, U128{0x3408b107d1bcaea7, 0xdaa567c76b532aaf}},
		{32, U128{0xa44e5b98b97329f5, 0x6cedce4ec61ddb1e}, U128{0x4acb9b534d6f0382, 0xc7066f9cff26de7e}},
		{33, U128{0xfef9d1adb5323a9b, 0xb4faaadb9d390a23}, U128{0xb1ea09c01794d16f, 0x0b65404223a0022b}},
		{64, U128{0xfd90ee355e46f252, 0x38821d95f5f3bfd0}, U128{0x6daa68cb03d4f0ff, 0xcab866ae936b7875}},
		{127, U128{0x0c527d303d95a615, 0x13c2ac523dc3331f}, U128{0x04f5bae93e347bdb, 0x24890da8f0ea415e}},
		{128, U128{0x8ae866b1a7180b87, 0x96c8500397f7a88d}, U128{0x37c521ca9c71eb82, 0xa9d8e2a91024a607}},
		{129, U128{0x840a6178e3bb7054, 0xa97eda72aaf63074}, U128{0xf9543685be167800, 0x87d0ebbf0767cf23}},
		{143, U128{0xb57a4a649726be22, 0x2376bdfd3a906fec}, U128{0xe5ee88b21f711274, 0x66f9392056e4fe50}},
		{144, U128{0x42e4c4cd3d93e923, 0xaf2c4b18cc566c7d}, U128{0xda01decf309775df, 0xe4868b9d1f0c904d}},
		{145, U128{0x7aec2e9584d9233b, 0x11f5b63459414dad}, U128{0x4839ebc35c0c6de7, 0x4fa95783cf0d3693}},
		{160, U128{0x4b8b892641ceca1f, 0xbfc524c1939ba1d3}, U128{0x78cb011084656156, 0x671958cd3d0cdd04}},
		{192, U128{0xe5eb98cce493f201, 0xf927954a97cd9c3f}, U128{0xb5e90a3a98e67ae7, 0x6341f7e4b767487d}},
		{225, U128{0x01c1202d0d9a41e8, 0x27aa47f7e532198d}, U128{0x76463b92218b3a23, 0xec477b7dbe48d44f}},
		{241, U128{0xb5cec94308a24d06, 0x0f7eca63e732ab99}, U128{0x796541a301c7e4d0, 0x6fcaf47f9fb73286}},
		{255, U128{0x9a97c5a1bbde8834, 0x7d07b7d38e457a75}, U128{0x6e4261f10798f773, 0x8acc1acea2197956}},
		{256, U128{0xb44ffd77448f693e, 0x441748c7da7e408f}, U128{0xcbd77c117ee5b10b, 0x6c8de6652c403a63}},
		{300, U128{0xbea64b9d6a7f89fb, 0xa7bfbd63a73e47fc}, U128{0x72f5ea820a360aaa, 0xfd995aab31c8384d}},
		{353, U128{0xf36775d65410555c, 0x3715e9f44f6e0146}, U128{0x2ed53ad5d17a8f8c, 0xe61d2bcdc84800e9}},
		{369, U128{0x805b8b568f9171a8, 0xc86f7bf9938e1171}, U128{0x12bf79dc40375423, 0xc83408d0297df642}},
		{383, U128{0x68d89a8696751186, 0x84606969ecb52071}, U128{0xb3b559d06d336b24, 0x1e312a9d0a0ebad4}},
		{400, U128{0xd5f87eab3edb2cae, 0x163d1de0ae139ec9}, U128{0x4220b27fd9bc00a0, 0x52de8e2f10afccf2}},
	} {
		if got := CH128(input[:v.n]); got != v.plain {
			t.Errorf("len %d: got %s, want %s", v.n, got, v.plain)
		}
		if got := CH128WithSeed(input[:v.n], seed); got != v.seeded {
			t.Errorf("seeded len %d: got %s, want %s", v.n, got, v.seeded)
		}
	}
}
