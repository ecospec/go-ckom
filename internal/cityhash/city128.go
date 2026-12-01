/*
Copyright (c) 2018 tenfy
Copyright (c) 2011 Google, Inc.

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
*/

// Modified from github.com/go-faster/city at
// 558942b0ebab5336bf2c81345d08de71d0d1a656, implementing Google CityHash 1.0.2
// as distributed in ClickHouse/ClickHouse's contrib/cityhash102 at
// 73303f6ec5c3d10cea4b4b758a7309f65b5e2a77.
// Origins: ch_128.go:5-158, ch_64.go:8-12,53-72, 64.go:16-37,99-122,
// 32.go:5-10,25-27, and 128.go:7-11,35-47. Extracted the ClickHouse 128-bit path,
// renamed CH128Seed to CH128WithSeed, consolidated the Murmur loop, used
// math/bits for rotation, and added little-endian U128 formatting.

// Package cityhash implements ClickHouse's CityHash128 v1.0.2 checksum.
package cityhash

import (
	"encoding/binary"
	"encoding/hex"
	"math/bits"
)

// Some primes between 2^63 and 2^64 for various uses.
const (
	k0 uint64 = 0xc3a5c85c97cb3127
	k1 uint64 = 0xb492b66fbe98f273
	k2 uint64 = 0x9ae16a3b2f90404f
)

// U128 is uint128.
type U128 struct {
	Low  uint64 // first 64 bits
	High uint64 // last 64 bits
}

// AppendLittleEndian appends the low and high words in ClickHouse wire order.
func (u U128) AppendLittleEndian(dst []byte) []byte {
	dst = binary.LittleEndian.AppendUint64(dst, u.Low)
	return binary.LittleEndian.AppendUint64(dst, u.High)
}

func (u U128) Bytes() [16]byte {
	var buf [16]byte
	u.AppendLittleEndian(buf[:0])
	return buf
}

// String returns the lowercase hexadecimal checksum in wire order.
func (u U128) String() string {
	b := u.Bytes()
	return hex.EncodeToString(b[:])
}

// A subroutine for CH128(). Returns a decent 128-bit hash for strings
// of any length representable in signed long. Based on City and Murmur.
func chMurmur(s []byte, seed U128) U128 {
	length := len(s)
	a := seed.Low
	b := seed.High
	c := uint64(0)
	d := uint64(0)
	if len(s) <= 16 { // length <= 16
		a = shiftMix(a*k1) * k1
		c = b*k1 + ch0to16(s, length)

		if length >= 8 {
			d = shiftMix(a + binary.LittleEndian.Uint64(s))
		} else {
			d = shiftMix(a + c)
		}
	} else { // length > 16
		c = ch16(binary.LittleEndian.Uint64(s[length-8:])+k1, a)
		d = ch16(b+uint64(length), c+binary.LittleEndian.Uint64(s[length-16:]))
		a += d

		for remaining := length; remaining > 16; remaining -= 16 {
			a ^= shiftMix(binary.LittleEndian.Uint64(s)*k1) * k1
			a *= k1
			b ^= a
			c ^= shiftMix(binary.LittleEndian.Uint64(s[8:])*k1) * k1
			c *= k1
			d ^= c
			s = s[16:]
		}
	}
	a = ch16(a, c)
	b = ch16(d, b)
	return U128{a ^ b, ch16(b, a)}
}

// CH128 returns 128-bit ClickHouse CityHash.
func CH128(s []byte) U128 {
	if len(s) >= 16 {
		return CH128WithSeed(s[16:], U128{
			Low:  binary.LittleEndian.Uint64(s[0:8:8]) ^ k3,
			High: binary.LittleEndian.Uint64(s[8 : 8+8 : 8+8]),
		})
	}
	if len(s) >= 8 {
		l := uint64(len(s))
		return CH128WithSeed(nil, U128{
			Low:  binary.LittleEndian.Uint64(s) ^ (l * k0),
			High: binary.LittleEndian.Uint64(s[l-8:]) ^ k1,
		})
	}
	return CH128WithSeed(s, U128{Low: k0, High: k1})
}

