package codec

import (
	"bytes"
	"testing"
)

// fuzzDecoder checks that a decoder returns an error, and never panics or
// writes past dst, on any data.
func fuzzDecoder(f *testing.F, comp int) {
	for _, block := range testBlocks() {
		if len(block) > 4096 {
			block = block[:4096]
		}
		enc, err := Encode(comp, nil, block, Params{RowBytes: 64, BitsPerSample: 8})
		if err != nil {
			f.Fatal(err)
		}
		f.Add(enc, uint16(len(block)))
	}
	f.Fuzz(func(t *testing.T, src []byte, n uint16) {
		// Guard bytes past the end of the block catch a stray write.
		buf := make([]byte, int(n)+16)
		dst := buf[:n:n]
		err := Decode(comp, dst, src, Params{RowBytes: 64, BitsPerSample: 8})
		_ = err
		if !bytes.Equal(buf[n:], make([]byte, 16)) {
			t.Fatal("decoder wrote past the block")
		}
	})
}

func FuzzDecodeLZW(f *testing.F)      { fuzzDecoder(f, LZW) }
func FuzzDecodePackBits(f *testing.F) { fuzzDecoder(f, PackBits) }
func FuzzDecodeDeflate(f *testing.F)  { fuzzDecoder(f, Deflate) }
func FuzzDecodeZSTD(f *testing.F)     { fuzzDecoder(f, ZSTD) }
func FuzzDecodeLZMA(f *testing.F)     { fuzzDecoder(f, LZMA) }

// FuzzRoundTrip checks that what the encoders write, the decoders read.
func FuzzRoundTrip(f *testing.F) {
	f.Add([]byte("hello hello hello"), uint8(3))
	f.Fuzz(func(t *testing.T, data []byte, row uint8) {
		if len(data) > 1<<16 {
			return
		}
		p := Params{RowBytes: int(row) + 1, BitsPerSample: 8}
		for _, comp := range Registered() {
			enc, err := Encode(comp, nil, data, p)
			if err != nil {
				t.Fatalf("%s: %v", Name(comp), err)
			}
			got := make([]byte, len(data))
			if err := Decode(comp, got, enc, p); err != nil {
				t.Fatalf("%s: %v", Name(comp), err)
			}
			if !bytes.Equal(got, data) {
				t.Fatalf("%s: round trip differs", Name(comp))
			}
		}
	})
}

// FuzzPredictor checks that predictors never panic on any combination of row
// and sample sizes, and that what passes the check round-trips.
func FuzzPredictor(f *testing.F) {
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7, 8}, uint8(2), uint16(8), uint8(2), uint8(1), false)
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7, 8}, uint8(3), uint16(8), uint8(4), uint8(1), true)
	f.Fuzz(func(t *testing.T, data []byte, pred uint8, row uint16, size, stride uint8, float bool) {
		p := PredictorParams{Predictor: int(pred), RowBytes: int(row), SampleBytes: int(size), Stride: int(stride), Float: float}
		orig := bytes.Clone(data)
		if err := ApplyPredictor(data, p); err != nil {
			return
		}
		if err := UndoPredictor(data, p); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(data, orig) {
			t.Fatalf("%+v: round trip differs", p)
		}
	})
}
