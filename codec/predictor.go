package codec

// Predictors 2 (horizontal differencing, TIFF 6.0 section 14) and 3 (floating
// point, Adobe's Photoshop TIFF Technical Note 3). fpAcc and fpDiff are ports
// of the functions of the same name in libtiff's tif_predict.c.
//
// The notice below covers fpAcc and fpDiff:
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

import (
	"encoding/binary"
	"fmt"
	"math"
)

// The Predictor tag values.
const (
	PredictorNone          = 1
	PredictorHorizontal    = 2
	PredictorFloatingPoint = 3
)

// PredictorParams describes the rows a predictor works on. Stride is the
// number of samples per pixel in a row: SamplesPerPixel for chunky data, and 1
// for planar data.
type PredictorParams struct {
	Predictor   int
	RowBytes    int
	SampleBytes int
	Stride      int
	Float       bool // SampleFormat is IEEE floating point
}

func (p PredictorParams) check() error {
	switch p.Predictor {
	case PredictorNone, 0:
		return nil
	case PredictorHorizontal:
		switch p.SampleBytes {
		case 1, 2, 4, 8:
		default:
			return fmt.Errorf("%w: predictor 2 with %d-bit samples", ErrUnsupported, 8*p.SampleBytes)
		}
	case PredictorFloatingPoint:
		if !p.Float {
			return fmt.Errorf("%w: predictor 3 with integer samples", ErrUnsupported)
		}
		switch p.SampleBytes {
		case 2, 3, 4, 8:
		default:
			return fmt.Errorf("%w: predictor 3 with %d-bit samples", ErrUnsupported, 8*p.SampleBytes)
		}
	default:
		return fmt.Errorf("%w: predictor %d", ErrUnsupported, p.Predictor)
	}
	if p.RowBytes <= 0 || p.Stride <= 0 || p.RowBytes%(p.SampleBytes*p.Stride) != 0 {
		return fmt.Errorf("%w: a row of %d bytes with %d samples of %d bytes per pixel", ErrUnsupported, p.RowBytes, p.Stride, p.SampleBytes)
	}
	return nil
}

// Check reports whether the predictor can be applied to rows like these.
func (p PredictorParams) Check() error { return p.check() }

// UndoPredictor reverses a predictor in place on decoded rows, which must hold
// little-endian samples for predictor 2. Predictor 3 stores byte planes, most
// significant first, whatever the file's byte order, and UndoPredictor leaves
// its samples little-endian too.
func UndoPredictor(data []byte, p PredictorParams) error {
	if err := p.check(); err != nil {
		return err
	}
	switch p.Predictor {
	case PredictorHorizontal:
		for len(data) >= p.RowBytes {
			horAcc(data[:p.RowBytes], p.Stride, p.SampleBytes)
			data = data[p.RowBytes:]
		}
	case PredictorFloatingPoint:
		tmp := make([]byte, p.RowBytes)
		for len(data) >= p.RowBytes {
			fpAcc(data[:p.RowBytes], tmp, p.Stride, p.SampleBytes)
			data = data[p.RowBytes:]
		}
	}
	return nil
}

// ApplyPredictor applies a predictor in place to rows of little-endian samples,
// for encoding.
func ApplyPredictor(data []byte, p PredictorParams) error {
	if err := p.check(); err != nil {
		return err
	}
	switch p.Predictor {
	case PredictorHorizontal:
		for len(data) >= p.RowBytes {
			horDiff(data[:p.RowBytes], p.Stride, p.SampleBytes)
			data = data[p.RowBytes:]
		}
	case PredictorFloatingPoint:
		tmp := make([]byte, p.RowBytes)
		for len(data) >= p.RowBytes {
			fpDiff(data[:p.RowBytes], tmp, p.Stride, p.SampleBytes)
			data = data[p.RowBytes:]
		}
	}
	return nil
}

