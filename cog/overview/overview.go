// Package overview downsamples rasters with nearest, average and mode resampling,
// matched to GDAL's overview builder (GDALRegenerateOverviewsMultiBand in GDAL
// 3.12, which its COG driver uses): the same source windows and weights, the same
// working types and rounding, and the same handling of nodata and masks, including
// where GDAL's behaviour is surprising.
//
// Each level is built from the one above it, one band at a time. Nearest and mode
// results, and average results for 8- and 16-bit unsigned integers, are identical
// to GDAL's. See the consistency directory for what the comparison found for other
// types.
//
// GDAL's code is MIT licensed:
// Copyright (c) 2000, Frank Warmerdam
// Copyright (c) 2007-2010, Even Rouault
package overview

import (
	"encoding/binary"
	"fmt"
	"math"
	"runtime"
)

// Method is a resampling method.
type Method string

// The resampling methods, named as GDAL's OVERVIEW_RESAMPLING option names them.
const (
	Nearest Method = "NEAREST"
	Average Method = "AVERAGE"
	Mode    Method = "MODE"
)

// Params describes one downsampling step of one level to the next.
type Params struct {
	Method              Method
	DataType            string // as zarr-go names it: "uint8", "float32", ...
	SrcWidth, SrcHeight int
	DstWidth, DstHeight int
	// Bands is the number of bands processed together. GDAL's chunk size
	// depends on it, which matters only to the last bit of some float results.
	Bands int
	// NoData is the band's nodata value: nil, or a float64, int64 or uint64. It is
	// rounded to float32 for float32 data.
	NoData any
	// IsMask says the band is its own mask, as a mask of 0s and 255s is, and an alpha
	// band beside bands that have a mask: pixels that are 0 as a byte are invalid.
	IsMask bool
	// FusedArithmetic says whether the average kernel computes its multiply-adds as
	// one operation with a single rounding. Fused reproduces GDAL's arm64 wheels bit
	// for bit, because their compiler fuses them. Rounding twice lands within 4 ULPs
	// of those results; only float64, int64 and uint64 averages differ at all. nil
	// follows the processor: fused on arm64 and not elsewhere. GDAL's x86-64 builds
	// were not compared.
	FusedArithmetic *bool
}

// fusedByDefault is FusedArithmetic's default.
const fusedByDefault = runtime.GOARCH == "arm64"

// Step downsamples rows of a band of one level into rows of the next. It is safe
// for concurrent use, so bands can run in parallel.
type Step struct {
	p      Params
	size   int
	rx, ry float64
	chunkW int
	fused  bool

	hasNoData bool
	nodata    float64
	nodataI   int64
	nodataU   uint64
	// noDataMask says nodata marks invalid pixels: it is set and in the type's
	// range, so GDAL has a nodata mask band.
	noDataMask bool
}

// New checks the parameters and returns a Step.
func New(p Params) (*Step, error) {
	if p.Bands <= 0 {
		p.Bands = 1
	}
	s := &Step{p: p, fused: fusedByDefault}
	if p.FusedArithmetic != nil {
		s.fused = *p.FusedArithmetic
	}
	switch p.Method {
	case Nearest, Average, Mode:
	default:
		return nil, fmt.Errorf("overview: unknown resampling %q", p.Method)
	}
	switch p.DataType {
	case "uint8", "int8":
		s.size = 1
	case "uint16", "int16":
		s.size = 2
	case "uint32", "int32", "float32":
		s.size = 4
	case "uint64", "int64", "float64":
		s.size = 8
	default:
		return nil, fmt.Errorf("overview: unsupported data type %q", p.DataType)
	}
	if p.SrcWidth <= 0 || p.SrcHeight <= 0 || p.DstWidth <= 0 || p.DstHeight <= 0 {
		return nil, fmt.Errorf("overview: sizes %dx%d to %dx%d", p.SrcWidth, p.SrcHeight, p.DstWidth, p.DstHeight)
	}
	s.rx = float64(p.SrcWidth) / float64(p.DstWidth)
	s.ry = float64(p.SrcHeight) / float64(p.DstHeight)
	if err := s.parseNoData(); err != nil {
		return nil, err
	}
	s.chunkW = s.chunkWidth()
	return s, nil
}

