package fn

import "github.com/MunMunMiao/go-ckom"

// Case and UTF-8 normalization.

func LowerUTF8[S ~string](x ckom.Expr[S]) ckom.Expr[S] {
	return ckom.TypedFuncExpr[S]("lowerUTF8", ckom.String().TypeInfo(), x)
}
func UpperUTF8[S ~string](x ckom.Expr[S]) ckom.Expr[S] {
	return ckom.TypedFuncExpr[S]("upperUTF8", ckom.String().TypeInfo(), x)
}
func Reverse[S ~string](x ckom.Expr[S]) ckom.Expr[S] {
	return ckom.TypedFuncExpr[S]("reverse", ckom.String().TypeInfo(), x)
}
func ReverseUTF8[S ~string](x ckom.Expr[S]) ckom.Expr[S] {
	return ckom.TypedFuncExpr[S]("reverseUTF8", ckom.String().TypeInfo(), x)
}
func Initcap[S ~string](x ckom.Expr[S]) ckom.Expr[S] {
	return ckom.TypedFuncExpr[S]("initcap", ckom.String().TypeInfo(), x)
}
func InitcapUTF8[S ~string](x ckom.Expr[S]) ckom.Expr[S] {
	return ckom.TypedFuncExpr[S]("initcapUTF8", ckom.String().TypeInfo(), x)
}
func NormalizeUTF8NFC[S ~string](x ckom.Expr[S]) ckom.Expr[S] {
	return ckom.TypedFuncExpr[S]("normalizeUTF8NFC", ckom.String().TypeInfo(), x)
}
func NormalizeUTF8NFD[S ~string](x ckom.Expr[S]) ckom.Expr[S] {
	return ckom.TypedFuncExpr[S]("normalizeUTF8NFD", ckom.String().TypeInfo(), x)
}
func NormalizeUTF8NFKC[S ~string](x ckom.Expr[S]) ckom.Expr[S] {
	return ckom.TypedFuncExpr[S]("normalizeUTF8NFKC", ckom.String().TypeInfo(), x)
}
func NormalizeUTF8NFKD[S ~string](x ckom.Expr[S]) ckom.Expr[S] {
	return ckom.TypedFuncExpr[S]("normalizeUTF8NFKD", ckom.String().TypeInfo(), x)
}
func IsValidUTF8(x ckom.AnyExpr) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("isValidUTF8", ckom.Bool().TypeInfo(), x)
}
func ToValidUTF8(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("toValidUTF8", ckom.String().TypeInfo(), x)
}

// Length, trimming, padding, slicing, concatenation.

func LengthUTF8(x ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("lengthUTF8", ckom.UInt64().TypeInfo(), x)
}
func CharLength(x ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("CHAR_LENGTH", ckom.UInt64().TypeInfo(), x)
}
func OctetLength(x ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("OCTET_LENGTH", ckom.UInt64().TypeInfo(), x)
}
func TrimLeft[S ~string](x ckom.Expr[S], chars ...any) ckom.Expr[S] {
	if len(chars) > 1 {
		return invalidExpr[S]("trimLeft accepts at most one character set")
	}
	args := []ckom.AnyExpr{x}
	if len(chars) == 1 {
		args = append(args, stringArg(chars[0]))
	}
	return ckom.TypedFuncExpr[S]("trimLeft", ckom.String().TypeInfo(), args...)
}
func TrimRight[S ~string](x ckom.Expr[S], chars ...any) ckom.Expr[S] {
	if len(chars) > 1 {
		return invalidExpr[S]("trimRight accepts at most one character set")
	}
	args := []ckom.AnyExpr{x}
	if len(chars) == 1 {
		args = append(args, stringArg(chars[0]))
	}
	return ckom.TypedFuncExpr[S]("trimRight", ckom.String().TypeInfo(), args...)
}
func TrimBoth[S ~string](x ckom.Expr[S], chars ...any) ckom.Expr[S] {
	if len(chars) > 1 {
		return invalidExpr[S]("trimBoth accepts at most one character set")
	}
	args := []ckom.AnyExpr{x}
	if len(chars) == 1 {
		args = append(args, stringArg(chars[0]))
	}
	return ckom.TypedFuncExpr[S]("trimBoth", ckom.String().TypeInfo(), args...)
}

