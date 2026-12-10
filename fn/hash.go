package fn

import (
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

// Cryptographic and non-cryptographic hashes.

func HalfMD5(args ...ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("halfMD5", ckom.UInt64().TypeInfo(), args...)
}
func MD4(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("MD4", ckom.FixedString(16).TypeInfo(), x)
}
func MD5(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("MD5", ckom.FixedString(16).TypeInfo(), x)
}
func SHA1(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("SHA1", ckom.FixedString(20).TypeInfo(), x)
}
func SHA224(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("SHA224", ckom.FixedString(28).TypeInfo(), x)
}
func SHA256(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("SHA256", ckom.FixedString(32).TypeInfo(), x)
}
func SHA384(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("SHA384", ckom.FixedString(48).TypeInfo(), x)
}
func SHA512(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("SHA512", ckom.FixedString(64).TypeInfo(), x)
}
func SHA512_256(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("SHA512_256", ckom.FixedString(32).TypeInfo(), x)
}
func BLAKE3(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("BLAKE3", ckom.FixedString(32).TypeInfo(), x)
}
func RIPEMD160(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("RIPEMD160", ckom.FixedString(20).TypeInfo(), x)
}
func SipHash64(args ...ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("sipHash64", ckom.UInt64().TypeInfo(), args...)
}
func SipHash64Keyed(key, args ckom.AnyExpr, more ...ckom.AnyExpr) ckom.Expr[uint64] {
	all := append([]ckom.AnyExpr{key, args}, more...)
	return ckom.TypedFuncExpr[uint64]("sipHash64Keyed", ckom.UInt64().TypeInfo(), all...)
}
func SipHash128(args ...ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("sipHash128", ckom.FixedString(16).TypeInfo(), args...)
}
func SipHash128Keyed(key, args ckom.AnyExpr, more ...ckom.AnyExpr) ckom.Expr[string] {
	all := append([]ckom.AnyExpr{key, args}, more...)
	return ckom.TypedFuncExpr[string]("sipHash128Keyed", ckom.FixedString(16).TypeInfo(), all...)
}
func SipHash128Reference(args ...ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("sipHash128Reference", ckom.FixedString(16).TypeInfo(), args...)
}
func FarmFingerprint64(args ...ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("farmFingerprint64", ckom.UInt64().TypeInfo(), args...)
}
func FarmHash64(args ...ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("farmHash64", ckom.UInt64().TypeInfo(), args...)
}
func JavaHash(x ckom.AnyExpr) ckom.Expr[int32] {
	return ckom.TypedFuncExpr[int32]("javaHash", ckom.Int32().TypeInfo(), x)
}
func JavaHashUTF16LE(x ckom.AnyExpr) ckom.Expr[int32] {
	return ckom.TypedFuncExpr[int32]("javaHashUTF16LE", ckom.Int32().TypeInfo(), x)
}
func HiveHash(x ckom.AnyExpr) ckom.Expr[int32] {
	return ckom.TypedFuncExpr[int32]("hiveHash", ckom.Int32().TypeInfo(), x)
}
func MetroHash64(args ...ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("metroHash64", ckom.UInt64().TypeInfo(), args...)
}
func URLHash(url ckom.AnyExpr, depth ...any) ckom.Expr[uint64] {
	if len(depth) > 1 {
		return invalidExpr[uint64]("URLHash accepts at most one depth")
	}
	args := []ckom.AnyExpr{url}
	if len(depth) == 1 {
		n := integerExpr(depth[0], true)
		if n == nil {
			return invalidExpr[uint64]("URLHash depth must be a nonnegative integer or expression")
		}
		args = append(args, n)
	}
	return ckom.TypedFuncExpr[uint64]("URLHash", ckom.UInt64().TypeInfo(), args...)
}
func MurmurHash2_32(args ...ckom.AnyExpr) ckom.Expr[uint32] {
	return ckom.TypedFuncExpr[uint32]("murmurHash2_32", ckom.UInt32().TypeInfo(), args...)
}
func MurmurHash2_64(args ...ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("murmurHash2_64", ckom.UInt64().TypeInfo(), args...)
}
func MurmurHash3_32(args ...ckom.AnyExpr) ckom.Expr[uint32] {
	return ckom.TypedFuncExpr[uint32]("murmurHash3_32", ckom.UInt32().TypeInfo(), args...)
}
func MurmurHash3_64(args ...ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("murmurHash3_64", ckom.UInt64().TypeInfo(), args...)
}
func MurmurHash3_128(args ...ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("murmurHash3_128", ckom.FixedString(16).TypeInfo(), args...)
}
func XxHash32(args ...ckom.AnyExpr) ckom.Expr[uint32] {
	return ckom.TypedFuncExpr[uint32]("xxHash32", ckom.UInt32().TypeInfo(), args...)
}
func XxHash64(args ...ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("xxHash64", ckom.UInt64().TypeInfo(), args...)
}
func XXH3(args ...ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("xxh3", ckom.UInt64().TypeInfo(), args...)
}
func WyHash64(args ...ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("wyHash64", ckom.UInt64().TypeInfo(), args...)
}
func CRC32(x ckom.AnyExpr) ckom.Expr[uint32] {
	return ckom.TypedFuncExpr[uint32]("CRC32", ckom.UInt32().TypeInfo(), x)
}
func CRC32IEEE(x ckom.AnyExpr) ckom.Expr[uint32] {
	return ckom.TypedFuncExpr[uint32]("CRC32IEEE", ckom.UInt32().TypeInfo(), x)
}
func CRC64(x ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("CRC64", ckom.UInt64().TypeInfo(), x)
}
func IntHash32(x ckom.AnyExpr) ckom.Expr[uint32] {
	return ckom.TypedFuncExpr[uint32]("intHash32", ckom.UInt32().TypeInfo(), x)
}
func IntHash64(x ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("intHash64", ckom.UInt64().TypeInfo(), x)
}
func GccMurmurHash(args ...ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("gccMurmurHash", ckom.UInt64().TypeInfo(), args...)
}

// HMAC and encryption.

func HMAC(algo, message, key any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("HMAC", ckom.String().TypeInfo(), stringArg(algo), stringArg(message), stringArg(key))
}
func Encrypt(mode, plaintext, key any, ivAndAad ...any) ckom.Expr[string] {
	args := []ckom.AnyExpr{stringArg(mode), stringArg(plaintext), stringArg(key)}
	for _, extra := range ivAndAad {
		args = append(args, stringArg(extra))
	}
	return ckom.TypedFuncExpr[string]("encrypt", ckom.String().TypeInfo(), args...)
}
func Decrypt(mode, ciphertext, key any, ivAndAad ...any) ckom.Expr[string] {
	args := []ckom.AnyExpr{stringArg(mode), stringArg(ciphertext), stringArg(key)}
	for _, extra := range ivAndAad {
		args = append(args, stringArg(extra))
	}
	return ckom.TypedFuncExpr[string]("decrypt", ckom.String().TypeInfo(), args...)
}
func TryDecrypt(mode, ciphertext, key any, ivAndAad ...any) ckom.NullableExpr[string] {
	args := []ckom.AnyExpr{stringArg(mode), stringArg(ciphertext), stringArg(key)}
	for _, extra := range ivAndAad {
		args = append(args, stringArg(extra))
	}
	return ckom.TypedFuncExpr[cktype.Option[string]]("tryDecrypt", ckom.Nullable(ckom.String()).TypeInfo(), args...)
}
func AESEncryptMySQL(mode, plaintext, key any, iv ...any) ckom.Expr[string] {
	args := []ckom.AnyExpr{stringArg(mode), stringArg(plaintext), stringArg(key)}
	for _, extra := range iv {
		args = append(args, stringArg(extra))
	}
	return ckom.TypedFuncExpr[string]("aes_encrypt_mysql", ckom.String().TypeInfo(), args...)
}
func AESDecryptMySQL(mode, ciphertext, key any, iv ...any) ckom.Expr[string] {
	args := []ckom.AnyExpr{stringArg(mode), stringArg(ciphertext), stringArg(key)}
	for _, extra := range iv {
		args = append(args, stringArg(extra))
	}
	return ckom.TypedFuncExpr[string]("aes_decrypt_mysql", ckom.String().TypeInfo(), args...)
}

// UUID, ULID, and Snowflake ID functions.

func GenerateUUIDv4(args ...ckom.AnyExpr) ckom.Expr[cktype.UUID] {
	return ckom.TypedFuncExpr[cktype.UUID]("generateUUIDv4", ckom.UUID().TypeInfo(), args...)
}
func GenerateUUIDv7(args ...ckom.AnyExpr) ckom.Expr[cktype.UUID] {
	return ckom.TypedFuncExpr[cktype.UUID]("generateUUIDv7", ckom.UUID().TypeInfo(), args...)
}
func ToUUID(s any) ckom.Expr[cktype.UUID] {
	return ckom.TypedFuncExpr[cktype.UUID]("toUUID", ckom.UUID().TypeInfo(), stringArg(s))
}
func UUIDStringToNum(s any, variant ...any) ckom.Expr[string] {
	args := []ckom.AnyExpr{stringArg(s)}
	if len(variant) > 1 {
		return invalidExpr[string]("UUIDStringToNum accepts at most one variant")
	}
	if len(variant) == 1 {
		v := integerExpr(variant[0], true)
		if v == nil {
			return invalidExpr[string]("UUIDStringToNum variant must be a nonnegative integer or expression")
		}
		args = append(args, v)
	}
	return ckom.TypedFuncExpr[string]("UUIDStringToNum", ckom.FixedString(16).TypeInfo(), args...)
}
func UUIDNumToString(x ckom.AnyExpr, variant ...any) ckom.Expr[string] {
	args := []ckom.AnyExpr{x}
	if len(variant) > 1 {
		return invalidExpr[string]("UUIDNumToString accepts at most one variant")
	}
	if len(variant) == 1 {
		v := integerExpr(variant[0], true)
		if v == nil {
			return invalidExpr[string]("UUIDNumToString variant must be a nonnegative integer or expression")
		}
		args = append(args, v)
	}
	return ckom.TypedFuncExpr[string]("UUIDNumToString", ckom.String().TypeInfo(), args...)
}
func UUIDv7ToDateTime(u ckom.Expr[cktype.UUID], tz ...string) ckom.Expr[cktype.DateTime64] {
	return dateCall("UUIDv7ToDateTime", ckom.DateTime64(3, tz...), tz, u)
}
func GenerateULID(args ...ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("generateULID", ckom.String().TypeInfo(), args...)
}
func ULIDStringToDateTime(s any, tz ...string) ckom.Expr[cktype.DateTime64] {
	return dateCall("ULIDStringToDateTime", ckom.DateTime64(3, tz...), tz, stringArg(s))
}
func GenerateSnowflakeID(args ...ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("generateSnowflakeID", ckom.UInt64().TypeInfo(), args...)
}
func SnowflakeIDToDateTime(id ckom.AnyExpr, tz ...string) ckom.Expr[time.Time] {
	return dateCall("snowflakeIDToDateTime", ckom.DateTime(tz...), tz, id)
}
func SnowflakeIDToDateTime64(id ckom.AnyExpr, tz ...string) ckom.Expr[cktype.DateTime64] {
	return dateCall("snowflakeIDToDateTime64", ckom.DateTime64(3, tz...), tz, id)
}
func DateTimeToSnowflakeID(dt ckom.Expr[time.Time]) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("dateTimeToSnowflakeID", ckom.UInt64().TypeInfo(), dt)
}
func DateTime64ToSnowflakeID(dt ckom.Expr[cktype.DateTime64]) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("dateTime64ToSnowflakeID", ckom.UInt64().TypeInfo(), dt)
}