// horAcc adds up the samples of each band along a row. A sample that was stored just
// before can only be added to after a wait, so the sums of a few bands are in registers,
// one band after the other. Bytes of up to four bands have faster loops of their own.
func horAcc(row []byte, stride, size int) {
	le := binary.LittleEndian
	step := stride * size
	switch {
	case step >= 16 || size == 1 && step >= 8:
		addPixels(row, step, size)
	case size == 1 && stride == 1:
		addBytes(row)
	case size == 1 && stride == 2:
		var a, b byte
		for i := 0; i <= len(row)-2; i += 2 {
			p := row[i:][:2]
			a += p[0]
			b += p[1]
			p[0], p[1] = a, b
		}
	case size == 1 && stride == 3:
		var a, b, c byte
		for i := 0; i <= len(row)-3; i += 3 {
			p := row[i:][:3]
			a += p[0]
			b += p[1]
			c += p[2]
			p[0], p[1], p[2] = a, b, c
		}
	case size == 1 && stride == 4:
		var a, b, c, d byte
		for i := 0; i <= len(row)-4; i += 4 {
			p := row[i:][:4]
			a += p[0]
			b += p[1]
			c += p[2]
			d += p[3]
			p[0], p[1], p[2], p[3] = a, b, c, d
		}
	case size == 1:
		for band := range stride {
			var a byte
			for i := band; i < len(row); i += step {
				a += row[i]
				row[i] = a
			}
		}
	case size == 2:
		for band := range stride {
			var a uint16
			for i := 2 * band; i <= len(row)-2; i += step {
				a += le.Uint16(row[i:])
				le.PutUint16(row[i:], a)
			}
		}
	case size == 4:
		for band := range stride {
			var a uint32
			for i := 4 * band; i <= len(row)-4; i += step {
				a += le.Uint32(row[i:])
				le.PutUint32(row[i:], a)
			}
		}
	case size == 8: // one band, since the pixels of two have 16 bytes
		var a uint64
		for i := 0; i <= len(row)-8; i += 8 {
			a += le.Uint64(row[i:])
			le.PutUint64(row[i:], a)
		}
	}
}

// addBytes adds up the bytes of a row, in words of eight. A loop over single bytes is so
// short that its speed depends on where in memory it is, and it is slow in WebAssembly.
func addBytes(row []byte) {
	le := binary.LittleEndian
	// Four bytes of a word get 16 bits each. A product with ones then has in each 16 bits
	// the sum of the bytes up to there.
	const low, ones = 0x00ff00ff00ff00ff, 0x0001000100010001
	var a uint64 // the sum so far
	i := 0
	for ; i <= len(row)-8; i += 8 {
		word := row[i : i+8]
		v := le.Uint64(word)
		even, odd := (v&low)*ones, (v>>8&low)*ones
		toEven := a*ones + even + odd<<16 // the sums up to bytes 0, 2, 4 and 6
		toOdd := a*ones + even + odd      // and up to bytes 1, 3, 5 and 7
		le.PutUint64(word, toEven&low|toOdd&low<<8)
		a = toOdd >> 48 & 0xff
	}
	for ; i < len(row); i++ {
		a += uint64(row[i])
		row[i] = byte(a)
	}
}

// addPixels adds each pixel of a row to the next one, in words of eight bytes. A pixel
// takes step bytes, at least eight, so the bytes to add are not in the same word. It is
// fastest from 16 bytes on, where they are not in the word stored just before either.
func addPixels(row []byte, step, size int) {
	le := binary.LittleEndian
	// The highest bit of each sample is added apart, so that no sample carries into the
	// next one in the word.
	ones := uint64(math.MaxUint64) / (1<<(8*size) - 1) // a 1 in each sample
	high := ones << (8*size - 1)
	add := func(a, b uint64) uint64 { return (a&^high + b&^high) ^ (a^b)&high }
	i := step
	for ; i <= len(row)-8; i += 8 {
		to := row[i : i+8]
		le.PutUint64(to, add(le.Uint64(to), le.Uint64(row[i-step:i-step+8])))
	}
	if done := i - (len(row) - 8); done < 8 {
		// The last word starts with bytes that are done: add 0 to them.
		to := row[len(row)-8:]
		le.PutUint64(to, add(le.Uint64(to), le.Uint64(row[len(row)-8-step:])>>(8*done)<<(8*done)))
	}
}

