package sqllex

import "testing"

func TestNativeBatchSQL(t *testing.T) {
	for _, tc := range []struct{ name, sql, want string }{
		{"invalid", "SELECT 1; SELECT 2", "SELECT 1; SELECT 2"},
		{"non insert", "SELECT 1", "SELECT 1"},
		{"missing into", "INSERT t (id)", "INSERT t (id)"},
		{"missing table", "INSERT INTO (id)", "INSERT INTO (id)"},
		{"trailing dot", "INSERT INTO db. (id)", "INSERT INTO db. (id)"},
		{"unclosed columns", "INSERT INTO t (id, (x)", "INSERT INTO t (id, (x)"},
		{"table keyword", "INSERT INTO TABLE `db`.t", "INSERT INTO TABLE `db`.t FORMAT Native"},
		{"quoted table and columns", "INSERT INTO \"db\".\"t\" (`a`, `b`); -- note", "INSERT INTO \"db\".\"t\" (`a`, `b`) FORMAT Native -- note"},
		{"explicit native", "INSERT INTO t (id) FORMAT `Native`", "INSERT INTO t (id) FORMAT `Native`"},
		{"values untouched", "INSERT INTO t (id) VALUES (1)", "INSERT INTO t (id) VALUES (1)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := NativeBatchSQL(tc.sql); got != tc.want {
				t.Errorf("NativeBatchSQL(%q) = %q, want %q", tc.sql, got, tc.want)
			}
		})
	}
}