// HasNoDataMask reports whether the band's nodata value marks invalid pixels: it has one,
// and its type can hold it.
func (s *Step) HasNoDataMask() bool { return s.noDataMask }

func (s *Step) parseNoData() error {
	switch v := s.p.NoData.(type) {
	case nil:
		return nil
	case float64:
		s.nodata = v
		s.nodataI = saturateI64(v)
		s.nodataU = saturateU64(v)
	case int64:
		s.nodata = float64(v)
		s.nodataI = v
		if v > 0 {
			s.nodataU = uint64(v)
		}
	case uint64:
		s.nodata = float64(v)
		s.nodataU = v
		s.nodataI = int64(min(v, math.MaxInt64))
	default:
		return fmt.Errorf("overview: nodata of type %T", v)
	}
	if s.p.DataType == "float32" {
		// The value that a pixel can hold. The shortest text for the lowest float32 is
		// -3.4028235e+38, which as a float64 is out of a float32's range.
		s.nodata = float64(float32(s.nodata))
	}
	s.hasNoData = true
	s.noDataMask = noDataInRange(s.nodata, s.p.DataType)
	return nil
}

func saturateI64(v float64) int64 {
	switch {
	case v != v:
		return 0
	case v >= math.MaxInt64:
		return math.MaxInt64
	case v <= math.MinInt64:
		return math.MinInt64
	}
	return int64(v)
}

func saturateU64(v float64) uint64 {
	switch {
	case v != v || v <= 0:
		return 0
	case v >= math.MaxUint64:
		return math.MaxUint64
	}
	return uint64(v)
}

// noDataInRange is GDALNoDataMaskBand::IsNoDataInRange.
func noDataInRange(v float64, dt string) bool {
	switch dt {
	case "uint8":
		return inRange(v, 0, math.MaxUint8)
	case "int8":
		return inRange(v, math.MinInt32, math.MaxInt32) // a 32-bit work type
	case "uint16":
		return inRange(v, 0, math.MaxUint16)
	case "int16":
		return inRange(v, math.MinInt16, math.MaxInt16)
	case "uint32":
		return inRange(v, 0, math.MaxUint32)
	case "int32":
		return inRange(v, math.MinInt32, math.MaxInt32)
	case "uint64":
		return inRange(v, 0, math.MaxUint64)
	case "int64":
		return inRange(v, math.MinInt64, math.MaxInt64)
	case "float32":
		return v != v || math.IsInf(v, 0) || inRange(v, -math.MaxFloat32, math.MaxFloat32)
	}
	return true
}

func inRange(v, lo, hi float64) bool { return v >= lo && v <= hi }

// chunkWidth follows GDALRegenerateOverviewsMultiBand: it grows the destination
// chunk from GDAL's default overview block of 128 pixels while the source pixels
// fit 10 MiB. A chunk's width matters only to which fast path a float result takes.
func (s *Step) chunkWidth() int {
	const block = 128
	workSize := s.size
	if s.p.Method == Average {
		switch s.p.DataType {
		case "uint8":
			workSize = 1
		case "uint16":
			workSize = 2
		case "int8", "int16", "float32":
			workSize = 4
		default:
			workSize = 8
		}
	}
	chunk := block
	fullY := int(min(float64(s.p.SrcHeight), 2+block*s.ry))
	for chunk < s.p.DstWidth {
		fullX := int(min(float64(s.p.SrcWidth), 2+2*float64(chunk)*s.rx))
		if s.p.Bands > 10<<20/fullX/fullY/workSize {
			break
		}
		chunk *= 2
	}
	return min(chunk, s.p.DstWidth)
}

// SourceRows returns the source rows [y0, y1) needed for destination rows
// [dy0, dy1).
func (s *Step) SourceRows(dy0, dy1 int) (y0, y1 int) {
	y0 = int(float64(dy0) * s.ry)
	y1 = int(math.Ceil(float64(dy1) * s.ry))
	if y1 > s.p.SrcHeight || dy1 == s.p.DstHeight {
		y1 = s.p.SrcHeight
	}
	return y0, y1
}

