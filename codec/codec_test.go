package codec

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"testing"

	"github.com/klauspost/compress/zlib"
)

// testBlocks returns buffers of the kinds that exercise different paths of the
// codecs: empty, constant, ramps, runs and noise.
func testBlocks() map[string][]byte {
	rng := rand.New(rand.NewPCG(1, 2))
	noise := make([]byte, 70000)
	for i := range noise {
		noise[i] = byte(rng.Uint32())
	}
	ramp := make([]byte, 70000)
	for i := range ramp {
		ramp[i] = byte(i)
	}
	runs := make([]byte, 0, 70000)
	for len(runs) < 70000 {
		runs = append(runs, bytes.Repeat([]byte{byte(rng.Uint32())}, 1+rng.IntN(300))...)
	}
	return map[string][]byte{
		"one":      {42},
		"two":      {1, 2},
		"constant": bytes.Repeat([]byte{7}, 70000),
		"ramp":     ramp,
		"runs":     runs,
		"noise":    noise,
	}
}

func TestRoundTrip(t *testing.T) {
	for _, comp := range Registered() {
		for name, block := range testBlocks() {
			p := Params{RowBytes: 256, BitsPerSample: 8}
			enc, err := Encode(comp, nil, block, p)
			if err != nil {
				t.Fatalf("%s %s: encoding: %v", Name(comp), name, err)
			}
			got := make([]byte, len(block))
			if err := Decode(comp, got, enc, p); err != nil {
				t.Fatalf("%s %s: decoding: %v", Name(comp), name, err)
			}
			if !bytes.Equal(got, block) {
				t.Fatalf("%s %s: decoded data differs", Name(comp), name)
			}
		}
	}
}

// A decoder given too little data must fail, and given too much must keep the
// start, as libtiff does.
func TestShortAndLongBlocks(t *testing.T) {
	block := testBlocks()["ramp"][:4096]
	for _, comp := range Registered() {
		p := Params{RowBytes: 64, BitsPerSample: 8}
		enc, err := Encode(comp, nil, block, p)
		if err != nil {
			t.Fatal(err)
		}
		long := make([]byte, len(block)+1)
		if err := Decode(comp, long, enc, p); err == nil {
			t.Errorf("%s: no error for a block larger than the data", Name(comp))
		}
		short := make([]byte, len(block)/2)
		if err := Decode(comp, short, enc, p); err != nil {
			t.Errorf("%s: %v for a block smaller than the data", Name(comp), err)
		} else if !bytes.Equal(short, block[:len(short)]) {
			t.Errorf("%s: wrong data for a block smaller than the data", Name(comp))
		}
	}
}

func TestDecodeCutOff(t *testing.T) {
	block := testBlocks()["noise"][:4096]
	for _, comp := range Registered() {
		p := Params{RowBytes: 64, BitsPerSample: 8}
		enc, err := Encode(comp, nil, block, p)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(block))
		if err := Decode(comp, got, enc[:len(enc)/2], p); err == nil {
			t.Errorf("%s: no error for half a stream", Name(comp))
		} else if !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: %v is not ErrCorrupt", Name(comp), err)
		}
	}
}

