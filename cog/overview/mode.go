package overview

import (
	"encoding/binary"
	"math"
)

// mode is GDALResampleChunk_Mode: only the size of the type matters, except for
// bytes, which get a histogram, and floats, where all NaNs count as one value.
func (s *Step) mode(a args, dst, src, mask []byte) {
	le := binary.LittleEndian
	n, dn := len(src)/s.size, len(dst)/s.size
	switch s.p.DataType {
	case "uint8":
		s.modeBytes(a, dst, src)
	case "int8":
		in, out := make([]int8, n), make([]int8, dn)
		for i := range in {
			in[i] = int8(src[i])
		}
		var noData int8
		if s.hasNoData && inRange(s.nodata, math.MinInt8, math.MaxInt8) {
			noData = int8(s.nodata)
		}
		modeKernel(s, a, in, mask, out, noData, func(x, y int8) bool { return x == y })
		for i, v := range out {
			dst[i] = byte(v)
		}
	case "int16", "uint16":
		in, out := make([]uint16, n), make([]uint16, dn)
		for i := range in {
			in[i] = le.Uint16(src[2*i:])
		}
		var noData uint16
		// GDAL reads signed shorts as unsigned here, so a negative nodata value
		// is out of range and a window with no valid pixel reads as 0.
		if s.hasNoData && inRange(s.nodata, 0, math.MaxUint16) {
			noData = uint16(s.nodata)
		}
		modeKernel(s, a, in, mask, out, noData, func(x, y uint16) bool { return x == y })
		for i, v := range out {
			le.PutUint16(dst[2*i:], v)
		}
	case "int32", "uint32":
		in, out := make([]uint32, n), make([]uint32, dn)
		for i := range in {
			in[i] = le.Uint32(src[4*i:])
		}
		var noData uint32
		if s.hasNoData && inRange(s.nodata, 0, math.MaxUint32) {
			noData = uint32(s.nodata)
		}
		modeKernel(s, a, in, mask, out, noData, func(x, y uint32) bool { return x == y })
		for i, v := range out {
			le.PutUint32(dst[4*i:], v)
		}
	case "int64", "uint64":
		in, out := make([]uint64, n), make([]uint64, dn)
		for i := range in {
			in[i] = le.Uint64(src[8*i:])
		}
		var noData uint64
		if s.hasNoData && inRange(s.nodata, 0, math.MaxUint64) {
			noData = saturateU64(s.nodata)
		}
		modeKernel(s, a, in, mask, out, noData, func(x, y uint64) bool { return x == y })
		for i, v := range out {
			le.PutUint64(dst[8*i:], v)
		}
	case "float32":
		in, out := make([]float32, n), make([]float32, dn)
		for i := range in {
			in[i] = math.Float32frombits(le.Uint32(src[4*i:]))
		}
		var noData float32
		// GDAL's range check is false for NaN, so such a window reads as 0 here
		// too, even with a NaN nodata value.
		if s.hasNoData && (math.IsInf(s.nodata, 0) || inRange(s.nodata, -math.MaxFloat32, math.MaxFloat32)) {
			noData = float32(s.nodata)
		}
		modeKernel(s, a, in, mask, out, noData, func(x, y float32) bool { return x == y || (x != x && y != y) })
		for i, v := range out {
			le.PutUint32(dst[4*i:], math.Float32bits(v))
		}
	case "float64":
		in, out := make([]float64, n), make([]float64, dn)
		for i := range in {
			in[i] = math.Float64frombits(le.Uint64(src[8*i:]))
		}
		var noData float64
		if s.hasNoData && s.nodata == s.nodata {
			noData = s.nodata
		}
		modeKernel(s, a, in, mask, out, noData, func(x, y float64) bool { return x == y || (x != x && y != y) })
		for i, v := range out {
			le.PutUint64(dst[8*i:], math.Float64bits(v))
		}
	}
}

// modeKernel keeps the first value to reach the highest count. It is the generic
// branch of GDALResampleChunk_ModeT.
func modeKernel[T any](s *Step, a args, src []T, mask []byte, out []T, noData T, same func(x, y T) bool) {
	srcW, dstW := s.p.SrcWidth, s.p.DstWidth
	var vals []T
	var counts []uint32
	s.xChunks(func(dx0, dx1, sx0, sx1 int) {
		for dy := a.dy0; dy < a.dy1; dy++ {
			ylo, yhi, _, _ := window(dy, s.ry, a.y1)
			ylo = max(ylo, a.y0)
			if yhi == ylo {
				yhi++
			}
			yhi = min(yhi, a.y1)
			row := out[(dy-a.dy0)*dstW:]
			for dx := dx0; dx < dx1; dx++ {
				xlo, xhi, _, _ := window(dx, s.rx, sx1)
				xlo = max(xlo, sx0)
				if xhi == xlo {
					xhi++
				}
				xhi = min(xhi, sx1)
				vals = vals[:0]
				counts = counts[:0]
				best := 0
				for iy := ylo; iy < yhi; iy++ {
					rowOff := (iy - a.y0) * srcW
					for x := xlo; x < xhi; x++ {
						if mask != nil && mask[rowOff+x] == 0 {
							continue
						}
						v := src[rowOff+x]
						found := false
						for i := range vals {
							if same(vals[i], v) {
								counts[i]++
								if counts[i] > counts[best] {
									best = i
								}
								found = true
								break
							}
						}
						if !found {
							vals = append(vals, v)
							counts = append(counts, 1)
						}
					}
				}
				if len(vals) == 0 {
					row[dx] = noData
				} else {
					row[dx] = vals[best]
				}
			}
		}
	})
}

// modeBytes is the byte branch of GDALResampleChunk_ModeT. It compares with the
// nodata value and, unlike the generic branch, ignores a mask.
func (s *Step) modeBytes(a args, dst, src []byte) {
	srcW, dstW := s.p.SrcWidth, s.p.DstWidth
	var noData byte
	if s.hasNoData && inRange(s.nodata, 0, math.MaxUint8) {
		noData = byte(s.nodata)
	}
	var hist [256]int
	s.xChunks(func(dx0, dx1, sx0, sx1 int) {
		for dy := a.dy0; dy < a.dy1; dy++ {
			ylo, yhi, _, _ := window(dy, s.ry, a.y1)
			ylo = max(ylo, a.y0)
			if yhi == ylo {
				yhi++
			}
			yhi = min(yhi, a.y1)
			row := dst[(dy-a.dy0)*dstW:]
			for dx := dx0; dx < dx1; dx++ {
				xlo, xhi, _, _ := window(dx, s.rx, sx1)
				xlo = max(xlo, sx0)
				if xhi == xlo {
					xhi++
				}
				xhi = min(xhi, sx1)
				clear(hist[:])
				maxCount, best := 0, -1
				for iy := ylo; iy < yhi; iy++ {
					rowOff := (iy - a.y0) * srcW
					for x := xlo; x < xhi; x++ {
						v := src[rowOff+x]
						if !s.hasNoData || v != noData {
							hist[v]++
							if hist[v] > maxCount {
								best = int(v)
								maxCount = hist[v]
							}
						}
					}
				}
				if best < 0 {
					row[dx] = noData
				} else {
					row[dx] = byte(best)
				}
			}
		}
	})
}
