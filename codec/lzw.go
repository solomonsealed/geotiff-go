package codec

// The encoder is a port of LZWEncode and LZWPostEncode in libtiff's tif_lzw.c,
// so that its output is byte-identical to libtiff's, including the points
// where it clears the string table. The decoder is written from TIFF 6.0,
// section 13, and accepts what libtiff accepts: tables that run past 4096
// entries, a stream cut off without an end code once the block is full, and
// the old bit-reversed codes.
//
// The notice below covers the encoder (lzwEncode and lzwEncoder.clearHash):
//
// Copyright (c) 1988-1997 Sam Leffler
// Copyright (c) 1991-1997 Silicon Graphics, Inc.
// Copyright (c) 2022 Even Rouault
//
// Permission to use, copy, modify, distribute, and sell this software and
// its documentation for any purpose is hereby granted without fee, provided
// that (i) the above copyright notices and this permission notice appear in
// all copies of the software and related documentation, and (ii) the names of
// Sam Leffler and Silicon Graphics may not be used in any advertising or
// publicity relating to the software without the specific, prior written
// permission of Sam Leffler and Silicon Graphics.
//
// THE SOFTWARE IS PROVIDED "AS-IS" AND WITHOUT WARRANTY OF ANY KIND,
// EXPRESS, IMPLIED OR OTHERWISE, INCLUDING WITHOUT LIMITATION, ANY
// WARRANTY OF MERCHANTABILITY OR FITNESS FOR A PARTICULAR PURPOSE.
//
// IN NO EVENT SHALL SAM LEFFLER OR SILICON GRAPHICS BE LIABLE FOR
// ANY SPECIAL, INCIDENTAL, INDIRECT OR CONSEQUENTIAL DAMAGES OF ANY KIND,
// OR ANY DAMAGES WHATSOEVER RESULTING FROM LOSS OF USE, DATA OR PROFITS,
// WHETHER OR NOT ADVISED OF THE POSSIBILITY OF DAMAGE, AND ON ANY THEORY OF
// LIABILITY, ARISING OUT OF OR IN CONNECTION WITH THE USE OR PERFORMANCE
// OF THIS SOFTWARE.

import (
	"encoding/binary"
	"sync"
)

const (
	lzwBitsMin  = 9
	lzwBitsMax  = 12
	lzwClear    = 256
	lzwEOI      = 257
	lzwFirst    = 258
	lzwCodeMax  = 1<<lzwBitsMax - 1
	lzwHashSize = 9001 // 91% occupancy
	lzwHashStep = 13 - 8
	lzwCheckGap = 10000 // how often the compression ratio is checked
	// lzwTableSize is 1024 larger than the code space, for old files.
	lzwTableSize = lzwCodeMax + 1 + 1024
)

type lzwCodec struct{}

func (lzwCodec) Decode(dst, src []byte, _ Params) error { return lzwDecode(dst, src) }

func (lzwCodec) Encode(dst, src []byte, _ Params) ([]byte, error) { return lzwEncode(dst, src), nil }

type lzwHashEntry struct {
	hash int64
	code uint16
}

type lzwEncoder struct {
	tab [lzwHashSize]lzwHashEntry
}

var lzwEncoders = sync.Pool{New: func() any { return new(lzwEncoder) }}

func (e *lzwEncoder) clearHash() {
	for i := range e.tab {
		e.tab[i].hash = -1
	}
}