func padExpr[S ~string](name string, x ckom.Expr[S], length any, pad ...any) ckom.Expr[S] {
	if len(pad) > 1 {
		return invalidExpr[S](name + " accepts at most one padding string")
	}
	n := integerExpr(length, true)
	if n == nil {
		return invalidExpr[S](name + " length must be a nonnegative integer or expression")
	}
	args := []ckom.AnyExpr{x, n}
	if len(pad) == 1 {
		args = append(args, stringArg(pad[0]))
	}
	return ckom.TypedFuncExpr[S](name, ckom.String().TypeInfo(), args...)
}

func LeftPad[S ~string](x ckom.Expr[S], length any, pad ...any) ckom.Expr[S] {
	return padExpr("leftPad", x, length, pad...)
}
func RightPad[S ~string](x ckom.Expr[S], length any, pad ...any) ckom.Expr[S] {
	return padExpr("rightPad", x, length, pad...)
}
func LeftPadUTF8[S ~string](x ckom.Expr[S], length any, pad ...any) ckom.Expr[S] {
	return padExpr("leftPadUTF8", x, length, pad...)
}
func RightPadUTF8[S ~string](x ckom.Expr[S], length any, pad ...any) ckom.Expr[S] {
	return padExpr("rightPadUTF8", x, length, pad...)
}