// A Deflate stream can end in more ways than one. Some writers leave the checksum out,
// cut it off or never finish the stream, and some put more rows into the last strip than
// the image has left. All of those decode, as they do with zlib, but not a stream that is
// damaged.
func TestDeflateStreamEnds(t *testing.T) {
	data := testBlocks()["runs"]
	block := data[:4096]
	encode := func(data []byte, end func(*zlib.Writer) error) []byte {
		var b bytes.Buffer
		w := zlib.NewWriter(&b)
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := end(w); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	wrongSum := func(enc []byte) []byte {
		enc = bytes.Clone(enc)
		enc[len(enc)-1] ^= 1
		return enc
	}
	enc := encode(block, (*zlib.Writer).Close)
	long := encode(data[:6000], (*zlib.Writer).Close)
	for _, c := range []struct {
		name string
		src  []byte
		ok   bool
	}{
		{"finished", enc, true},
		{"with bytes after the checksum", append(bytes.Clone(enc), 1, 2, 3, 4, 5), true},
		{"without a checksum", enc[:len(enc)-4], true},
		{"with half a checksum", enc[:len(enc)-2], true},
		{"never finished", encode(block, (*zlib.Writer).Flush), true},
		{"with a wrong checksum", wrongSum(enc), false},
		{"longer", long, true},
		{"longer, without a checksum", long[:len(long)-4], true},
		{"longer, with a wrong checksum", wrongSum(long), false},
		{"longer, cut off", long[:len(long)-20], false},
		// Only as much again as the block holds is read past it.
		{"far longer, with a wrong checksum", wrongSum(encode(data[:12000], (*zlib.Writer).Close)), true},
	} {
		got := make([]byte, len(block))
		err := Decode(Deflate, got, c.src, Params{})
		if c.ok && err != nil || !c.ok && !errors.Is(err, ErrCorrupt) {
			t.Errorf("a stream %s: got the error %v", c.name, err)
		}
		if c.ok && !bytes.Equal(got, block) {
			t.Errorf("a stream %s: wrong data", c.name)
		}
	}
}

// A damaged Deflate block has to give an error and not wrong bytes. Adler-32 is a weak
// checksum, so a few changes may get past it.
func TestDeflateDamage(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	block := make([]byte, 128*128)
	for i := range block {
		block[i] = byte(i/128/8) + byte(rng.IntN(16))
	}
	enc, err := Encode(Deflate, nil, block, Params{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		damage func(b []byte, at int)
	}{
		{"one changed bit", func(b []byte, at int) { b[at] ^= 1 << rng.IntN(8) }},
		{"zeros from some byte on, as after a copy that broke off", func(b []byte, at int) { clear(b[at:]) }},
	} {
		const tries = 300
		wrong := 0
		got := make([]byte, len(block))
		for range tries {
			bad := bytes.Clone(enc)
			c.damage(bad, 2+rng.IntN(len(bad)-6)) // between the header and the checksum
			if err := Decode(Deflate, got, bad, Params{}); err == nil && !bytes.Equal(got, block) {
				wrong++
			}
		}
		if wrong > tries/100 {
			t.Errorf("%s: %d of %d blocks decode to wrong bytes without an error", c.name, wrong, tries)
		}
	}
}

func TestUnknownCompression(t *testing.T) {
	err := Decode(7, make([]byte, 1), []byte{0}, Params{})
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("got %v", err)
	}
	if _, err := Encode(7, nil, []byte{0}, Params{}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("got %v", err)
	}
}

// The example of TIFF 6.0, section 13: the codes 256, 7, 258, 8, 8, 258, 6, 6,
// 257 in 9 bits decode to 7 7 7 8 8 7 7 6 6.
func TestLZWSpecExample(t *testing.T) {
	codes := []int{256, 7, 258, 8, 8, 258, 6, 6, 257}
	var data uint64
	var nbits int
	var enc []byte
	for _, c := range codes {
		data = data<<9 | uint64(c)
		nbits += 9
		for nbits >= 8 {
			enc = append(enc, byte(data>>(nbits-8)))
			nbits -= 8
		}
	}
	if nbits > 0 {
		enc = append(enc, byte(data<<(8-nbits)))
	}
	got := make([]byte, 9)
	if err := lzwDecode(got, enc); err != nil {
		t.Fatal(err)
	}
	want := []byte{7, 7, 7, 8, 8, 7, 7, 6, 6}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if e := lzwEncode(nil, want); !bytes.Equal(e, enc) {
		t.Fatalf("encoded %x, want %x", e, enc)
	}
}

// Enough data to fill the table several times, across code widths.
func TestLZWTableClears(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	block := make([]byte, 1<<20)
	for i := range block {
		block[i] = byte(rng.IntN(5))
	}
	enc := lzwEncode(nil, block)
	got := make([]byte, len(block))
	if err := lzwDecode(got, enc); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, block) {
		t.Fatal("decoded data differs")
	}
}

func TestLZWNeedsClearCode(t *testing.T) {
	// Starting without a clear code is an error, as in libtiff.
	got := make([]byte, 4)
	if err := lzwDecode(got, []byte{0x40, 0x20, 0x10, 0x08}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("got %v", err)
	}
}

func TestPackBits(t *testing.T) {
	// From TIFF 6.0, section 9, as libtiff encodes it.
	row := []byte{0xAA, 0xAA, 0xAA, 0x80, 0x00, 0x2A, 0xAA, 0xAA, 0xAA, 0xAA, 0x80, 0x00, 0x2A, 0x22, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}
	enc, err := packBitsCodec{}.Encode(nil, row, Params{})
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(row))
	if err := (packBitsCodec{}).Decode(got, enc, Params{}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, row) {
		t.Fatalf("got %x", got)
	}
	// Runs do not span rows.
	two := bytes.Repeat([]byte{5}, 8)
	enc, _ = packBitsCodec{}.Encode(nil, two, Params{RowBytes: 4})
	if want := []byte{0xfd, 5, 0xfd, 5}; !bytes.Equal(enc, want) {
		t.Fatalf("got %x, want %x", enc, want)
	}
}

