// Package codec holds the TIFF compression registry and the predictors:
// NONE, Deflate (tags 8 and 32946), the TIFF variant of LZW, PackBits, ZSTD
// (50000) and LZMA (34925), and predictors 2 and 3.
//
// NONE, LZW and PackBits produce the same bytes as libtiff, so a tile written
// with them is byte-identical to GDAL's. Deflate, ZSTD and LZMA use Go
// compressors, whose output differs from zlib's, libzstd's and liblzma's but
// decodes to the same values.
//
// Decoders never write outside dst and never allocate more than a bounded
// multiple of len(dst), whatever src holds: dst is the limit a caller checked.
package codec

import (
	"errors"
	"fmt"
	"sort"
	"sync"
)

// The Compression tag values of the registered codecs.
const (
	None       = 1
	LZW        = 5
	Deflate    = 8
	PackBits   = 32773
	DeflateOld = 32946
	LZMA       = 34925
	ZSTD       = 50000
)

// ErrUnsupported is returned for valid TIFF features this library does not support.
var ErrUnsupported = errors.New("codec: unsupported TIFF feature")

// ErrCorrupt is wrapped by the errors decoders return for invalid data.
var ErrCorrupt = errors.New("codec: corrupt data")

func corrupt(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrCorrupt, fmt.Sprintf(format, args...))
}

// Params describes the block a codec works on.
type Params struct {
	// RowBytes is the size of one row of the block. PackBits encodes rows
	// separately; other codecs ignore it.
	RowBytes int
	// BitsPerSample sets the distance of LZMA's delta filter.
	BitsPerSample int
	// Level is the compression level, or 0 for the codec's default: 6 for
	// Deflate and LZMA, and 9 for ZSTD, as in GDAL. Other codecs ignore it.
	Level int
}

// Codec encodes and decodes one block of a TIFF image.
type Codec interface {
	// Decode decodes src into dst, which has exactly the block's decoded
	// size. It returns an error if src holds too little data or is found to
	// be damaged. More data than len(dst) is no error, as in libtiff.
	Decode(dst, src []byte, p Params) error
	// Encode appends the encoded form of src to dst.
	Encode(dst, src []byte, p Params) ([]byte, error)
}

var (
	registryMu sync.RWMutex
	registry   = map[int]Codec{
		None:       noneCodec{},
		LZW:        lzwCodec{},
		Deflate:    deflateCodec{},
		DeflateOld: deflateCodec{},
		PackBits:   packBitsCodec{},
		ZSTD:       zstdCodec{},
		LZMA:       lzmaCodec{},
	}
)

// Register makes a codec available for a Compression tag value, replacing any
// codec registered for it.
func Register(compression int, c Codec) {
	registryMu.Lock()
	defer registryMu.Unlock()
	registry[compression] = c
}

// Lookup returns the codec for a Compression tag value.
func Lookup(compression int) (Codec, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	c, ok := registry[compression]
	return c, ok
}

// Registered returns the Compression tag values with a codec, sorted.
func Registered() []int {
	registryMu.RLock()
	defer registryMu.RUnlock()
	out := make([]int, 0, len(registry))
	for k := range registry {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}

// Decode decodes a block with the codec registered for compression.
func Decode(compression int, dst, src []byte, p Params) error {
	c, ok := Lookup(compression)
	if !ok {
		return fmt.Errorf("%w: %s compression", ErrUnsupported, Name(compression))
	}
	if len(dst) == 0 {
		return nil
	}
	return c.Decode(dst, src, p)
}

// Encode appends the encoded block to dst, with the codec registered for
// compression.
func Encode(compression int, dst, src []byte, p Params) ([]byte, error) {
	c, ok := Lookup(compression)
	if !ok {
		return dst, fmt.Errorf("%w: %s compression", ErrUnsupported, Name(compression))
	}
	return c.Encode(dst, src, p)
}

// names lists the Compression values GDAL names, including ones without a
// codec here, for error messages.
var names = map[int]string{
	None:       "NONE",
	2:          "CCITTRLE",
	3:          "CCITTFAX3",
	4:          "CCITTFAX4",
	LZW:        "LZW",
	6:          "OJPEG",
	7:          "JPEG",
	Deflate:    "DEFLATE",
	PackBits:   "PACKBITS",
	DeflateOld: "DEFLATE",
	LZMA:       "LZMA",
	34887:      "LERC",
	50000:      "ZSTD",
	50001:      "WEBP",
	50002:      "JXL",
	52546:      "JXL",
}

// Name returns the name GDAL gives a Compression tag value.
func Name(compression int) string {
	if n, ok := names[compression]; ok {
		return n
	}
	return fmt.Sprintf("compression %d", compression)
}

type noneCodec struct{}

func (noneCodec) Decode(dst, src []byte, _ Params) error {
	if len(src) < len(dst) {
		return corrupt("%d bytes for a block of %d", len(src), len(dst))
	}
	copy(dst, src)
	return nil
}

func (noneCodec) Encode(dst, src []byte, _ Params) ([]byte, error) {
	return append(dst, src...), nil
}