// Resample computes destination rows [dy0, dy1) of one band into dst, which holds
// (dy1-dy0)*DstWidth elements. src holds the band's source rows from SourceRows
// (dy0, dy1), little-endian. mask, if not nil, holds one byte per source pixel,
// 0 where the pixel is invalid; a nil mask means the band's nodata value decides.
func (s *Step) Resample(dst []byte, dy0, dy1 int, src []byte, mask []byte) error {
	y0, y1 := s.SourceRows(dy0, dy1)
	rows := y1 - y0
	if want := rows * s.p.SrcWidth * s.size; len(src) != want {
		return fmt.Errorf("overview: %d bytes of source for %d rows of %d", len(src), rows, s.p.SrcWidth)
	}
	if want := (dy1 - dy0) * s.p.DstWidth * s.size; len(dst) != want {
		return fmt.Errorf("overview: %d bytes of destination for %d rows of %d", len(dst), dy1-dy0, s.p.DstWidth)
	}
	if mask != nil && len(mask) != rows*s.p.SrcWidth {
		return fmt.Errorf("overview: %d bytes of mask for %d rows of %d", len(mask), rows, s.p.SrcWidth)
	}
	a := args{dy0: dy0, dy1: dy1, y0: y0, y1: y1}
	switch s.p.Method {
	case Nearest:
		s.nearest(a, dst, src)
		return nil
	case Mode:
		s.mode(a, dst, src, s.pixelMask(src, mask))
		return nil
	}
	s.average(a, dst, src, s.pixelMask(src, mask))
	return nil
}

type args struct {
	dy0, dy1 int
	y0, y1   int
}

// xChunks calls f for each destination chunk across the row.
func (s *Step) xChunks(f func(dx0, dx1, sx0, sx1 int)) {
	for dx0 := 0; dx0 < s.p.DstWidth; dx0 += s.chunkW {
		dx1 := min(dx0+s.chunkW, s.p.DstWidth)
		sx0 := int(float64(dx0) * s.rx)
		sx1 := int(math.Ceil(float64(dx1) * s.rx))
		if sx1 > s.p.SrcWidth || dx1 == s.p.DstWidth {
			sx1 = s.p.SrcWidth
		}
		f(dx0, dx1, sx0, sx1)
	}
}

// nearest is GDALResampleChunk_NearT, which needs no knowledge of the type.
func (s *Step) nearest(a args, dst, src []byte) {
	size := s.size
	srcW, dstW := s.p.SrcWidth, s.p.DstWidth
	xoff := make([]int, dstW)
	for x := range xoff {
		xoff[x] = min(int(0.5+float64(float64(x)*s.rx)), srcW-1)
	}
	for dy := a.dy0; dy < a.dy1; dy++ {
		sy := int(0.5 + float64(float64(dy)*s.ry))
		sy = max(sy, a.y0)
		sy = min(sy, a.y1-1)
		row := src[(sy-a.y0)*srcW*size:]
		out := dst[(dy-a.dy0)*dstW*size:]
		switch size {
		case 1:
			for x, sx := range xoff {
				out[x] = row[sx]
			}
		default:
			for x, sx := range xoff {
				copy(out[x*size:(x+1)*size], row[sx*size:(sx+1)*size])
			}
		}
	}
}

// window returns the source pixels [lo, hi) a destination pixel covers along one
// axis, with GDAL's epsilon: the same in the average and mode kernels.
func window(i int, ratio float64, limit int) (lo, hi int, off, off2 float64) {
	// The conversions keep Go from fusing these products into what uses them, which
	// it may do across statements on some processors.
	off = float64(float64(i) * ratio)
	off2 = float64(float64(i+1) * ratio)
	lo = int(off + 1e-8)
	hi = int(math.Ceil(off2 - 1e-8))
	if hi == lo {
		hi++
	}
	hi = min(hi, limit)
	return lo, hi, off, off2
}