func TestPredictors(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	for _, c := range []struct {
		pred, size, stride int
		float              bool
	}{
		{2, 1, 1, false}, {2, 1, 3, false}, {2, 2, 1, false}, {2, 2, 4, false},
		{2, 4, 2, false}, {2, 8, 1, false}, {3, 2, 1, true}, {3, 4, 1, true},
		{3, 4, 3, true}, {3, 8, 1, true}, {3, 8, 2, true},
	} {
		rowBytes := 16 * c.size * c.stride
		data := make([]byte, 5*rowBytes)
		for i := range data {
			data[i] = byte(rng.Uint32())
		}
		p := PredictorParams{Predictor: c.pred, RowBytes: rowBytes, SampleBytes: c.size, Stride: c.stride, Float: c.float}
		enc := bytes.Clone(data)
		if err := ApplyPredictor(enc, p); err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(enc, data) {
			t.Errorf("%+v: the predictor did nothing", c)
		}
		if err := UndoPredictor(enc, p); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(enc, data) {
			t.Errorf("%+v: round trip differs", c)
		}
	}
}

// undoByDefinition undoes a predictor as its definition says, byte after byte.
func undoByDefinition(data []byte, p PredictorParams) {
	size, n := p.SampleBytes, p.RowBytes
	for ; len(data) >= n; data = data[n:] {
		row := data[:n]
		if p.Predictor == PredictorHorizontal {
			// A sample is stored as its difference from the one a pixel before it.
			for i := size * p.Stride; i < n; i += size {
				carry := 0
				for b := range size {
					sum := int(row[i+b]) + int(row[i+b-size*p.Stride]) + carry
					row[i+b], carry = byte(sum), sum>>8
				}
			}
			continue
		}
		// First come the highest bytes of all samples, then the next lower ones and so
		// on, and each byte is stored as its difference from the one Stride before it.
		for i := p.Stride; i < n; i++ {
			row[i] += row[i-p.Stride]
		}
		planes := bytes.Clone(row)
		for i := range row {
			row[i] = planes[(size-1-i%size)*(n/size)+i/size]
		}
	}
}

// Every sample size, with numbers of bands and lengths of rows on both sides of where
// the loops change.
func TestPredictorsByDefinition(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 8))
	for _, pred := range []int{PredictorHorizontal, PredictorFloatingPoint} {
		for _, size := range []int{1, 2, 3, 4, 8} {
			for _, stride := range []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 15, 16, 17} {
				for _, width := range []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 15, 16, 17, 1000} {
					p := PredictorParams{Predictor: pred, RowBytes: size * stride * width, SampleBytes: size, Stride: stride, Float: true}
					if p.Check() != nil {
						continue // no predictor for this size
					}
					data := make([]byte, 2*p.RowBytes+1) // two rows, and a byte that is in none
					for i := range data {
						data[i] = byte(rng.Uint32())
					}
					got, want := bytes.Clone(data), bytes.Clone(data)
					if err := UndoPredictor(got, p); err != nil {
						t.Fatal(err)
					}
					undoByDefinition(want, p)
					if !bytes.Equal(got, want) {
						t.Fatalf("%+v: undone to % x, want % x", p, got, want)
					}
					if err := ApplyPredictor(got, p); err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(got, data) {
						t.Fatalf("%+v: applied to % x, want % x", p, got, data)
					}
				}
			}
		}
	}
}

// Undoing a predictor allocates one row at most, however many rows a tile has.
func TestPredictorAllocations(t *testing.T) {
	data := make([]byte, 512*2048)
	for pred, want := range map[int]float64{PredictorHorizontal: 0, PredictorFloatingPoint: 1} {
		p := PredictorParams{Predictor: pred, RowBytes: 2048, SampleBytes: 4, Stride: 1, Float: true}
		got := testing.AllocsPerRun(10, func() {
			if err := UndoPredictor(data, p); err != nil {
				t.Fatal(err)
			}
		})
		if got != want {
			t.Errorf("predictor %d: %v allocations for a tile, want %v", pred, got, want)
		}
	}
}

// Worked by hand from the Technical Note's description: one row of two
// float32s, 1.0 (3f 80 00 00) and 2.0 (40 00 00 00) become the byte planes
// 3f 40, 80 00, 00 00, 00 00, then differences.
func TestFloatingPointPredictorBytes(t *testing.T) {
	row := []byte{0, 0, 0x80, 0x3f, 0, 0, 0, 0x40}
	p := PredictorParams{Predictor: 3, RowBytes: 8, SampleBytes: 4, Stride: 1, Float: true}
	if err := ApplyPredictor(row, p); err != nil {
		t.Fatal(err)
	}
	want := []byte{0x3f, 0x01, 0x40, 0x80, 0, 0, 0, 0}
	if !bytes.Equal(row, want) {
		t.Fatalf("got %x, want %x", row, want)
	}
}