func Left[S ~string](x ckom.Expr[S], length any) ckom.Expr[S] {
	n := integerExpr(length, false)
	if n == nil {
		return invalidExpr[S]("left length must be an integer or expression")
	}
	return ckom.TypedFuncExpr[S]("left", ckom.String().TypeInfo(), x, n)
}
func Right[S ~string](x ckom.Expr[S], length any) ckom.Expr[S] {
	n := integerExpr(length, false)
	if n == nil {
		return invalidExpr[S]("right length must be an integer or expression")
	}
	return ckom.TypedFuncExpr[S]("right", ckom.String().TypeInfo(), x, n)
}
func LeftUTF8[S ~string](x ckom.Expr[S], length any) ckom.Expr[S] {
	n := integerExpr(length, false)
	if n == nil {
		return invalidExpr[S]("leftUTF8 length must be an integer or expression")
	}
	return ckom.TypedFuncExpr[S]("leftUTF8", ckom.String().TypeInfo(), x, n)
}
func RightUTF8[S ~string](x ckom.Expr[S], length any) ckom.Expr[S] {
	n := integerExpr(length, false)
	if n == nil {
		return invalidExpr[S]("rightUTF8 length must be an integer or expression")
	}
	return ckom.TypedFuncExpr[S]("rightUTF8", ckom.String().TypeInfo(), x, n)
}
func SubstringUTF8[S ~string](x ckom.Expr[S], offset any, length ...any) ckom.Expr[S] {
	return sliceExpr[S]("substringUTF8", x, ckom.String().TypeInfo(), offset, length)
}
func SubstringIndex[S ~string](x ckom.Expr[S], delim any, count any) ckom.Expr[S] {
	n := integerExpr(count, false)
	if n == nil {
		return invalidExpr[S]("substringIndex count must be an integer or expression")
	}
	return ckom.TypedFuncExpr[S]("substringIndex", ckom.String().TypeInfo(), x, stringArg(delim), n)
}
func SubstringIndexUTF8[S ~string](x ckom.Expr[S], delim any, count any) ckom.Expr[S] {
	n := integerExpr(count, false)
	if n == nil {
		return invalidExpr[S]("substringIndexUTF8 count must be an integer or expression")
	}
	return ckom.TypedFuncExpr[S]("substringIndexUTF8", ckom.String().TypeInfo(), x, stringArg(delim), n)
}
func ConcatAssumeInjective(args ...ckom.AnyExpr) ckom.Expr[string] {
	if len(args) == 0 {
		return invalidExpr[string]("concatAssumeInjective requires at least one argument")
	}
	return ckom.TypedFuncExpr[string]("concatAssumeInjective", ckom.String().TypeInfo(), args...)
}
func ConcatWithSeparator(sep any, args ...ckom.AnyExpr) ckom.Expr[string] {
	all := append([]ckom.AnyExpr{stringArg(sep)}, args...)
	return ckom.TypedFuncExpr[string]("concatWithSeparator", ckom.String().TypeInfo(), all...)
}
func Repeat(s any, n any) ckom.Expr[string] {
	cnt := integerExpr(n, true)
	if cnt == nil {
		return invalidExpr[string]("repeat count must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[string]("repeat", ckom.String().TypeInfo(), stringArg(s), cnt)
}
func Space(n any) ckom.Expr[string] {
	cnt := integerExpr(n, true)
	if cnt == nil {
		return invalidExpr[string]("space count must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[string]("space", ckom.String().TypeInfo(), cnt)
}
func Ascii(s any) ckom.Expr[int32] {
	return ckom.TypedFuncExpr[int32]("ascii", ckom.Int32().TypeInfo(), stringArg(s))
}
func Char(codes ...any) ckom.Expr[string] {
	if len(codes) == 0 {
		return invalidExpr[string]("char requires at least one argument")
	}
	args := make([]ckom.AnyExpr, len(codes))
	for i, c := range codes {
		args[i] = integerExpr(c, false)
		if args[i] == nil {
			return invalidExpr[string]("char arguments must be integers or expressions")
		}
	}
	return ckom.TypedFuncExpr[string]("char", ckom.String().TypeInfo(), args...)
}
func AppendTrailingCharIfAbsent(s, c any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("appendTrailingCharIfAbsent", ckom.String().TypeInfo(), stringArg(s), stringArg(c))
}

// String search, match, and counting.

func Position(haystack, needle any, startPos ...any) ckom.Expr[uint64] {
	return positionCall("position", haystack, needle, startPos)
}
func PositionCaseInsensitive(haystack, needle any, startPos ...any) ckom.Expr[uint64] {
	return positionCall("positionCaseInsensitive", haystack, needle, startPos)
}
func PositionUTF8(haystack, needle any, startPos ...any) ckom.Expr[uint64] {
	return positionCall("positionUTF8", haystack, needle, startPos)
}
func PositionCaseInsensitiveUTF8(haystack, needle any, startPos ...any) ckom.Expr[uint64] {
	return positionCall("positionCaseInsensitiveUTF8", haystack, needle, startPos)
}

// Locate finds the 1-based position of needle in haystack (emitting ClickHouse locate(needle, haystack[, startPos])).
func Locate(haystack, needle any, startPos ...any) ckom.Expr[uint64] {
	return positionCall("locate", needle, haystack, startPos)
}

func positionCall(name string, haystack, needle any, startPos []any) ckom.Expr[uint64] {
	if len(startPos) > 1 {
		return invalidExpr[uint64](name + " accepts at most one start position")
	}
	args := []ckom.AnyExpr{stringArg(haystack), stringArg(needle)}
	if len(startPos) == 1 {
		pos := integerExpr(startPos[0], true)
		if pos == nil {
			return invalidExpr[uint64](name + " start position must be a nonnegative integer or expression")
		}
		args = append(args, pos)
	}
	return ckom.TypedFuncExpr[uint64](name, ckom.UInt64().TypeInfo(), args...)
}

func StartsWith(s, prefix any) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("startsWith", ckom.Bool().TypeInfo(), stringArg(s), stringArg(prefix))
}
func EndsWith(s, suffix any) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("endsWith", ckom.Bool().TypeInfo(), stringArg(s), stringArg(suffix))
}
func HasToken(haystack, token any) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("hasToken", ckom.Bool().TypeInfo(), stringArg(haystack), stringArg(token))
}
func HasTokenCaseInsensitive(haystack, token any) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("hasTokenCaseInsensitive", ckom.Bool().TypeInfo(), stringArg(haystack), stringArg(token))
}
func CountSubstrings(haystack, needle any, startPos ...any) ckom.Expr[uint64] {
	return positionCall("countSubstrings", haystack, needle, startPos)
}
func CountSubstringsCaseInsensitive(haystack, needle any, startPos ...any) ckom.Expr[uint64] {
	return positionCall("countSubstringsCaseInsensitive", haystack, needle, startPos)
}
func CountSubstringsCaseInsensitiveUTF8(haystack, needle any, startPos ...any) ckom.Expr[uint64] {
	return positionCall("countSubstringsCaseInsensitiveUTF8", haystack, needle, startPos)
}
func CountMatches(haystack, pattern any) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("countMatches", ckom.UInt64().TypeInfo(), stringArg(haystack), stringArg(pattern))
}
func CountMatchesCaseInsensitive(haystack, pattern any) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("countMatchesCaseInsensitive", ckom.UInt64().TypeInfo(), stringArg(haystack), stringArg(pattern))
}
func MultiSearchAny(haystack ckom.AnyExpr, needles ckom.Expr[[]string]) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("multiSearchAny", ckom.Bool().TypeInfo(), haystack, needles)
}
func MultiSearchAllPositions(haystack ckom.AnyExpr, needles ckom.Expr[[]string]) ckom.Expr[[]uint64] {
	return ckom.TypedFuncExpr[[]uint64]("multiSearchAllPositions", ckom.Array(ckom.UInt64()).TypeInfo(), haystack, needles)
}
func MultiSearchFirstPosition(haystack ckom.AnyExpr, needles ckom.Expr[[]string]) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("multiSearchFirstPosition", ckom.UInt64().TypeInfo(), haystack, needles)
}
func MultiMatchAny(haystack ckom.AnyExpr, patterns ckom.Expr[[]string]) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("multiMatchAny", ckom.Bool().TypeInfo(), haystack, patterns)
}
func MultiMatchAnyIndex(haystack ckom.AnyExpr, patterns ckom.Expr[[]string]) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("multiMatchAnyIndex", ckom.UInt64().TypeInfo(), haystack, patterns)
}
func Like(haystack, pattern any) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("like", ckom.Bool().TypeInfo(), stringArg(haystack), stringArg(pattern))
}
func NotLike(haystack, pattern any) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("notLike", ckom.Bool().TypeInfo(), stringArg(haystack), stringArg(pattern))
}
func ILike(haystack, pattern any) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("ilike", ckom.Bool().TypeInfo(), stringArg(haystack), stringArg(pattern))
}
func NotILike(haystack, pattern any) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("notILike", ckom.Bool().TypeInfo(), stringArg(haystack), stringArg(pattern))
}

