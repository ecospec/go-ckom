/*
Copyright (c) 2015, Pierre Curto
All rights reserved.

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are met:

* Redistributions of source code must retain the above copyright notice, this
  list of conditions and the following disclaimer.

* Redistributions in binary form must reproduce the above copyright notice,
  this list of conditions and the following disclaimer in the documentation
  and/or other materials provided with the distribution.

* Neither the name of xxHash nor the names of its
  contributors may be used to endorse or promote products derived from
  this software without specific prior written permission.

THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS "AS IS"
AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE
IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE ARE
DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT HOLDER OR CONTRIBUTORS BE LIABLE
FOR ANY DIRECT, INDIRECT, INCIDENTAL, SPECIAL, EXEMPLARY, OR CONSEQUENTIAL
DAMAGES (INCLUDING, BUT NOT LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR
SERVICES; LOSS OF USE, DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER
CAUSED AND ON ANY THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY,
OR TORT (INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.
*/

// Modified from github.com/pierrec/lz4/v4 at b6487568afcf0614ab00488499ab2a3af1e32c89.
// Origins: internal/lz4block/block.go:1-305, load_other.go:5-15, and
// internal/lz4errors/errors.go:3-8. Extracted the fast, independent compressor,
// retained only standard-library loads and the block error, removed dictionary,
// HC, ccompat, assembly, and unsafe paths, and added overflow and bounds checks.

// Package lz4block encodes and decodes independent raw LZ4 blocks.
package lz4block

import (
	"encoding/binary"
	"errors"
	"math"
	"math/bits"
	"sync"
)

const (
	minMatch = 4
	winSize  = 1 << 16
	winMask  = winSize - 1
	hashLog  = 16
	htSize   = 1 << hashLog
	mfLimit  = 10 + minMatch // The last match cannot start in the final 14 bytes.
)

// blockHash hashes the lower 6 bytes into a value < htSize.
func blockHash(x uint64) uint32 {
	const prime6bytes = 227718039650203
	return uint32(((x << (64 - 48)) * prime6bytes) >> (64 - hashLog))
}

// ErrInvalidSourceShortBuffer indicates malformed input or an undersized destination.
var ErrInvalidSourceShortBuffer = errors.New("lz4: invalid source or destination buffer too short")

// CompressBlockBound returns the maximum size of a compressed block, or -1
// when n is negative or the bound does not fit an int.
func CompressBlockBound(n int) int {
	if n < 0 || n > math.MaxInt-n/255-16 {
		return -1
	}
	return n + n/255 + 16
}

// Compressor reuses its match table across independent raw blocks.
// A Compressor is ready to use at its zero value and is not safe for concurrent use.
type Compressor struct {
	table [htSize]uint16      // Low 16 bits of a position, interpreted relative to the current window.
	inUse [htSize / 32]uint32 // Occupancy bitmap allows resetting without clearing table.
}

// get returns the position of a presumptive match for the hash h.
// The match may be a false positive due to a hash collision or an old entry.
// If si < winSize, the return value may be negative.
func (c *Compressor) get(h uint32, si int) int {
	h &= htSize - 1
	i := 0
	if c.inUse[h/32]&(1<<(h%32)) != 0 {
		i = int(c.table[h])
	}
	i += si &^ winMask
	if i >= si {
		// Try previous 64kiB block (negative when in first block).
		i -= winSize
	}
	return i
}

func (c *Compressor) put(h uint32, si int) {
	h &= htSize - 1
	c.table[h] = uint16(si)
	c.inUse[h/32] |= 1 << (h % 32)
}

// Reset clears the reusable match table.
func (c *Compressor) Reset() { clear(c.inUse[:]) }

var compressorPool = sync.Pool{New: func() any { return new(Compressor) }}

// CompressBlock compresses one independent block using a pooled Compressor.
func CompressBlock(src, dst []byte) (int, error) {
	c := compressorPool.Get().(*Compressor)
	n, err := c.CompressBlock(src, dst)
	compressorPool.Put(c)
	return n, err
}

