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

func horAcc(row []byte, stride, size int) {
	le := binary.LittleEndian
	d := stride * size
	switch size {
	case 1:
		for i := d; i < len(row); i++ {
			row[i] += row[i-d]
		}
	case 2:
		for i := d; i+2 <= len(row); i += 2 {
			le.PutUint16(row[i:], le.Uint16(row[i:])+le.Uint16(row[i-d:]))
		}
	case 4:
		for i := d; i+4 <= len(row); i += 4 {
			le.PutUint32(row[i:], le.Uint32(row[i:])+le.Uint32(row[i-d:]))
		}
	case 8:
		for i := d; i+8 <= len(row); i += 8 {
			le.PutUint64(row[i:], le.Uint64(row[i:])+le.Uint64(row[i-d:]))
		}
	}
}

func horDiff(row []byte, stride, size int) {
	le := binary.LittleEndian
	d := stride * size
	switch size {
	case 1:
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
	for i := stride; i < len(row); i++ {
		row[i] += row[i-stride]
	}
	copy(tmp, row)
	n := len(row) / size
	for i := range n {
		for b := range size {
			row[size*i+b] = tmp[(size-b-1)*n+i]
		}
	}
}

// fpDiff splits little-endian samples into byte planes, most significant
// first, then differences the bytes.
func fpDiff(row, tmp []byte, stride, size int) {
	copy(tmp, row)
	n := len(row) / size
	for i := range n {
		for b := range size {
			row[(size-b-1)*n+i] = tmp[size*i+b]
		}
	}
	for i := len(row) - 1; i >= stride; i-- {
		row[i] -= row[i-stride]
	}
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