// Extraction and replacement.

func ExtractAll(haystack, pattern any) ckom.Expr[[]string] {
	return ckom.TypedFuncExpr[[]string]("extractAll", ckom.Array(ckom.String()).TypeInfo(), stringArg(haystack), stringArg(pattern))
}
func ExtractAllGroupsHorizontal(haystack, pattern any) ckom.Expr[[][]string] {
	return ckom.TypedFuncExpr[[][]string]("extractAllGroupsHorizontal", ckom.Array(ckom.Array(ckom.String())).TypeInfo(), stringArg(haystack), stringArg(pattern))
}
func ExtractAllGroupsVertical(haystack, pattern any) ckom.Expr[[][]string] {
	return ckom.TypedFuncExpr[[][]string]("extractAllGroupsVertical", ckom.Array(ckom.Array(ckom.String())).TypeInfo(), stringArg(haystack), stringArg(pattern))
}
func ReplaceOne(haystack, pattern, replacement any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("replaceOne", ckom.String().TypeInfo(), stringArg(haystack), stringArg(pattern), stringArg(replacement))
}
func ReplaceRegexpOne(haystack, pattern, replacement any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("replaceRegexpOne", ckom.String().TypeInfo(), stringArg(haystack), stringArg(pattern), stringArg(replacement))
}
func ReplaceRegexpAll(haystack, pattern, replacement any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("replaceRegexpAll", ckom.String().TypeInfo(), stringArg(haystack), stringArg(pattern), stringArg(replacement))
}
func RegexpQuoteMeta(s any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("regexpQuoteMeta", ckom.String().TypeInfo(), stringArg(s))
}
func Overlay(haystack, replacement any, offset any, length ...any) ckom.Expr[string] {
	return overlayCall("overlay", haystack, replacement, offset, length)
}
func OverlayUTF8(haystack, replacement any, offset any, length ...any) ckom.Expr[string] {
	return overlayCall("overlayUTF8", haystack, replacement, offset, length)
}