// CH128WithSeed returns 128-bit seeded ClickHouse CityHash.
func CH128WithSeed(s []byte, seed U128) U128 {
	if len(s) < 128 {
		return chMurmur(s, seed)
	}

	// Saving initial input for tail hashing.
	t := s

	// We expect len >= 128 to be the common case. Keep 56 bytes of state:
	// v, w, x, y and z.
	var v, w U128
	x := seed.Low
	y := seed.High
	z := uint64(len(s)) * k1

	{
		subSlice := (*[96]byte)(s[0:])
		v.Low = rot64(y^k1, 49)*k1 + binary.LittleEndian.Uint64(subSlice[0:])
		v.High = rot64(v.Low, 42)*k1 + binary.LittleEndian.Uint64(subSlice[8:])
		w.Low = rot64(y+z, 35)*k1 + x
		w.High = rot64(x+binary.LittleEndian.Uint64(subSlice[88:]), 53) * k1
	}

	// This is the same inner loop as CH64(), manually unrolled.
	for len(s) >= 128 {
		// Roll 1.
		{
			x = rot64(x+y+v.Low+binary.LittleEndian.Uint64(s[16:16+8:16+8]), 37) * k1
			y = rot64(y+v.High+binary.LittleEndian.Uint64(s[48:48+8:48+8]), 42) * k1

			x ^= w.High
			y ^= v.Low

			z = rot64(z^w.Low, 33)
			v = weakHash32SeedsByte(s, v.High*k1, x+w.Low)
			w = weakHash32SeedsByte(s[32:], z+w.High, y)
			z, x = x, z
		}

		// Roll 2.
		{
			const offset = 64
			x = rot64(x+y+v.Low+binary.LittleEndian.Uint64(s[offset+16:offset+16+8:offset+16+8]), 37) * k1
			y = rot64(y+v.High+binary.LittleEndian.Uint64(s[offset+48:offset+48+8:offset+48+8]), 42) * k1
			x ^= w.High
			y ^= v.Low

			z = rot64(z^w.Low, 33)
			v = weakHash32SeedsByte(s[offset:], v.High*k1, x+w.Low)
			w = weakHash32SeedsByte(s[offset+32:], z+w.High, y)
			z, x = x, z
		}
		s = s[128:]
	}

	y += rot64(w.Low, 37)*k0 + z
	x += rot64(v.Low+z, 49) * k0

	// If 0 < length < 128, hash up to 4 chunks of 32 bytes each from the end of s.
	for i := 0; i < len(s); {
		i += 32
		y = rot64(y-x, 42)*k0 + v.High
		w.Low += binary.LittleEndian.Uint64(t[len(t)-i+16:])
		x = rot64(x, 49)*k0 + w.Low
		w.Low += v.Low
		v = weakHash32SeedsByte(t[len(t)-i:], v.Low, v.High)
	}

	// At this point our 48 bytes of state should contain more than
	// enough information for a strong 128-bit hash.  We use two
	// different 48-byte-to-8-byte hashes to get a 16-byte final result.
	x = ch16(x, v.Low)
	y = ch16(y, w.Low)

	return U128{
		Low:  ch16(x+v.High, w.High) + y,
		High: ch16(x+w.High, y+v.High),
	}
}

const k3 uint64 = 0xc949d7c7509e6557

func ch16(u, v uint64) uint64 {
	return hash128to64(U128{u, v})
}
func ch0to16(s []byte, length int) uint64 {
	if length > 8 {
		a := binary.LittleEndian.Uint64(s)
		b := binary.LittleEndian.Uint64(s[length-8:])
		return ch16(a, rot64(b+uint64(length), uint(length))) ^ b
	}
	if length >= 4 {
		a := uint64(fetch32(s))
		return ch16(uint64(length)+(a<<3), uint64(fetch32(s[length-4:])))
	}
	if length > 0 {
		a := s[0]
		b := s[length>>1]
		c := s[length-1]
		y := uint32(a) + (uint32(b) << 8)
		z := uint32(length) + (uint32(c) << 2)
		return shiftMix(uint64(y)*k2^uint64(z)*k3) * k2
	}
	return k2
}

// Bitwise right rotate.
func rot64(val uint64, shift uint) uint64 {
	return bits.RotateLeft64(val, -int(shift))
}

func shiftMix(val uint64) uint64 {
	return val ^ (val >> 47)
}

func hash128to64(x U128) uint64 {
	const mul = uint64(0x9ddfea08eb382d69)
	a := (x.Low ^ x.High) * mul
	a ^= a >> 47
	b := (x.High ^ a) * mul
	b ^= b >> 47
	b *= mul
	return b
}

// Return a 16-byte hash of four 64-bit words.
// callers do best to use "random-looking" values for a and b.
func weakHash32Seeds(w, x, y, z, a, b uint64) U128 {
	a += w
	b = rot64(b+a+z, 21)
	c := a
	a += x
	a += y
	b += rot64(a, 44)
	return U128{a + z, b + c}
}

// Return a 16-byte hash for s[0] ... s[31], a, and b. Quick and dirty.
func weakHash32SeedsByte(s []byte, a, b uint64) U128 {
	_ = s[31]
	return weakHash32Seeds(
		binary.LittleEndian.Uint64(s[0:0+8:0+8]),
		binary.LittleEndian.Uint64(s[8:8+8:8+8]),
		binary.LittleEndian.Uint64(s[16:16+8:16+8]),
		binary.LittleEndian.Uint64(s[24:24+8:24+8]),
		a,
		b,
	)
}

func fetch32(p []byte) uint32 {
	return binary.LittleEndian.Uint32(p)
}
