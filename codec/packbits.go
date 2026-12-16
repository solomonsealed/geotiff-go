package codec

// The encoder is a port of PackBitsEncode in libtiff's tif_packbits.c, so that
// its output is byte-identical to libtiff's. The decoder is written from
// TIFF 6.0, section 9, and handles bad data as libtiff does: a run past the end
// of the block is cut short, and a stream that ends early is an error.
//
// The notice below covers the encoder (packBitsEncodeRow):
//
// Copyright (c) 1988-1997 Sam Leffler
// Copyright (c) 1991-1997 Silicon Graphics, Inc.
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

type packBitsCodec struct{}

func (packBitsCodec) Decode(dst, src []byte, _ Params) error {
	op, ip := 0, 0
	for ip < len(src) && op < len(dst) {
		n := int(int8(src[ip]))
		ip++
		if n < 0 {
			if n == -128 { // a no-op
				continue
			}
			n = -n + 1
			if ip == len(src) {
				break
			}
			b := src[ip]
			ip++
			n = min(n, len(dst)-op)
			for i := op; i < op+n; i++ {
				dst[i] = b
			}
			op += n
			continue
		}
		n++
		n = min(n, len(dst)-op)
		if ip+n > len(src) {
			break
		}
		copy(dst[op:], src[ip:ip+n])
		op += n
		ip += n
	}
	if op < len(dst) {
		return corrupt("PackBits: not enough data (short %d bytes)", len(dst)-op)
	}
	return nil
}

func (packBitsCodec) Encode(dst, src []byte, p Params) ([]byte, error) {
	rowBytes := p.RowBytes
	if rowBytes <= 0 {
		rowBytes = len(src)
	}
	for len(src) > 0 {
		n := min(rowBytes, len(src))
		dst = packBitsEncodeRow(dst, src[:n])
		src = src[n:]
	}
	return dst, nil
}

// packBitsEncodeRow appends the encoding of one row. Runs never span rows, so
// a row can be decoded on its own.
func packBitsEncodeRow(dst, row []byte) []byte {
	const (
		base = iota
		literal
		run
		literalRun
	)
	state := base
	lastLiteral := 0
	for i := 0; i < len(row); {
		// The longest string of identical bytes.
		b := row[i]
		i++
		n := 1
		for i < len(row) && row[i] == b {
			n++
			i++
		}
	again:
		switch state {
		case base:
			if n > 1 {
				state = run
				if n > 128 {
					dst = append(dst, 0x81, b) // -127
					n -= 128
					goto again
				}
				dst = append(dst, byte(-(n - 1)), b)
			} else {
				lastLiteral = len(dst)
				dst = append(dst, 0, b)
				state = literal
			}
		case literal:
			if n > 1 {
				state = literalRun
				if n > 128 {
					dst = append(dst, 0x81, b)
					n -= 128
					goto again
				}
				dst = append(dst, byte(-(n - 1)), b)
			} else { // extend the literal
				dst[lastLiteral]++
				if dst[lastLiteral] == 127 {
					state = base
				}
				dst = append(dst, b)
			}
		case run:
			if n > 1 {
				if n > 128 {
					dst = append(dst, 0x81, b)
					n -= 128
					goto again
				}
				dst = append(dst, byte(-(n - 1)), b)
			} else {
				lastLiteral = len(dst)
				dst = append(dst, 0, b)
				state = literal
			}
		case literalRun:
			// Turn literal-run-literal into a single literal if the run was
			// only two bytes long.
			if n == 1 && dst[len(dst)-2] == 0xff && dst[lastLiteral] < 126 {
				dst[lastLiteral] += 2
				if dst[lastLiteral] == 127 {
					state = base
				} else {
					state = literal
				}
				dst[len(dst)-2] = dst[len(dst)-1] // replicate
			} else {
				state = run
			}
			goto again
		}
	}
	return dst
}
