package sqllex

import "strings"

// NativeBatchSQL adds a data format to a bare INSERT table header.
func NativeBatchSQL(stmt string) string {
	sql, err := ValidateSingleStatement(stmt)
	if err != nil {
		return stmt
	}
	scan := lexer{sql: sql}
	if !strings.EqualFold(scan.nextSignificant().text, "INSERT") ||
		!strings.EqualFold(scan.nextSignificant().text, "INTO") {
		return stmt
	}
	next := scan.nextSignificant()
	if strings.EqualFold(next.text, "TABLE") {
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
		for depth := 1; depth > 0; {
			switch scan.nextSignificant().kind {
			case '(':
				depth++
			case ')':
				depth--
			case endOfSQL:
				return stmt
			}
		}
		end = scan.pos
		next = scan.nextSignificant()
	}
	if next.kind == endOfSQL {
		return sql[:end] + " FORMAT Native" + sql[end:]
	}
	if strings.EqualFold(next.text, "FORMAT") &&
		strings.EqualFold(strings.Trim(scan.nextSignificant().text, "\"`"), "Native") &&
		scan.nextSignificant().kind == endOfSQL {
		return sql
	}
	return stmt
}
