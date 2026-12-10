package fn

import (
	"reflect"
	"strings"

	"github.com/MunMunMiao/go-ckom"
)

func integerTableFn(name string, minArgs, maxArgs int, args []any) ckom.TableFunction {
	if len(args) < minArgs || len(args) > maxArgs {
		return ckom.NewTableFn(name, invalidExpr[any](name+" requires invalid argument count"))
	}
	exprs := make([]ckom.AnyExpr, len(args))
	for i, arg := range args {
		exprs[i] = integerExpr(arg, true)
		if exprs[i] == nil {
			return ckom.NewTableFn(name, invalidExpr[any](name+" arguments must be nonnegative integers or expressions"))
		}
	}
	return ckom.NewTableFn(name, exprs...)
}

// TableFn constructs any ClickHouse table function call by name and arguments.
func TableFn(name string, args ...ckom.AnyExpr) ckom.TableFunction {
	return ckom.NewTableFn(name, args...)
}

// NumbersMT creates a multi-threaded numbers_mt table function with 1 to 3 integer arguments.
func NumbersMT(args ...any) ckom.TableFunction {
	return integerTableFn("numbers_mt", 1, 3, args)
}

// Zeros creates a zeros table function with 1 integer argument.
func Zeros(n any) ckom.TableFunction {
	return integerTableFn("zeros", 1, 1, []any{n})
}

// ZerosMT creates a multi-threaded zeros_mt table function with 1 integer argument.
func ZerosMT(n any) ckom.TableFunction {
	return integerTableFn("zeros_mt", 1, 1, []any{n})
}

// Primes creates a primes table function with 1 integer argument.
func Primes(n any) ckom.TableFunction {
	return integerTableFn("primes", 1, 1, []any{n})
}

// GenerateSeries creates a generateSeries(start, stop [, step]) table function.
func GenerateSeries(args ...any) ckom.TableFunction {
	return integerTableFn("generateSeries", 2, 3, args)
}

// GenerateRandom creates a generateRandom(structure [, random_seed, max_string_length, max_array_length]) table function.
func GenerateRandom(structure string, opts ...any) ckom.TableFunction {
	if structure == "" {
		return ckom.NewTableFn("generateRandom", invalidExpr[any]("generateRandom requires a nonempty structure"))
	}
	if len(opts) > 3 {
		return ckom.NewTableFn("generateRandom", invalidExpr[any]("generateRandom accepts at most 3 optional numeric arguments"))
	}
	args := []ckom.AnyExpr{ckom.Literal(ckom.String(), structure)}
	for _, opt := range opts {
		n := integerExpr(opt, true)
		if n == nil {
			return ckom.NewTableFn("generateRandom", invalidExpr[any]("generateRandom optional arguments must be nonnegative integers or expressions"))
		}
		args = append(args, n)
	}
	return ckom.NewTableFn("generateRandom", args...)
}

// Values creates a values(structure, row_exprs...) table function.
func Values(structure string, rows ...ckom.AnyExpr) ckom.TableFunction {
	if structure == "" {
		return ckom.NewTableFn("values", invalidExpr[any]("values requires a nonempty structure"))
	}
	if len(rows) == 0 {
		return ckom.NewTableFn("values", invalidExpr[any]("values requires at least one row expression"))
	}
	args := make([]ckom.AnyExpr, 0, 1+len(rows))
	args = append(args, ckom.Literal(ckom.String(), structure))
	args = append(args, rows...)
	return ckom.NewTableFn("values", args...)
}

// NullTable creates a null([structure]) table function.
func NullTable(structure ...string) ckom.TableFunction {
	if len(structure) > 1 {
		return ckom.NewTableFn("null", invalidExpr[any]("null accepts at most one structure"))
	}
	if len(structure) == 1 {
		return ckom.NewTableFn("null", ckom.Literal(ckom.String(), structure[0]))
	}
	return ckom.NewTableFn("null")
}

