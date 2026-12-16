package overview

import (
	"encoding/binary"
	"math"
)

// number is a type GDAL averages in: bytes and unsigned shorts stay themselves,
// other integers go through a float, with GDAL's rounding on the way back.
type number interface {
	uint8 | uint16 | float32 | float64
}

// average is GDALResampleChunk_AverageOrRMS with its choice of working type.
func (s *Step) average(a args, dst, src, mask []byte) {
	le := binary.LittleEndian
	n, dn := len(src)/s.size, len(dst)/s.size
	switch s.p.DataType {
	case "uint8":
		averageKernel(s, a, src, mask, dst, fastUint8, false)
	case "uint16":
		in, out := make([]uint16, n), make([]uint16, dn)
		for i := range in {
			in[i] = le.Uint16(src[2*i:])
		}
		averageKernel(s, a, in, mask, out, fastUint16, false)
		for i, v := range out {
			le.PutUint16(dst[2*i:], v)
		}
	case "int8":
		in, out := make([]float32, n), make([]float32, dn)
		for i := range in {
			in[i] = float32(int8(src[i]))
		}
		averageKernel(s, a, in, mask, out, fastFloat32, true)
		for i, v := range out {
			dst[i] = byte(int8(float32ToSigned(v, math.MinInt8, math.MaxInt8)))
		}
	case "int16":
		in, out := make([]float32, n), make([]float32, dn)
		for i := range in {
			in[i] = float32(int16(le.Uint16(src[2*i:])))
		}
		averageKernel(s, a, in, mask, out, fastFloat32, true)
		for i, v := range out {
			le.PutUint16(dst[2*i:], uint16(int16(float32ToSigned(v, math.MinInt16, math.MaxInt16))))
		}
	case "float32":
		in, out := make([]float32, n), make([]float32, dn)
		for i := range in {
			in[i] = math.Float32frombits(le.Uint32(src[4*i:]))
		}
		averageKernel(s, a, in, mask, out, fastFloat32, true)
		for i, v := range out {
			le.PutUint32(dst[4*i:], math.Float32bits(v))
		}
	default: // 32- and 64-bit integers and float64 work in doubles
		in, out := make([]float64, n), make([]float64, dn)
		for i := range in {
			switch s.p.DataType {
			case "int32":
				in[i] = float64(int32(le.Uint32(src[4*i:])))
			case "uint32":
				in[i] = float64(le.Uint32(src[4*i:]))
			case "int64":
				in[i] = float64(int64(le.Uint64(src[8*i:])))
			case "uint64":
				in[i] = float64(le.Uint64(src[8*i:]))
			default:
				in[i] = math.Float64frombits(le.Uint64(src[8*i:]))
			}
		}
		averageKernel(s, a, in, mask, out, fastFloat64, true)
		for i, v := range out {
			switch s.p.DataType {
			case "int32":
				le.PutUint32(dst[4*i:], uint32(int32(float64ToInt32(v))))
			case "uint32":
				le.PutUint32(dst[4*i:], float64ToUint32(v))
			case "int64":
				le.PutUint64(dst[8*i:], uint64(float64ToInt64(v)))
			case "uint64":
				le.PutUint64(dst[8*i:], float64ToUint64(v))
			default:
				le.PutUint64(dst[8*i:], math.Float64bits(v))
			}
		}
	}
}

// GDALCopyWord, as it rounds a working value back to the band's type.

func float32ToSigned(v float32, lo, hi float32) float32 {
	if v != v {
		return 0
	}
	var r float32
	if v >= 0 {
		r = v + 0.5
	} else {
		r = v - 0.5
	}
	r = max(min(r, hi), lo)
	return float32(int32(r))
}

func float64ToInt32(v float64) int32 {
	if v != v {
		return 0
	}
	var r float64
	if v > 0 {
		r = v + 0.5
	} else {
		r = v - 0.5
	}
	return int32(max(min(r, math.MaxInt32), math.MinInt32))
}

func float64ToUint32(v float64) uint32 {
	if v != v {
		return 0
	}
	return uint32(max(min(v+0.5, math.MaxUint32), 0))
}

func float64ToInt64(v float64) int64 {
	switch {
	case v != v:
		return 0
	case v >= math.MaxInt64:
		return math.MaxInt64
	case v <= math.MinInt64:
		return math.MinInt64
	case v > 0:
		return int64(v + 0.5)
	}
	return int64(v - 0.5)
}

func float64ToUint64(v float64) uint64 {
	switch {
	case v != v || v <= 0:
		return 0
	case v >= math.MaxUint64:
		return math.MaxUint64
	}
	return uint64(v + 0.5)
}