func lzwEncode(dst, src []byte) []byte {
	if len(src) == 0 {
		// LZWPostEncode with nothing encoded: only the end code.
		return append(dst, lzwEOI>>1, lzwEOI<<7&0xff)
	}
	e := lzwEncoders.Get().(*lzwEncoder)
	defer lzwEncoders.Put(e)
	e.clearHash()

	var (
		nextdata   uint64
		nextbits   int
		nbits      = lzwBitsMin
		maxcode    = 1<<lzwBitsMin - 1
		freeEnt    = lzwFirst
		checkpoint = int64(lzwCheckGap)
		ratio      int64
		incount    int64
		outcount   int64
	)
	put := func(code int) {
		nextdata = nextdata<<nbits | uint64(code)
		nextbits += nbits
		dst = append(dst, byte(nextdata>>(nextbits-8)))
		nextbits -= 8
		if nextbits >= 8 {
			dst = append(dst, byte(nextdata>>(nextbits-8)))
			nextbits -= 8
		}
		outcount += int64(nbits)
	}
	reset := func() {
		e.clearHash()
		ratio = 0
		incount = 0
		outcount = 0
		freeEnt = lzwFirst
		put(lzwClear)
		nbits = lzwBitsMin
		maxcode = 1<<lzwBitsMin - 1
	}

	put(lzwClear)
	ent := int(src[0])
	incount++
	for _, b := range src[1:] {
		c := int(b)
		incount++
		fcode := int64(c)<<lzwBitsMax + int64(ent)
		h := c<<lzwHashStep ^ ent // xor hashing
		hp := &e.tab[h]
		if hp.hash == fcode {
			ent = int(hp.code)
			continue
		}
		if hp.hash >= 0 {
			// The primary hash failed: try the secondary one.
			disp := lzwHashSize - h
			if h == 0 {
				disp = 1
			}
			hit := false
			for {
				h -= disp
				if h < 0 {
					h += lzwHashSize
				}
				hp = &e.tab[h]
				if hp.hash == fcode {
					ent = int(hp.code)
					hit = true
					break
				}
				if hp.hash < 0 {
					break
				}
			}
			if hit {
				continue
			}
		}
		// A new entry: emit the code and add it to the table.
		put(ent)
		ent = c
		hp.code = uint16(freeEnt)
		freeEnt++
		hp.hash = fcode
		switch {
		case freeEnt == lzwCodeMax-1:
			// The table is full: clear it.
			reset()
		case freeEnt > maxcode:
			nbits++
			maxcode = 1<<nbits - 1
		case incount >= checkpoint:
			// If the compression ratio (a 24+8-bit fraction) is slipping,
			// clear the table.
			checkpoint = incount + lzwCheckGap
			var rat int64
			if incount > 0x007fffff {
				rat = outcount >> 8
				if rat == 0 {
					rat = 0x7fffffff
				} else {
					rat = incount / rat
				}
			} else {
				rat = (incount << 8) / outcount
			}
			if rat <= ratio {
				reset()
			} else {
				ratio = rat
			}
		}
	}

	// Flush the last string, and end with the end code.
	put(ent)
	freeEnt++
	if freeEnt == lzwCodeMax-1 {
		put(lzwClear)
		nbits = lzwBitsMin
	} else if freeEnt > maxcode {
		nbits++
	}
	put(lzwEOI)
	if nextbits > 0 {
		dst = append(dst, byte(nextdata<<(8-nextbits)))
	}
	return dst
}

// lzwTable is the decoder's string table. Every string in it is in the output already:
// it is the string of one code and the byte written after it. An entry holds where its
// string starts in the output, above the 16 bits of its length.
type lzwTable [lzwTableSize]uint64

var lzwTables = sync.Pool{New: func() any { return new(lzwTable) }}

// lzwCopy writes the string of n bytes at from again at op. The last of them may be
// dst[op] itself: the string of the entry added a moment ago ends with its own first
// byte. It may write up to seven bytes past the string, which the next one overwrites:
// eight bytes at a time are faster than a call for strings this short.
func lzwCopy(dst []byte, op, from, n int) {
	if op+n+8 > len(dst) {
		for i := range n {
			dst[op+i] = dst[from+i]
		}
		return
	}
	dst[op] = dst[from]
	for i := 0; i < n; i += 8 {
		binary.LittleEndian.PutUint64(dst[op+i:], binary.LittleEndian.Uint64(dst[from+i:]))
	}
}

