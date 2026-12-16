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

import "sync"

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

// lzwTable is the decoder's string table. Strings are chains of prefixes, and
// each entry records the string's length and first byte.
type lzwTable struct {
	prefix [lzwTableSize]uint16
	length [lzwTableSize]uint16
	value  [lzwTableSize]byte
	first  [lzwTableSize]byte
}

var lzwTables = sync.Pool{New: func() any {
	t := new(lzwTable)
	for i := range 256 {
		t.length[i] = 1
		t.value[i] = byte(i)
		t.first[i] = byte(i)
	}
	return t
}}

// copyString writes the first len(out) bytes of the string of a code.
func (t *lzwTable) copyString(out []byte, code int) {
	n := int(t.length[code])
	for n > len(out) {
		code = int(t.prefix[code])
		n--
	}
	for i := n - 1; i >= 0; i-- {
		out[i] = t.value[code]
		code = int(t.prefix[code])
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
		bitsLeft = uint64(len(src)) * 8
		nbits    = lzwBitsMin
		mask     = 1<<lzwBitsMin - 1
		op       int
		// As in libtiff: nothing can be added to the table before a clear
		// code, so a stream must start with one. free < 0 marks the table as
		// closed.
		free    = -1
		maxcode = mask - 1
		old     = 0
	)
	next := func() int {
		if bitsLeft < uint64(nbits) {
			return lzwEOI // not terminated with an end code
		}
		for nextbits < nbits {
			nextdata = nextdata<<8 | uint64(src[pos])
			pos++
			nextbits += 8
		}
		nextbits -= nbits
		bitsLeft -= uint64(nbits)
		return int(nextdata>>nextbits) & mask
	}
	for {
		code := next()
		switch {
		case code == lzwEOI:
			return corrupt("LZW: not enough data (short %d bytes)", len(dst)-op)
		case code == lzwClear:
			free = lzwFirst
			nbits = lzwBitsMin
			mask = 1<<lzwBitsMin - 1
			maxcode = mask - 1
			for code == lzwClear {
				code = next()
			}
			if code == lzwEOI {
				return corrupt("LZW: not enough data (short %d bytes)", len(dst)-op)
			}
			if code > lzwEOI {
				return corrupt("LZW: code %d is not in the table", code)
			}
			dst[op] = byte(code)
			op++
			old = code
			if op == len(dst) {
				return nil
			}
			continue
		case free < 0 || code > free:
			return corrupt("LZW: code %d is not in the table", code)
		}
		// Add the previous string plus the first byte of this one.
		if code == free {
			t.value[free] = t.first[old]
		} else {
			t.value[free] = t.first[code]
		}
		t.prefix[free] = uint16(old)
		t.first[free] = t.first[old]
		t.length[free] = t.length[old] + 1
		free++
		if free > maxcode {
			if nbits < lzwBitsMax {
				nbits++
			}
			mask = 1<<nbits - 1
			maxcode = mask - 1
			if free >= lzwTableSize {
				// Only an end or clear code is valid now.
				free = -1
			}
		}
		old = code
		n := int(t.length[code])
		if n >= len(dst)-op {
			t.copyString(dst[op:], code)
			return nil
		}
		t.copyString(dst[op:op+n], code)
		op += n
	}
}

// lzwDecodeCompat decodes the old codes: bytes fill from the low bit and the
// code width changes one code later than in the standard's.
func lzwDecodeCompat(dst, src []byte) error {
	t := lzwTables.Get().(*lzwTable)
	defer lzwTables.Put(t)

	var (
		nextdata uint64
		nextbits int
		pos      int
		bitsLeft = uint64(len(src)) * 8
		nbits    = lzwBitsMin
		mask     = 1<<lzwBitsMin - 1
		maxcode  = mask
		free     = lzwFirst
		op       int
		old      = 0
	)
	valid := func(code int) bool { return code < 256 || (code >= lzwFirst && code < free) }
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
			op++
			old = code
			continue
		}
		if free >= lzwTableSize {
			return corrupt("LZW: table overflow")
		}
		t.prefix[free] = uint16(old)
		t.first[free] = t.first[old]
		t.length[free] = t.length[old] + 1
		if code < free && valid(code) {
			t.value[free] = t.first[code]
		} else {
			t.value[free] = t.first[old]
		}
		free++
		if free > maxcode {
			if nbits < lzwBitsMax {
				nbits++
			}
			mask = 1<<nbits - 1
			maxcode = mask
		}
		if !valid(code) {
			return corrupt("LZW: code %d is not in the table", code)
		}
		old = code
		n := int(t.length[code])
		if n >= len(dst)-op {
			t.copyString(dst[op:], code)
			return nil
		}
		t.copyString(dst[op:op+n], code)
		op += n
	}
	if op < len(dst) {
		return corrupt("LZW: not enough data (short %d bytes)", len(dst)-op)
	}
	return nil
}
