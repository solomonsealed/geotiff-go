package overview

import (
	"bytes"
	"encoding/binary"
	"math"
	"runtime"
	"testing"
)

func TestNew(t *testing.T) {
	good := Params{Method: Average, DataType: "uint8", SrcWidth: 4, SrcHeight: 4, DstWidth: 2, DstHeight: 2}
	if _, err := New(good); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Params){
		"method":  func(p *Params) { p.Method = "CUBIC" },
		"type":    func(p *Params) { p.DataType = "complex64" },
		"size":    func(p *Params) { p.SrcWidth = 0 },
		"nodata":  func(p *Params) { p.NoData = "x" },
		"dstsize": func(p *Params) { p.DstHeight = -1 },
	} {
		p := good
		change(&p)
		if _, err := New(p); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestSizes(t *testing.T) {
	got := Sizes(1000, 700, 256)
	want := [][2]int{{500, 350}, {250, 175}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("got %v", got)
	}
	if got := Sizes(100, 100, 512); got != nil {
		t.Errorf("got %v", got)
	}
	// Rounding down, and never to zero.
	got = Sizes(1000, 1, 256)
	for _, s := range got {
		if s[1] != 1 {
			t.Errorf("got %v", got)
		}
	}
}

func run(t *testing.T, p Params, src []byte, mask []byte) []byte {
	t.Helper()
	s, err := New(p)
	if err != nil {
		t.Fatal(err)
	}
	size := s.size
	dst := make([]byte, p.DstWidth*p.DstHeight*size)
	if err := s.Resample(dst, 0, p.DstHeight, src, mask); err != nil {
		t.Fatal(err)
	}
	return dst
}

func TestAverageBytes(t *testing.T) {
	src := []byte{
		10, 20, 100, 110,
		30, 40, 120, 130,
		0, 0, 255, 255,
		1, 1, 255, 254,
	}
	got := run(t, Params{Method: Average, DataType: "uint8", SrcWidth: 4, SrcHeight: 4, DstWidth: 2, DstHeight: 2}, src, nil)
	// (a+b+c+d+2)/4
	want := []byte{25, 115, 1, 255}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestAverageNoData(t *testing.T) {
	const nd = 255
	src := []byte{
		nd, 20, nd, nd,
		40, 60, nd, nd,
	}
	got := run(t, Params{Method: Average, DataType: "uint8", SrcWidth: 4, SrcHeight: 2, DstWidth: 2, DstHeight: 1, NoData: float64(nd)}, src, nil)
	if got[0] != 40 || got[1] != nd {
		t.Fatalf("got %v", got)
	}
	// An average landing on nodata moves off it.
	src = []byte{7, 7, 7, 7}
	got = run(t, Params{Method: Average, DataType: "uint8", SrcWidth: 2, SrcHeight: 2, DstWidth: 1, DstHeight: 1, NoData: 8.0}, []byte{8 - 1, 9, 8 - 1, 9}, nil)
	if got[0] != 9 {
		t.Fatalf("landed on nodata: %v", got)
	}
}

func TestAverageMask(t *testing.T) {
	src := []byte{10, 20, 30, 40}
	mask := []byte{0, 255, 0, 255}
	got := run(t, Params{Method: Average, DataType: "uint8", SrcWidth: 2, SrcHeight: 2, DstWidth: 1, DstHeight: 1}, src, mask)
	if got[0] != 30 {
		t.Fatalf("got %v", got)
	}
	// A mask band is its own mask: any valid pixel makes the result 255.
	got = run(t, Params{Method: Average, DataType: "uint8", IsMask: true, SrcWidth: 2, SrcHeight: 2, DstWidth: 1, DstHeight: 1}, []byte{0, 255, 0, 0}, nil)
	if got[0] != 255 {
		t.Fatalf("mask got %v", got)
	}
	got = run(t, Params{Method: Average, DataType: "uint8", IsMask: true, SrcWidth: 2, SrcHeight: 2, DstWidth: 1, DstHeight: 1}, []byte{0, 0, 0, 0}, nil)
	if got[0] != 0 {
		t.Fatalf("empty mask got %v", got)
	}
}

func f32s(v ...float32) []byte {
	out := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(out[4*i:], math.Float32bits(x))
	}
	return out
}

func TestFloatNaN(t *testing.T) {
	nan := float32(math.NaN())
	got := run(t, Params{Method: Average, DataType: "float32", SrcWidth: 2, SrcHeight: 2, DstWidth: 1, DstHeight: 1, NoData: math.NaN()}, f32s(nan, 2, nan, 4), nil)
	if v := math.Float32frombits(binary.LittleEndian.Uint32(got)); v != 3 {
		t.Fatalf("got %v", v)
	}
	// Without nodata, a NaN spreads.
	got = run(t, Params{Method: Average, DataType: "float32", SrcWidth: 2, SrcHeight: 2, DstWidth: 1, DstHeight: 1}, f32s(nan, 2, 3, 4), nil)
	if v := math.Float32frombits(binary.LittleEndian.Uint32(got)); v == v {
		t.Fatalf("got %v", v)
	}
	// GDAL's mode gives 0 for a window with no valid pixel when nodata is NaN.
	got = run(t, Params{Method: Mode, DataType: "float32", SrcWidth: 2, SrcHeight: 2, DstWidth: 1, DstHeight: 1, NoData: math.NaN()}, f32s(nan, nan, nan, nan), nil)
	if v := math.Float32frombits(binary.LittleEndian.Uint32(got)); v != 0 {
		t.Fatalf("got %v", v)
	}
}

// The lowest float32 is often written as -3.4028235e+38, which as a float64 is lower
// still. It marks nodata pixels all the same, as in GDAL.
func TestLowestFloat32NoData(t *testing.T) {
	const nd = -math.MaxFloat32
	for m, want := range map[Method]float32{Average: 3, Mode: 2} {
		got := run(t, Params{Method: m, DataType: "float32", SrcWidth: 2, SrcHeight: 2, DstWidth: 1, DstHeight: 1, NoData: -3.4028235e+38}, f32s(nd, nd, 2, 4), nil)
		if v := math.Float32frombits(binary.LittleEndian.Uint32(got)); v != want {
			t.Errorf("%s: got %v, want %v", m, v, want)
		}
	}
}

func TestRounding(t *testing.T) {
	// Through float32, half away from zero.
	i16 := func(v ...int16) []byte {
		out := make([]byte, 2*len(v))
		for i, x := range v {
			binary.LittleEndian.PutUint16(out[2*i:], uint16(x))
		}
		return out
	}
	got := run(t, Params{Method: Average, DataType: "int16", SrcWidth: 2, SrcHeight: 2, DstWidth: 1, DstHeight: 1}, i16(1, 2, 2, 1), nil)
	if v := int16(binary.LittleEndian.Uint16(got)); v != 2 {
		t.Fatalf("1.5 became %d", v)
	}
	got = run(t, Params{Method: Average, DataType: "int16", SrcWidth: 2, SrcHeight: 2, DstWidth: 1, DstHeight: 1}, i16(-1, -2, -2, -1), nil)
	if v := int16(binary.LittleEndian.Uint16(got)); v != -2 {
		t.Fatalf("-1.5 became %d", v)
	}
}

func TestNearest(t *testing.T) {
	src := []byte{
		1, 2, 3, 4,
		5, 6, 7, 8,
		9, 10, 11, 12,
		13, 14, 15, 16,
	}
	got := run(t, Params{Method: Nearest, DataType: "uint8", SrcWidth: 4, SrcHeight: 4, DstWidth: 2, DstHeight: 2}, src, nil)
	want := []byte{1, 3, 9, 11}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestMode(t *testing.T) {
	src := []byte{
		1, 1, 2, 3,
		1, 2, 3, 2,
	}
	got := run(t, Params{Method: Mode, DataType: "uint8", SrcWidth: 4, SrcHeight: 2, DstWidth: 2, DstHeight: 1}, src, nil)
	if got[0] != 1 {
		t.Fatalf("got %v", got)
	}
	// A tie goes to the value that reached the count first: 2, 3, 3, 2 reaches two
	// 3s before two 2s.
	if got[1] != 3 {
		t.Fatalf("tie: got %v", got)
	}
	// Bytes ignore a mask and go by nodata.
	got = run(t, Params{Method: Mode, DataType: "uint8", SrcWidth: 2, SrcHeight: 2, DstWidth: 1, DstHeight: 1, NoData: 5.0}, []byte{5, 5, 5, 9}, nil)
	if got[0] != 9 {
		t.Fatalf("nodata: got %v", got)
	}
}

func TestSourceRowsCover(t *testing.T) {
	s, err := New(Params{Method: Average, DataType: "uint8", SrcWidth: 97, SrcHeight: 67, DstWidth: 48, DstHeight: 33})
	if err != nil {
		t.Fatal(err)
	}
	last := 0
	for dy := 0; dy < 33; dy += 8 {
		dy1 := min(dy+8, 33)
		y0, y1 := s.SourceRows(dy, dy1)
		if y0 > last || y1 <= y0 {
			t.Fatalf("rows %d-%d leave a gap after %d", y0, y1, last)
		}
		last = y1
	}
	if last != 67 {
		t.Fatalf("ends at %d", last)
	}
}

func TestBadBuffers(t *testing.T) {
	s, err := New(Params{Method: Average, DataType: "uint16", SrcWidth: 4, SrcHeight: 4, DstWidth: 2, DstHeight: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Resample(make([]byte, 8), 0, 2, make([]byte, 10), nil); err == nil {
		t.Error("no error for a short source")
	}
	if err := s.Resample(make([]byte, 7), 0, 2, make([]byte, 32), nil); err == nil {
		t.Error("no error for a short destination")
	}
	if err := s.Resample(make([]byte, 8), 0, 2, make([]byte, 32), make([]byte, 3)); err == nil {
		t.Error("no error for a short mask")
	}
}

// Every type and method stays in bounds on odd ratios.
func TestAllTypes(t *testing.T) {
	sizes := map[string]int{"uint8": 1, "int8": 1, "uint16": 2, "int16": 2, "uint32": 4, "int32": 4, "float32": 4, "uint64": 8, "int64": 8, "float64": 8}
	for dt, size := range sizes {
		for _, m := range []Method{Nearest, Average, Mode} {
			for _, nd := range []any{nil, 3.0, int64(3), uint64(3), math.NaN()} {
				for _, dims := range [][4]int{{97, 67, 48, 33}, {5, 3, 2, 1}, {64, 48, 32, 24}, {3, 3, 1, 1}, {1000, 1, 500, 1}} {
					p := Params{Method: m, DataType: dt, SrcWidth: dims[0], SrcHeight: dims[1], DstWidth: dims[2], DstHeight: dims[3], NoData: nd, Bands: 2}
					src := make([]byte, dims[0]*dims[1]*size)
					for i := range src {
						src[i] = byte(i * 7)
					}
					run(t, p, src, nil)
				}
			}
		}
	}
}

// FusedArithmetic's default follows the processor: fused on arm64, where GDAL's
// corpus was made, and not elsewhere. A setting overrides it.
func TestFusedArithmeticDefault(t *testing.T) {
	p := Params{Method: Average, DataType: "float64", SrcWidth: 7, SrcHeight: 7, DstWidth: 3, DstHeight: 3}
	src := make([]byte, 49*8)
	for i := range 49 {
		binary.LittleEndian.PutUint64(src[8*i:], math.Float64bits(1/float64(i+3)))
	}
	got := map[string][]byte{}
	for name, fused := range map[string]*bool{"default": nil, "fused": new(true), "unfused": new(false)} {
		p.FusedArithmetic = fused
		got[name] = run(t, p, src, nil)
	}
	if bytes.Equal(got["fused"], got["unfused"]) {
		t.Fatal("the source does not tell the two apart")
	}
	want := "unfused"
	if runtime.GOARCH == "arm64" {
		want = "fused"
	}
	if !bytes.Equal(got["default"], got[want]) {
		t.Errorf("on %s the default is not %s", runtime.GOARCH, want)
	}
}