func TestPredictorChecks(t *testing.T) {
	for _, p := range []PredictorParams{
		{Predictor: 2, RowBytes: 3, SampleBytes: 3, Stride: 1},
		{Predictor: 3, RowBytes: 4, SampleBytes: 4, Stride: 1},
		{Predictor: 3, RowBytes: 1, SampleBytes: 1, Stride: 1, Float: true},
		{Predictor: 9, RowBytes: 1, SampleBytes: 1, Stride: 1},
		{Predictor: 2, RowBytes: 3, SampleBytes: 2, Stride: 1},
	} {
		if err := UndoPredictor(make([]byte, 16), p); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%+v: got %v", p, err)
		}
	}
}

func TestSwapAndReverse(t *testing.T) {
	b := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	SwapBytes(b, 2)
	if !bytes.Equal(b, []byte{2, 1, 4, 3, 6, 5, 8, 7}) {
		t.Fatal(b)
	}
	SwapBytes(b, 2)
	SwapBytes(b, 4)
	if !bytes.Equal(b, []byte{4, 3, 2, 1, 8, 7, 6, 5}) {
		t.Fatal(b)
	}
	SwapBytes(b, 4)
	SwapBytes(b, 8)
	if !bytes.Equal(b, []byte{8, 7, 6, 5, 4, 3, 2, 1}) {
		t.Fatal(b)
	}
	r := []byte{0x01, 0x80, 0xF0}
	ReverseBits(r)
	if !bytes.Equal(r, []byte{0x80, 0x01, 0x0F}) {
		t.Fatal(r)
	}
}

func TestLZMADictCode(t *testing.T) {
	for c := byte(0); c <= 40; c++ {
		s, err := lzma2DictSize(c)
		if err != nil {
			t.Fatal(err)
		}
		if got := lzma2DictCode(s); got != c {
			t.Errorf("size %d: code %d, want %d", s, got, c)
		}
	}
	if _, err := lzma2DictSize(41); err == nil {
		t.Error("no error for code 41")
	}
}

// Goroutines that encode ZSTD tiles don't wait for one another: an encoder encodes one
// block at a time, so each has its own.
func TestZSTDEncoders(t *testing.T) {
	for _, level := range []int{1, 3, 9, 22} {
		a, err := zstdEncoder(level)
		if err != nil {
			t.Fatal(err)
		}
		b, err := zstdEncoder(level)
		if err != nil {
			t.Fatal(err)
		}
		if a == b {
			t.Errorf("level %d: two goroutines share an encoder", level)
		}
	}
}

func benchmarkEncode(b *testing.B, comp int) {
	block := make([]byte, 512*512*2)
	rng := rand.New(rand.NewPCG(7, 8))
	for i := range block {
		block[i] = byte(i/64) + byte(rng.IntN(4))
	}
	b.SetBytes(int64(len(block)))
	var out []byte
	for b.Loop() {
		var err error
		out, err = Encode(comp, out[:0], block, Params{RowBytes: 1024, BitsPerSample: 16})
		if err != nil {
			b.Fatal(err)
		}
	}
}

func benchmarkDecode(b *testing.B, comp int) {
	block := make([]byte, 512*512*2)
	rng := rand.New(rand.NewPCG(7, 8))
	for i := range block {
		block[i] = byte(i/64) + byte(rng.IntN(4))
	}
	enc, err := Encode(comp, nil, block, Params{RowBytes: 1024, BitsPerSample: 16})
	if err != nil {
		b.Fatal(err)
	}
	dst := make([]byte, len(block))
	b.SetBytes(int64(len(block)))
	for b.Loop() {
		if err := Decode(comp, dst, enc, Params{RowBytes: 1024, BitsPerSample: 16}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeLZW(b *testing.B)      { benchmarkEncode(b, LZW) }
func BenchmarkEncodeDeflate(b *testing.B)  { benchmarkEncode(b, Deflate) }
func BenchmarkEncodePackBits(b *testing.B) { benchmarkEncode(b, PackBits) }
func BenchmarkEncodeZSTD(b *testing.B)     { benchmarkEncode(b, ZSTD) }
func BenchmarkEncodeLZMA(b *testing.B)     { benchmarkEncode(b, LZMA) }
func BenchmarkDecodeLZW(b *testing.B)      { benchmarkDecode(b, LZW) }
func BenchmarkDecodeDeflate(b *testing.B)  { benchmarkDecode(b, Deflate) }
func BenchmarkDecodePackBits(b *testing.B) { benchmarkDecode(b, PackBits) }
func BenchmarkDecodeZSTD(b *testing.B)     { benchmarkDecode(b, ZSTD) }
func BenchmarkDecodeLZMA(b *testing.B)     { benchmarkDecode(b, LZMA) }