// CompressBlock writes a raw LZ4 block to dst. A destination of at least
// CompressBlockBound(len(src)) bytes guarantees space, including for a
// literal-only block. With a smaller destination, (0, nil) means incompressible.
func (c *Compressor) CompressBlock(src, dst []byte) (int, error) {
	c.Reset()
	bound := CompressBlockBound(len(src))
	if bound < 0 {
		return 0, ErrInvalidSourceShortBuffer
	}
	shortDst := len(dst) < bound
	const adaptSkipLog = 7
	var si, di, anchor int
	sn := len(src) - mfLimit
	for si < sn {
		match := binary.LittleEndian.Uint64(src[si : si+8])
		h := blockHash(match)
		h2 := blockHash(match >> 8)

		// We check a match at s, s+1 and s+2 and pick the first one we get.
		// Checking 3 only requires us to load the source one.
		ref := c.get(h, si)
		ref2 := c.get(h2, si+1)
		c.put(h, si)
		c.put(h2, si+1)

		offset := si - ref

		if !validMatch(src, ref, offset, uint32(match)) {
			// No match. Start calculating another hash.
			// The processor can usually do this out-of-order.
			h = blockHash(match >> 16)
			ref3 := c.get(h, si+2)

			// Check the second match at si+1
			si += 1
			offset = si - ref2

			if !validMatch(src, ref2, offset, uint32(match>>8)) {
				// No match. Check the third match at si+2
				si += 1
				offset = si - ref3
				c.put(h, si)

				if !validMatch(src, ref3, offset, uint32(match>>16)) {
					// Skip one extra byte (at si+3) before we check 3 matches again.
					si += min(sn-si, 2+(si-anchor)>>adaptSkipLog)
					continue
				}
			}
		}

		// Match found.
		lLen := si - anchor // Literal length.
		// We already matched 4 bytes.
		mLen := minMatch

		// Extend backwards if we can, reducing literals.
		tOff := si - offset - 1
		for lLen > 0 && tOff >= 0 && src[si-1] == src[tOff] {
			si--
			tOff--
			lLen--
			mLen++
		}

		// Add the match length, so we continue search at the end.
		// Use mLen to store the offset base.
		si, mLen = si+mLen, si+minMatch

		// Find the longest match by looking by batches of 8 bytes.
		for si+8 <= sn {
			x := binary.LittleEndian.Uint64(src[si:si+8]) ^ binary.LittleEndian.Uint64(src[si-offset:si-offset+8])
			if x == 0 {
				si += 8
			} else {
				// Stop is first non-zero byte.
				si += bits.TrailingZeros64(x) >> 3
				break
			}
		}

		mLen = si - mLen
		if di >= len(dst) {
			return 0, ErrInvalidSourceShortBuffer
		}
		dst[di] = byte(min(mLen, 15)) | byte(min(lLen, 15)<<4)
		var ok bool
		di, ok = writeLength(dst, di+1, lLen)
		if !ok {
			return 0, ErrInvalidSourceShortBuffer
		}

		// Literals.
		if lLen > len(dst)-di {
			return 0, ErrInvalidSourceShortBuffer
		}
		copy(dst[di:di+lLen], src[anchor:anchor+lLen])
		di += lLen
		anchor = si

		// Encode offset.
		if len(dst)-di < 2 {
			return 0, ErrInvalidSourceShortBuffer
		}
		binary.LittleEndian.PutUint16(dst[di:di+2], uint16(offset))
		di += 2

		di, ok = writeLength(dst, di, mLen)
		if !ok {
			return 0, ErrInvalidSourceShortBuffer
		}
		// Check if we can load next values.
		if si >= sn {
			break
		}
		// Hash match end-2
		h = blockHash(binary.LittleEndian.Uint64(src[si-2 : si+6]))
		c.put(h, si-2)
	}

	if shortDst && anchor == 0 {
		// Incompressible.
		return 0, nil
	}

	// Last literals.
	if di >= len(dst) {
		return 0, ErrInvalidSourceShortBuffer
	}
	dst[di] = byte(min(len(src)-anchor, 15) << 4)
	di, ok := writeLength(dst, di+1, len(src)-anchor)
	if !ok {
		return 0, ErrInvalidSourceShortBuffer
	}

	// Write the last literals.
	if shortDst && di >= anchor {
		// Incompressible.
		return 0, nil
	}
	if len(src)-anchor > len(dst)-di {
		return 0, ErrInvalidSourceShortBuffer
	}
	di += copy(dst[di:], src[anchor:])
	return di, nil
}

func validMatch(src []byte, pos, offset int, sample uint32) bool {
	return offset > 0 && offset < winSize && sample == binary.LittleEndian.Uint32(src[pos:])
}

// writeLength emits the LZ4 extension for a saturated token nibble.
func writeLength(dst []byte, pos, length int) (int, bool) {
	if length < 15 {
		return pos, true
	}
	length -= 15
	if length/255 >= len(dst)-pos {
		return 0, false
	}
	for ; length >= 255; length -= 255 {
		dst[pos] = 255
		pos++
	}
	dst[pos] = byte(length)
	return pos + 1, true
}