func overlayCall(name string, haystack, replacement, offset any, length []any) ckom.Expr[string] {
	if len(length) > 1 {
		return invalidExpr[string](name + " accepts at most one length")
	}
	off := integerExpr(offset, false)
	if off == nil {
		return invalidExpr[string](name + " offset must be an integer or expression")
	}
	args := []ckom.AnyExpr{stringArg(haystack), stringArg(replacement), off}
	if len(length) == 1 {
		n := integerExpr(length[0], true)
		if n == nil {
			return invalidExpr[string](name + " length must be a nonnegative integer or expression")
		}
		args = append(args, n)
	}
	return ckom.TypedFuncExpr[string](name, ckom.String().TypeInfo(), args...)
}

func Translate(s, from, to any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("translate", ckom.String().TypeInfo(), stringArg(s), stringArg(from), stringArg(to))
}
func TranslateUTF8(s, from, to any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("translateUTF8", ckom.String().TypeInfo(), stringArg(s), stringArg(from), stringArg(to))
}

// Splitting, joining, formatting, similarity, and text encoding.

func SplitByChar(sep, s any, maxSubstrings ...any) ckom.Expr[[]string] {
	return splitCall("splitByChar", sep, s, maxSubstrings)
}
func SplitByString(sep, s any, maxSubstrings ...any) ckom.Expr[[]string] {
	return splitCall("splitByString", sep, s, maxSubstrings)
}
func SplitByRegexp(pattern, s any, maxSubstrings ...any) ckom.Expr[[]string] {
	return splitCall("splitByRegexp", pattern, s, maxSubstrings)
}

func splitCall(name string, sep, s any, maxSubstrings []any) ckom.Expr[[]string] {
	if len(maxSubstrings) > 1 {
		return invalidExpr[[]string](name + " accepts at most one maxSubstrings argument")
	}
	args := []ckom.AnyExpr{stringArg(sep), stringArg(s)}
	if len(maxSubstrings) == 1 {
		n := integerExpr(maxSubstrings[0], true)
		if n == nil {
			return invalidExpr[[]string](name + " maxSubstrings must be a nonnegative integer or expression")
		}
		args = append(args, n)
	}
	return ckom.TypedFuncExpr[[]string](name, ckom.Array(ckom.String()).TypeInfo(), args...)
}