// ViewTable creates a view(SELECT ...) table function.
func ViewTable(q ckom.AnyQuery) ckom.TableFunction {
	if q == nil || (reflect.ValueOf(q).Kind() == reflect.Pointer && reflect.ValueOf(q).IsNil()) {
		return ckom.NewTableFn("view", ckom.SubqueryFragment(q))
	}
	qs, ok := q.(interface {
		ToSQL(...ckom.ToSQLOption) (ckom.CompiledQuery, error)
	})
	if !ok {
		return ckom.NewTableFn("view", ckom.SubqueryFragment(q))
	}
	compiled, err := qs.ToSQL()
	if err != nil {
		return ckom.NewTableFn("view", invalidExpr[any](err.Error()))
	}
	if len(compiled.Params) == 0 {
		return ckom.NewTableFn("view", ckom.RawFragment(compiled.Statement))
	}
	return ckom.NewTableFn("view", rebindCompiledFragment(compiled))
}

func rebindCompiledFragment(compiled ckom.CompiledQuery) ckom.Fragment {
	sql := compiled.Statement
	var parts []ckom.Fragment
	start := 0
	for i := 0; i < len(sql); {
		switch {
		case sql[i] == '\'' || sql[i] == '"' || sql[i] == '`':
			quote := sql[i]
			i++
			for i < len(sql) {
				if sql[i] == '\\' {
					i += 2
					continue
				}
				if sql[i] == quote {
					if i+1 < len(sql) && sql[i+1] == quote {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		case sql[i] == '#' || strings.HasPrefix(sql[i:], "--"):
			nl := strings.IndexByte(sql[i:], '\n')
			if nl < 0 {
				i = len(sql)
			} else {
				i += nl + 1
			}
		case strings.HasPrefix(sql[i:], "/*"):
			depth := 1
			i += 2
			for i+1 < len(sql) && depth > 0 {
				if sql[i:i+2] == "/*" {
					depth++
					i += 2
				} else if sql[i:i+2] == "*/" {
					depth--
					i += 2
				} else {
					i++
				}
			}
		case sql[i] == '{':
			if end := strings.IndexByte(sql[i:], '}'); end > 1 {
				token := sql[i+1 : i+end]
				if colon := strings.IndexByte(token, ':'); colon > 0 {
					name := strings.TrimSpace(token[:colon])
					if val, ok := compiled.Params[name]; ok {
						if typInfo, hasType := compiled.ParamTypes[name]; hasType {
							if dt, err := ckom.DataTypeFromInfo[any](typInfo); err == nil {
								if i > start {
									parts = append(parts, ckom.RawFragment(sql[start:i]))
								}
								parts = append(parts, ckom.TypedParamFragment(dt, val))
								i += end + 1
								start = i
								continue
							}
						}
					}
				}
			}
			i++
		default:
			i++
		}
	}
	if start < len(sql) {
		parts = append(parts, ckom.RawFragment(sql[start:]))
	}
	return ckom.JoinFragments("", parts...)
}

// Cluster creates a cluster(cluster_name, db, table [, sharding_key]) table function.
func Cluster(clusterName, db, table string, shardingKey ...ckom.AnyExpr) ckom.TableFunction {
	return clusterTableFn("cluster", clusterName, db, table, shardingKey)
}

// ClusterAllReplicas creates a clusterAllReplicas(cluster_name, db, table [, sharding_key]) table function.
func ClusterAllReplicas(clusterName, db, table string, shardingKey ...ckom.AnyExpr) ckom.TableFunction {
	return clusterTableFn("clusterAllReplicas", clusterName, db, table, shardingKey)
}

func clusterTableFn(fnName, clusterName, db, table string, shardingKey []ckom.AnyExpr) ckom.TableFunction {
	if len(shardingKey) > 1 {
		return ckom.NewTableFn(fnName, invalidExpr[any](fnName+" accepts at most one sharding key"))
	}
	args := []ckom.AnyExpr{
		ckom.Literal(ckom.String(), clusterName),
		ckom.Literal(ckom.String(), db),
		ckom.Literal(ckom.String(), table),
	}
	if len(shardingKey) == 1 {
		args = append(args, shardingKey[0])
	}
	return ckom.NewTableFn(fnName, args...)
}

// Remote creates a remote(addresses, db, table [, user [, password]]) table function.
func Remote(addresses, db, table string, userAndPass ...string) ckom.TableFunction {
	return remoteTableFn("remote", addresses, db, table, userAndPass)
}

// RemoteSecure creates a remoteSecure(addresses, db, table [, user [, password]]) table function.
func RemoteSecure(addresses, db, table string, userAndPass ...string) ckom.TableFunction {
	return remoteTableFn("remoteSecure", addresses, db, table, userAndPass)
}

func remoteTableFn(fnName, addresses, db, table string, userAndPass []string) ckom.TableFunction {
	if len(userAndPass) > 2 {
		return ckom.NewTableFn(fnName, invalidExpr[any](fnName+" accepts at most user and password"))
	}
	args := []ckom.AnyExpr{
		ckom.Literal(ckom.String(), addresses),
		ckom.Literal(ckom.String(), db),
		ckom.Literal(ckom.String(), table),
	}
	for _, s := range userAndPass {
		args = append(args, ckom.Literal(ckom.String(), s))
	}
	return ckom.NewTableFn(fnName, args...)
}

// MergeTables creates a merge(db_regexp, table_regexp) table function.
func MergeTables(dbRegexp, tableRegexp string) ckom.TableFunction {
	return ckom.NewTableFn("merge", ckom.Literal(ckom.String(), dbRegexp), ckom.Literal(ckom.String(), tableRegexp))
}

// FormatTable creates a format(format, [structure,] data) table function.
func FormatTable(formatName string, args ...string) ckom.TableFunction {
	if len(args) < 1 || len(args) > 2 {
		return ckom.NewTableFn("format", invalidExpr[any]("format requires data and optional structure"))
	}
	exprs := []ckom.AnyExpr{ckom.Literal(ckom.String(), formatName)}
	for _, s := range args {
		exprs = append(exprs, ckom.Literal(ckom.String(), s))
	}
	return ckom.NewTableFn("format", exprs...)
}

// FileTable creates a file(path [, format [, structure [, compression]]]) table function.
func FileTable(path string, opts ...string) ckom.TableFunction {
	if len(opts) > 3 {
		return ckom.NewTableFn("file", invalidExpr[any]("file accepts at most format, structure, and compression"))
	}
	args := []ckom.AnyExpr{ckom.Literal(ckom.String(), path)}
	for _, opt := range opts {
		args = append(args, ckom.Literal(ckom.String(), opt))
	}
	return ckom.NewTableFn("file", args...)
}

// URLTable creates a url(url [, format [, structure [, headers]]]) table function.
func URLTable(url string, opts ...string) ckom.TableFunction {
	if len(opts) > 3 {
		return ckom.NewTableFn("url", invalidExpr[any]("url accepts at most format, structure, and headers"))
	}
	args := []ckom.AnyExpr{ckom.Literal(ckom.String(), url)}
	for _, opt := range opts {
		args = append(args, ckom.Literal(ckom.String(), opt))
	}
	return ckom.NewTableFn("url", args...)
}

// DictionaryTable creates a dictionary(dictionary_name) table function.
func DictionaryTable(name string) ckom.TableFunction {
	return ckom.NewTableFn("dictionary", ckom.Literal(ckom.String(), name))
}

// InputTable creates an input(structure) table function for streaming inserts.
func InputTable(structure string) ckom.TableFunction {
	return ckom.NewTableFn("input", ckom.Literal(ckom.String(), structure))
}