func horDiff(row []byte, stride, size int) {
	le := binary.LittleEndian
	d := stride * size
	switch size {
	case 1:
		if stride == 1 {
			var last byte
			for i, v := range row {
				row[i] = v - last
				last = v
			}
			return
		}
		for i := len(row) - 1; i >= d; i-- {
			row[i] -= row[i-d]
		}
	case 2:
		for i := len(row) - 2; i >= d; i -= 2 {
			le.PutUint16(row[i:], le.Uint16(row[i:])-le.Uint16(row[i-d:]))
		}
	case 4:
		for i := len(row) - 4; i >= d; i -= 4 {
			le.PutUint32(row[i:], le.Uint32(row[i:])-le.Uint32(row[i-d:]))
		}
	case 8:
		for i := len(row) - 8; i >= d; i -= 8 {
			le.PutUint64(row[i:], le.Uint64(row[i:])-le.Uint64(row[i-d:]))
		}
	}
}

// fpAcc undoes the byte differencing of one row, then gathers the byte planes
// back into little-endian samples.
func fpAcc(row, tmp []byte, stride, size int) {
	horAcc(row, stride, 1)
	copy(tmp, row)
	n := len(row) / size
	plane := func(k int) []byte { return tmp[k*n:][:n] } // the most significant is 0
	switch size {
	case 4:
		a, b, c, d := plane(0), plane(1), plane(2), plane(3)
		for i := range a {
			p := row[4*i:][:4]
			p[0], p[1], p[2], p[3] = d[i], c[i], b[i], a[i]
		}
	case 8:
		a, b, c, d, e, f, g, h := plane(0), plane(1), plane(2), plane(3), plane(4), plane(5), plane(6), plane(7)
		for i := range a {
			p := row[8*i:][:8]
			p[0], p[1], p[2], p[3], p[4], p[5], p[6], p[7] = h[i], g[i], f[i], e[i], d[i], c[i], b[i], a[i]
		}
	default:
		for k := range size {
			for i, v := range plane(size - 1 - k) {
				row[size*i+k] = v
			}
		}
	}
}

// fpDiff splits little-endian samples into byte planes, most significant
// first, then differences the bytes.
func fpDiff(row, tmp []byte, stride, size int) {
	copy(tmp, row)
	n := len(row) / size
	plane := func(k int) []byte { return row[k*n:][:n] } // the most significant is 0
	switch size {
	case 4:
		a, b, c, d := plane(0), plane(1), plane(2), plane(3)
		for i := range a {
			p := tmp[4*i:][:4]
			a[i], b[i], c[i], d[i] = p[3], p[2], p[1], p[0]
		}
	case 8:
		a, b, c, d, e, f, g, h := plane(0), plane(1), plane(2), plane(3), plane(4), plane(5), plane(6), plane(7)
		for i := range a {
			p := tmp[8*i:][:8]
			a[i], b[i], c[i], d[i], e[i], f[i], g[i], h[i] = p[7], p[6], p[5], p[4], p[3], p[2], p[1], p[0]
		}
	default:
		for k := range size {
			to := plane(size - 1 - k)
			for i := range to {
				to[i] = tmp[size*i+k]
			}
		}
	}
	horDiff(row, stride, 1)
}

// SwapBytes reverses the bytes of each sample in place, turning big-endian
// samples into little-endian ones and back.
func SwapBytes(data []byte, size int) {
	switch size {
	case 2:
		for i := 0; i+2 <= len(data); i += 2 {
			data[i], data[i+1] = data[i+1], data[i]
		}
	case 4:
		for i := 0; i+4 <= len(data); i += 4 {
			data[i], data[i+1], data[i+2], data[i+3] = data[i+3], data[i+2], data[i+1], data[i]
		}
	case 8:
		for i := 0; i+8 <= len(data); i += 8 {
			data[i], data[i+1], data[i+2], data[i+3], data[i+4], data[i+5], data[i+6], data[i+7] =
				data[i+7], data[i+6], data[i+5], data[i+4], data[i+3], data[i+2], data[i+1], data[i]
		}
	}
}

// ReverseBits reverses the bits of each byte in place, for FillOrder 2.
func ReverseBits(data []byte) {
	for i, b := range data {
		b = b>>4 | b<<4
		b = b>>2&0x33 | b<<2&0xcc
		b = b>>1&0x55 | b<<1&0xaa
		data[i] = b
	}
}
