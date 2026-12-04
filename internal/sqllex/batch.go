package sqllex

import "strings"

// NativeBatchSQL adds a data format to a bare INSERT table header.
func NativeBatchSQL(stmt string) string {
	sql, err := ValidateSingleStatement(stmt)
	if err != nil {
		return stmt
	}
	scan := lexer{sql: sql}
	if !scan.nextSignificant().matches("INSERT") ||
		!scan.nextSignificant().matches("INTO") {
		return stmt
	}
	next := scan.nextSignificant()
	if next.matches("TABLE") {
		next = scan.nextSignificant()
	}
	var end int
	for {
		switch next.kind {
		case word, '"', '`':
		default:
			return stmt
		}
		end = scan.pos
		next = scan.nextSignificant()
		if next.kind != '.' {
			break
		}
		next = scan.nextSignificant()
	}
	if next.kind == '(' {
		if !scan.skipParens(nil) {
			return stmt
		}
		end = scan.pos
		next = scan.nextSignificant()
	}
	if next.kind == endOfSQL {
		return sql[:end] + " FORMAT Native" + sql[end:]
	}
	if next.matches("FORMAT") &&
		strings.EqualFold(strings.Trim(scan.nextSignificant().text, "\"`"), "Native") &&
		scan.nextSignificant().kind == endOfSQL {
		return sql
	}
	return stmt
}