func SplitByWhitespace(s any) ckom.Expr[[]string] {
	return ckom.TypedFuncExpr[[]string]("splitByWhitespace", ckom.Array(ckom.String()).TypeInfo(), stringArg(s))
}
func SplitByNonAlpha(s any) ckom.Expr[[]string] {
	return ckom.TypedFuncExpr[[]string]("splitByNonAlpha", ckom.Array(ckom.String()).TypeInfo(), stringArg(s))
}
func AlphaTokens(s any, maxSubstrings ...any) ckom.Expr[[]string] {
	if len(maxSubstrings) > 1 {
		return invalidExpr[[]string]("alphaTokens accepts at most one maxSubstrings argument")
	}
	args := []ckom.AnyExpr{stringArg(s)}
	if len(maxSubstrings) == 1 {
		n := integerExpr(maxSubstrings[0], true)
		if n == nil {
			return invalidExpr[[]string]("alphaTokens maxSubstrings must be a nonnegative integer or expression")
		}
		args = append(args, n)
	}
	return ckom.TypedFuncExpr[[]string]("alphaTokens", ckom.Array(ckom.String()).TypeInfo(), args...)
}
func ArrayStringConcat(arr ckom.AnyExpr, sep ...any) ckom.Expr[string] {
	if len(sep) > 1 {
		return invalidExpr[string]("arrayStringConcat accepts at most one separator")
	}
	args := []ckom.AnyExpr{arr}
	if len(sep) == 1 {
		args = append(args, stringArg(sep[0]))
	}
	return ckom.TypedFuncExpr[string]("arrayStringConcat", ckom.String().TypeInfo(), args...)
}
func Ngrams(s any, n any) ckom.Expr[[]string] {
	cnt := integerExpr(n, true)
	if cnt == nil {
		return invalidExpr[[]string]("ngrams length must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[[]string]("ngrams", ckom.Array(ckom.String()).TypeInfo(), stringArg(s), cnt)
}
func Tokens(s any) ckom.Expr[[]string] {
	return ckom.TypedFuncExpr[[]string]("tokens", ckom.Array(ckom.String()).TypeInfo(), stringArg(s))
}
func FormatString(pattern any, args ...ckom.AnyExpr) ckom.Expr[string] {
	all := append([]ckom.AnyExpr{stringArg(pattern)}, args...)
	return ckom.TypedFuncExpr[string]("format", ckom.String().TypeInfo(), all...)
}
func Printf(pattern any, args ...ckom.AnyExpr) ckom.Expr[string] {
	all := append([]ckom.AnyExpr{stringArg(pattern)}, args...)
	return ckom.TypedFuncExpr[string]("printf", ckom.String().TypeInfo(), all...)
}
func EditDistance(a, b any) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("editDistance", ckom.UInt64().TypeInfo(), stringArg(a), stringArg(b))
}
func DamerauLevenshteinDistance(a, b any) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("damerauLevenshteinDistance", ckom.UInt64().TypeInfo(), stringArg(a), stringArg(b))
}
func JaroSimilarity(a, b any) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("jaroSimilarity", ckom.Float64().TypeInfo(), stringArg(a), stringArg(b))
}
func JaroWinklerSimilarity(a, b any) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("jaroWinklerSimilarity", ckom.Float64().TypeInfo(), stringArg(a), stringArg(b))
}
func Soundex(s any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("soundex", ckom.String().TypeInfo(), stringArg(s))
}
func EncodeXMLComponent(s any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("encodeXMLComponent", ckom.String().TypeInfo(), stringArg(s))
}
func DecodeXMLComponent(s any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("decodeXMLComponent", ckom.String().TypeInfo(), stringArg(s))
}
func DecodeHTMLComponent(s any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("decodeHTMLComponent", ckom.String().TypeInfo(), stringArg(s))
}
func EncodeQuotedPrintable(s any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("encodeQuotedPrintable", ckom.String().TypeInfo(), stringArg(s))
}
func DecodeQuotedPrintable(s any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("decodeQuotedPrintable", ckom.String().TypeInfo(), stringArg(s))
}
func PunycodeEncode(s any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("punycodeEncode", ckom.String().TypeInfo(), stringArg(s))
}
func PunycodeDecode(s any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("punycodeDecode", ckom.String().TypeInfo(), stringArg(s))
}