func lzwDecode(dst, src []byte) error {
	if len(dst) == 0 {
		return nil
	}
	if len(src) >= 2 && src[0] == 0 && src[1]&1 != 0 {
		return lzwDecodeCompat(dst, src)
	}
	t := lzwTables.Get().(*lzwTable)
	defer lzwTables.Put(t)

	var (
		nextdata uint64
		nextbits int
		pos      int
		nbits    = lzwBitsMin
		mask     = 1<<lzwBitsMin - 1
		op       int
		// free is the entry to add next. It is negative when none can be added: as
		// in libtiff, before the first clear code and in a table that is full. Right
		// after a clear code it is lzwCleared.
		free    = -1
		maxcode = mask - 1
		// The string of the code before, in the output.
		old, oldLen int
	)
	const lzwCleared = -2
	for {
		if nextbits < nbits {
			if pos+4 <= len(src) {
				nextdata = nextdata<<32 | uint64(binary.BigEndian.Uint32(src[pos:]))
				pos += 4
				nextbits += 32
			} else {
				for ; nextbits < nbits && pos < len(src); pos++ {
					nextdata = nextdata<<8 | uint64(src[pos])
					nextbits += 8
				}
				if nextbits < nbits { // not terminated with an end code
					return corrupt("LZW: not enough data (short %d bytes)", len(dst)-op)
				}
			}
		}
		nextbits -= nbits
		code := int(nextdata>>(nextbits&63)) & mask
		switch {
		case code == lzwEOI:
			return corrupt("LZW: not enough data (short %d bytes)", len(dst)-op)
		case code == lzwClear:
			free = lzwCleared
			nbits = lzwBitsMin
			mask = 1<<lzwBitsMin - 1
			maxcode = mask - 1
			continue
		case code > free:
			// Only a byte can follow a clear code, and nothing a closed table.
			if free != lzwCleared || code > lzwEOI {
				return corrupt("LZW: code %d is not in the table", code)
			}
			free = lzwFirst
		default:
			// Add the previous string plus the first byte of this one, which is
			// the byte written next.
			t[free] = uint64(old)<<16 | uint64(oldLen+1)
			free++
			if free > maxcode {
				if nbits < lzwBitsMax {
					nbits++
				}
				mask = 1<<nbits - 1
				maxcode = mask - 1
				if free >= lzwTableSize {
					free = -1 // only an end or clear code is valid now
				}
			}
		}
		old = op
		if code < 256 {
			dst[op] = byte(code)
			oldLen = 1
			op++
			if op == len(dst) {
				return nil
			}
			continue
		}
		from, n := int(t[code]>>16), int(t[code]&0xffff)
		oldLen = n
		if n > len(dst)-op {
			n = len(dst) - op
		}
		lzwCopy(dst, op, from, n)
		op += n
		if op == len(dst) {
			return nil
		}
	}
}

// lzwDecodeCompat decodes the old codes: bytes fill from the low bit and the
// code width changes one code later than in the standard's.
func lzwDecodeCompat(dst, src []byte) error {
	t := lzwTables.Get().(*lzwTable)
	defer lzwTables.Put(t)

	var (
		nextdata    uint64
		nextbits    int
		pos         int
		bitsLeft    = uint64(len(src)) * 8
		nbits       = lzwBitsMin
		mask        = 1<<lzwBitsMin - 1
		maxcode     = mask
		free        = lzwFirst
		op          int
		old, oldLen int
	)
	next := func() int {
		if bitsLeft < uint64(nbits) {
			return lzwEOI
		}
		for nextbits < nbits {
			nextdata |= uint64(src[pos]) << nextbits
			pos++
			nextbits += 8
		}
		code := int(nextdata) & mask
		nextdata >>= nbits
		nextbits -= nbits
		bitsLeft -= uint64(nbits)
		return code
	}
	for op < len(dst) {
		code := next()
		if code == lzwEOI {
			break
		}
		if code == lzwClear {
			free = lzwFirst
			nbits = lzwBitsMin
			mask = 1<<lzwBitsMin - 1
			maxcode = mask
			for code == lzwClear {
				code = next()
			}
			if code == lzwEOI {
				break
			}
			if code > lzwClear {
				return corrupt("LZW: code %d is not in the table", code)
			}
			dst[op] = byte(code)
			old, oldLen = op, 1
			op++
			continue
		}
		if free >= lzwTableSize {
			return corrupt("LZW: table overflow")
		}
		t[free] = uint64(old)<<16 | uint64(oldLen+1)
		free++
		if free > maxcode {
			if nbits < lzwBitsMax {
				nbits++
			}
			mask = 1<<nbits - 1
			maxcode = mask
		}
		if code >= free {
			return corrupt("LZW: code %d is not in the table", code)
		}
		if code < 256 {
			dst[op] = byte(code)
			old, oldLen = op, 1
			op++
			continue
		}
		from, n := int(t[code]>>16), int(t[code]&0xffff)
		old, oldLen = op, n
		n = min(n, len(dst)-op)
		lzwCopy(dst, op, from, n)
		op += n
	}
	if op < len(dst) {
		return corrupt("LZW: not enough data (short %d bytes)", len(dst)-op)
	}
	return nil
}