// pixelMask returns which source pixels are valid: the given mask, the band itself
// if it is a mask, what its nodata value says, or nil if all are valid.
func (s *Step) pixelMask(src, mask []byte) []byte {
	if s.p.IsMask {
		return s.ownMask(src)
	}
	if mask != nil {
		return mask
	}
	if !s.noDataMask {
		return nil
	}
	n := len(src) / s.size
	out := make([]byte, n)
	le := binary.LittleEndian
	set := func(i int, nodata bool) {
		if !nodata {
			out[i] = 255
		}
	}
	switch s.p.DataType {
	case "uint8":
		v := uint8(s.nodata)
		for i := range n {
			set(i, src[i] == v)
		}
	case "int8":
		v := int32(s.nodata)
		for i := range n {
			set(i, int32(int8(src[i])) == v)
		}
	case "uint16":
		v := uint16(s.nodata)
		for i := range n {
			set(i, le.Uint16(src[2*i:]) == v)
		}
	case "int16":
		v := int16(s.nodata)
		for i := range n {
			set(i, int16(le.Uint16(src[2*i:])) == v)
		}
	case "uint32":
		v := uint32(s.nodata)
		for i := range n {
			set(i, le.Uint32(src[4*i:]) == v)
		}
	case "int32":
		v := int32(s.nodata)
		for i := range n {
			set(i, int32(le.Uint32(src[4*i:])) == v)
		}
	case "uint64":
		for i := range n {
			set(i, le.Uint64(src[8*i:]) == s.nodataU)
		}
	case "int64":
		for i := range n {
			set(i, int64(le.Uint64(src[8*i:])) == s.nodataI)
		}
	case "float32":
		v := float32(s.nodata)
		nan := s.nodata != s.nodata
		for i := range n {
			f := math.Float32frombits(le.Uint32(src[4*i:]))
			set(i, (nan && f != f) || realEqual32(f, v))
		}
	case "float64":
		nan := s.nodata != s.nodata
		for i := range n {
			f := math.Float64frombits(le.Uint64(src[8*i:]))
			set(i, (nan && f != f) || realEqual64(f, s.nodata))
		}
	}
	return out
}

// ownMask returns which pixels of a mask or an alpha band are valid. GDAL reads the band
// as bytes for this, which rounds, and makes 0 of a negative value and of NaN.
func (s *Step) ownMask(src []byte) []byte {
	if s.p.DataType == "uint8" {
		return src
	}
	le := binary.LittleEndian
	out := make([]byte, len(src)/s.size)
	for i := range out {
		v := src[s.size*i:]
		var valid bool
		switch s.p.DataType {
		case "int8":
			valid = int8(v[0]) > 0
		case "uint16":
			valid = le.Uint16(v) > 0
		case "int16":
			valid = int16(le.Uint16(v)) > 0
		case "uint32":
			valid = le.Uint32(v) > 0
		case "int32":
			valid = int32(le.Uint32(v)) > 0
		case "uint64":
			valid = le.Uint64(v) > 0
		case "int64":
			valid = int64(le.Uint64(v)) > 0
		case "float32":
			valid = math.Float32frombits(le.Uint32(v))+0.5 >= 1
		case "float64":
			valid = math.Float64frombits(le.Uint64(v))+0.5 >= 1
		}
		if valid {
			out[i] = 255
		}
	}
	return out
}

// realEqual32 is GDAL's ARE_REAL_EQUAL for floats, with 2 ULPs of tolerance.
func realEqual32(a, b float32) bool {
	const eps = 1.1920929e-07
	return a == b || abs32(a-b) < float32(float32(eps*abs32(a+b))*2)
}

func abs32(v float32) float32 {
	if v < 0 {
		return -v
	}
	return v
}

// realEqual64 is GDAL's ARE_REAL_EQUAL for doubles.
func realEqual64(a, b float64) bool {
	const eps = 2.220446049250313e-16
	return a == b || math.Abs(a-b) < float64(float64(eps*math.Abs(a+b))*2)
}

// Sizes returns the overview sizes GDAL's COG driver builds for an image: each
// half the last, rounding down, until both sides fit in threshold.
func Sizes(width, height, threshold int) [][2]int {
	var out [][2]int
	for width > threshold || height > threshold {
		width /= 2
		height /= 2
		width = max(width, 1)
		height = max(height, 1)
		out = append(out, [2]int{width, height})
	}
	return out
}