// Binary, base, hex, and URL encodings.

func Hex(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("hex", ckom.String().TypeInfo(), x)
}
func Unhex(x any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("unhex", ckom.String().TypeInfo(), stringArg(x))
}
func Base64Encode(x any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("base64Encode", ckom.String().TypeInfo(), stringArg(x))
}
func Base64Decode(x any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("base64Decode", ckom.String().TypeInfo(), stringArg(x))
}
func TryBase64Decode(x any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("tryBase64Decode", ckom.String().TypeInfo(), stringArg(x))
}
func Base64URLEncode(x any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("base64URLEncode", ckom.String().TypeInfo(), stringArg(x))
}
func Base64URLDecode(x any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("base64URLDecode", ckom.String().TypeInfo(), stringArg(x))
}
func Base58Encode(x any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("base58Encode", ckom.String().TypeInfo(), stringArg(x))
}
func Base58Decode(x any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("base58Decode", ckom.String().TypeInfo(), stringArg(x))
}
func Base32Encode(x any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("base32Encode", ckom.String().TypeInfo(), stringArg(x))
}
func Base32Decode(x any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("base32Decode", ckom.String().TypeInfo(), stringArg(x))
}
func Bin(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("bin", ckom.String().TypeInfo(), x)
}
func Unbin(x any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("unbin", ckom.String().TypeInfo(), stringArg(x))
}
func EncodeURLComponent(x any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("encodeURLComponent", ckom.String().TypeInfo(), stringArg(x))
}
func DecodeURLComponent(x any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("decodeURLComponent", ckom.String().TypeInfo(), stringArg(x))
}
func EncodeURLFormComponent(x any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("encodeURLFormComponent", ckom.String().TypeInfo(), stringArg(x))
}
func DecodeURLFormComponent(x any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("decodeURLFormComponent", ckom.String().TypeInfo(), stringArg(x))
}
func Bech32Encode(hrp, data any, witness ...any) ckom.Expr[string] {
	args := []ckom.AnyExpr{stringArg(hrp), stringArg(data)}
	if len(witness) > 1 {
		return invalidExpr[string]("bech32Encode accepts at most one witness version")
	}
	if len(witness) == 1 {
		w := integerExpr(witness[0], true)
		if w == nil {
			return invalidExpr[string]("bech32Encode witness version must be a nonnegative integer or expression")
		}
		args = append(args, w)
	}
	return ckom.TypedFuncExpr[string]("bech32Encode", ckom.String().TypeInfo(), args...)
}
func Bech32Decode(s any) ckom.Expr[ckom.Pair[string, string]] {
	return ckom.TypedFuncExpr[ckom.Pair[string, string]]("bech32Decode", ckom.Tuple2(ckom.String(), ckom.String()).TypeInfo(), stringArg(s))
}
