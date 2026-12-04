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
// Origins: internal/lz4block/block.go:45-53, decode_go.go:10-130,
// and decode_other.go:5. Removed dictionary and assembly dispatch, replaced
// panic recovery with explicit bounds checks, and restricted every copy to
// the decoded output.

package lz4block

import "encoding/binary"

// UncompressBlock decodes one independent LZ4 block. Empty input decodes to
// zero bytes. A successful call writes only dst[:n].
func UncompressBlock(src, dst []byte) (int, error) {
	var si, di int
	for si < len(src) {
		token := src[si]
		si++
		lLen := int(token >> 4)
		if lLen == 15 {
			var used int
			lLen, used = extendLength(src[si:], lLen, min(len(dst)-di, len(src)-si))
			if used == 0 {
				return 0, ErrInvalidSourceShortBuffer
			}
			si += used
		}
		if lLen > len(src)-si || lLen > len(dst)-di {
			return 0, ErrInvalidSourceShortBuffer
		}
		if lLen == 16 {
			copy(dst[di:di+16], src[si:si+16])
		} else {
			copy(dst[di:di+lLen], src[si:si+lLen])
		}
		di += lLen
		si += lLen

		mLen := int(token & 0x0f)
		if si == len(src) && mLen == 0 {
			break
		}
		if len(src)-si < 2 {
			return 0, ErrInvalidSourceShortBuffer
		}
		offset := int(binary.LittleEndian.Uint16(src[si : si+2]))
		if offset == 0 || offset > di {
			return 0, ErrInvalidSourceShortBuffer
		}
		si += 2

		mLen += minMatch
		if mLen == 15+minMatch {
			var used int
			mLen, used = extendLength(src[si:], mLen, len(dst)-di)
			if used == 0 {
				return 0, ErrInvalidSourceShortBuffer
			}
			si += used
		}
		if mLen > len(dst)-di {
			return 0, ErrInvalidSourceShortBuffer
		}
		match := dst[di-offset : di+mLen]
		if offset >= 8 && mLen >= 8 && mLen <= 32 {
			// Copy only within the match so dst after the decoded bytes
			// is untouched. Each word reads eight initialized bytes.
			for i := 0; i+8 <= mLen; i += 8 {
				word := binary.NativeEndian.Uint64(match[i:])
				binary.NativeEndian.PutUint64(match[offset+i:], word)
			}
			i := mLen &^ 7
			copy(match[offset+i:], match[i:i+mLen%8])
		} else {
			for i := offset; i < len(match); {
				i += copy(match[i:], match[:i])
			}
		}
		di += mLen
	}
	return di, nil
}

// extendLength returns zero bytes consumed for an unterminated or oversized length.
func extendLength(src []byte, length, limit int) (int, int) {
	for i, b := range src {
		if int(b) > limit-length {
			return 0, 0
		}
		length += int(b)
		if b != 0xff {
			return length, i + 1
		}
	}
	return 0, 0
}