// noDataIn returns what a C cast of the nodata value to the working type gives on
// the platforms GDAL's wheels run on, saturating.
func noDataIn[T number](v float64) T {
	var zero T
	switch any(zero).(type) {
	case uint8:
		if v != v || v <= 0 {
			return 0
		}
		return T(min(v, math.MaxUint8))
	case uint16:
		if v != v || v <= 0 {
			return 0
		}
		return T(min(v, math.MaxUint16))
	}
	return T(v)
}

// replacementValue is GDALGetNoDataReplacementValue: what an average that lands on
// the nodata value becomes, so a valid pixel doesn't read as invalid.
func replacementValue(dt string, v float64) float64 {
	intCase := func(lo, hi float64) float64 {
		if v < lo || v > hi {
			return 0
		}
		if v == hi {
			return hi - 1
		}
		return v + 1
	}
	switch dt {
	case "uint8":
		return intCase(0, math.MaxUint8)
	case "int8":
		return intCase(math.MinInt8, math.MaxInt8)
	case "uint16":
		return intCase(0, math.MaxUint16)
	case "int16":
		return intCase(math.MinInt16, math.MaxInt16)
	case "uint32":
		return intCase(0, math.MaxUint32)
	case "int32":
		return intCase(math.MinInt32, math.MaxInt32)
	case "uint64":
		if v < 0 || v > math.MaxUint64 {
			return 0
		}
		if v >= math.MaxUint64 {
			return math.Nextafter(math.MaxUint64, 0) - 1
		}
		return v + 1
	case "int64":
		if v < math.MinInt64 || v > math.MaxInt64 {
			return 0
		}
		if v >= math.MaxInt64 {
			return math.Nextafter(math.MaxInt64, 0) - 1
		}
		return v + 1
	case "float32":
		if v < -math.MaxFloat32 || v > math.MaxFloat32 {
			return 0
		}
		if v == math.MaxFloat32 {
			return float64(math.Nextafter32(float32(v), 0))
		}
		return float64(math.Nextafter32(float32(v), math.MaxFloat32))
	}
	if v == math.MaxFloat64 {
		return math.Nextafter(v, 0)
	}
	return math.Nextafter(v, math.MaxFloat64)
}

type pixelWeights struct {
	lo, hi              int
	left, right, inLine float64
}

// addMul is acc + a*b, computed as a build of GDAL computes it. Every float product
// in this file is otherwise converted before it is added: Go may fuse the two on some
// processors and not on others, and results would differ by platform.
func addMul(fused bool, acc, a, b float64) float64 {
	if fused {
		return math.FMA(a, b, acc)
	}
	return acc + float64(a*b)
}

// averageKernel is GDALResampleChunk_AverageOrRMS_T.
func averageKernel[T number](s *Step, a args, src []T, mask []byte, out []T, fast func(out, row []T, stride, n int), mulFactor bool) {
	srcW, dstW := s.p.SrcWidth, s.p.DstWidth
	fused := s.p.FusedArithmetic
	var noData, replacement T
	if s.hasNoData {
		noData = noDataIn[T](s.nodata)
		replacement = noDataIn[T](replacementValue(s.p.DataType, s.nodata))
	}
	s.xChunks(func(dx0, dx1, sx0, sx1 int) {
		n := dx1 - dx0
		xs := make([]pixelWeights, n)
		spacingIsTwo := true
		lastHi := -1
		for i := dx0; i < dx1; i++ {
			lo, hi, off, off2 := window(i, s.rx, sx1)
			lo = max(lo, sx0)
			if hi == lo { // window() compared before clamping lo
				hi++
			}
			hi = min(hi, sx1)
			w := pixelWeights{lo: lo, hi: hi, left: 1, right: 1 - (float64(hi) - off2)}
			if hi != lo+1 {
				w.left = 1 - (off - float64(lo))
			}
			w.inLine = w.left
			if lo+1 < hi {
				w.inLine += float64(hi - lo - 2)
				w.inLine += w.right
			}
			if hi-lo != 2 || (lastHi >= 0 && lastHi != lo) {
				spacingIsTwo = false
			}
			lastHi = hi
			xs[i-dx0] = w
		}

		for dy := a.dy0; dy < a.dy1; dy++ {
			ylo, yhi, yoff, yoff2 := window(dy, s.ry, a.y1)
			ylo = max(ylo, a.y0)
			if yhi == ylo {
				yhi++
			}
			yhi = min(yhi, a.y1)
			row := out[(dy-a.dy0)*dstW+dx0 : (dy-a.dy0)*dstW+dx1]

			if spacingIsTwo && yhi == ylo+2 && mask == nil {
				fast(row, src[(ylo-a.y0)*srcW+xs[0].lo:], srcW, n)
				continue
			}

			bottom := 1.0
			if ylo+1 != yhi {
				bottom = 1.0 - (yoff - float64(ylo))
			}
			top := 1.0 - (float64(yhi) - yoff2)
			yl, yh := ylo-a.y0, yhi-a.y0
			inColumn := bottom
			if yl+1 < yh {
				inColumn += float64(yh - yl - 2)
				inColumn += top
			}

			for p := range xs {
				w := &xs[p]
				var total, totalWeight float64
				mul, inv := 1.0, 1.0
				if mask == nil {
					if mulFactor {
						mul = float64((yh - yl) * (w.hi - w.lo))
						inv = 1.0 / mul
					}
					rowOff := yl * srcW
					weightY := bottom
					for counter := yh - yl - 1; ; {
						line := float64(float64(src[rowOff+w.lo]) * inv)
						line = float64(line * w.left)
						if w.lo+1 < w.hi {
							for x := w.lo + 1; x < w.hi-1; x++ {
								line = addMul(fused, line, float64(src[rowOff+x]), inv)
							}
							v := float64(float64(src[rowOff+w.hi-1]) * inv)
							line = addMul(fused, line, v, w.right)
						}
						total = addMul(fused, total, line, weightY)
						counter--
						if counter < 0 {
							break
						}
						rowOff += srcW
						if counter == 0 {
							weightY = top
						} else {
							weightY = 1.0
						}
					}
					totalWeight = w.inLine * inColumn
				} else {
					count := 0
					for iy := yl; iy < yh; iy++ {
						rowOff := iy * srcW
						var line, lineWeight float64
						if mask[rowOff+w.lo] != 0 {
							count++
							lineWeight = w.left
							line = float64(float64(src[rowOff+w.lo]) * w.left)
						}
						if w.lo < w.hi-1 {
							for x := w.lo + 1; x < w.hi-1; x++ {
								if mask[rowOff+x] != 0 {
									count++
									lineWeight += 1
									line += float64(src[rowOff+x])
								}
							}
							if mask[rowOff+w.hi-1] != 0 {
								count++
								lineWeight += w.right
								line = addMul(fused, line, float64(src[rowOff+w.hi-1]), w.right)
							}
						}
						weightY := 1.0
						switch {
						case iy == yl:
							weightY = bottom
						case iy+1 == yh:
							weightY = top
						}
						total = addMul(fused, total, line, weightY)
						totalWeight = addMul(fused, totalWeight, lineWeight, weightY)
					}
					if count == 0 {
						row[p] = noData
						continue
					}
				}
				var v T
				if mulFactor {
					v = T(float64(mul * float64(total/totalWeight)))
				} else {
					v = T(float64(total/totalWeight) + 0.5)
				}
				if s.hasNoData && v == noData {
					v = replacement
				}
				row[p] = v
			}
		}
	})
}

// The fast paths: exactly every other source pixel in both directions, with no
// mask. Bytes and shorts get an integer rounding that is the general path's.

func fastUint8(out, row []uint8, stride, n int) {
	for i := range n {
		p := 2 * i
		out[i] = uint8((int(row[p]) + int(row[p+1]) + int(row[p+stride]) + int(row[p+1+stride]) + 2) / 4)
	}
}

func fastUint16(out, row []uint16, stride, n int) {
	for i := range n {
		p := 2 * i
		out[i] = uint16((uint32(row[p]) + uint32(row[p+1]) + uint32(row[p+stride]) + uint32(row[p+1+stride]) + 2) / 4)
	}
}

// fastFloat32 follows AverageFloatSSE2, which sums four values in a different order
// from the scalar loop GDAL finishes a row with, in groups of four pixels.
func fastFloat32(out, row []float32, stride, n int) {
	const w = float32(0.25)
	i, p := 0, 0
	for ; i < n-3; i += 4 {
		for k := range 4 {
			q := p + 2*k
			a := float32(row[q]*w) + float32(row[q+stride]*w)
			b := float32(row[q+1]*w) + float32(row[q+1+stride]*w)
			out[i+k] = float32(a) + float32(b)
		}
		p += 8
	}
	for ; i < n; i++ {
		v := float32(row[p]*w) + float32(row[p+1]*w)
		v = float32(v) + float32(row[p+stride]*w)
		v = float32(v) + float32(row[p+1+stride]*w)
		out[i] = v
		p += 2
	}
}

// fastFloat64 follows AverageDoubleSSE2, in groups of two pixels.
func fastFloat64(out, row []float64, stride, n int) {
	const w = 0.25
	i, p := 0, 0
	for ; i < n-1; i += 2 {
		for k := range 2 {
			q := p + 2*k
			a := float64(row[q]*w) + float64(row[q+stride]*w)
			b := float64(row[q+1]*w) + float64(row[q+1+stride]*w)
			out[i+k] = float64(a) + float64(b)
		}
		p += 4
	}
	for ; i < n; i++ {
		v := float64(row[p]*w) + float64(row[p+1]*w)
		v = float64(v) + float64(row[p+stride]*w)
		v = float64(v) + float64(row[p+1+stride]*w)
		out[i] = v
		p += 2
	}
}
