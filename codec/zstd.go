package codec

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/klauspost/compress/zstd"
)

const defaultZSTDLevel = 9

// zstdMaxWindow is libzstd's default limit on a decoder's window.
const zstdMaxWindow = 1 << 27

type zstdCodec struct{}

// zstdDecoder decodes whole frames for any number of goroutines at once.
// DecodeAll stops at the capacity it is given, so a frame cannot grow past the
// block it decodes into.
var zstdDecoder = sync.OnceValues(func() (*zstd.Decoder, error) {
	return zstd.NewReader(nil,
		zstd.WithDecoderConcurrency(0),
		zstd.WithDecoderLowmem(true),
		zstd.WithDecoderMaxWindow(zstdMaxWindow),
		zstd.WithDecodeAllCapLimit(true))
})

func (zstdCodec) Decode(dst, src []byte, _ Params) error {
	d, err := zstdDecoder()
	if err != nil {
		return err
	}
	out, err := d.DecodeAll(src, dst[:0:len(dst)])
	if errors.Is(err, zstd.ErrDecoderSizeExceeded) {
		// The frame holds more than the block: libtiff keeps the start.
		return zstdDecodePrefix(dst, src)
	}
	if err != nil {
		return corrupt("ZSTD: %v", err)
	}
	if len(out) < len(dst) {
		return corrupt("ZSTD: not enough data (short %d bytes)", len(dst)-len(out))
	}
	return nil
}

// zstdDecodePrefix decodes the first len(dst) bytes of a frame, one block at a
// time. Unlike DecodeAll, this holds the frame's window in memory, so it allows
// only what libzstd's compression levels use or what fits the block.
func zstdDecodePrefix(dst, src []byte) error {
	d, err := zstd.NewReader(bytes.NewReader(src),
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderLowmem(true),
		zstd.WithDecoderMaxWindow(uint64(max(2*len(dst), 8<<20))))
	if err != nil {
		return corrupt("ZSTD: %v", err)
	}
	defer d.Close()
	if _, err := io.ReadFull(d, dst); err != nil {
		return corrupt("ZSTD: %v", err)
	}
	return nil
}

// zstdEncoders holds the encoders that are not in use, by level. An encoder encodes one
// block at a time, so each goroutine takes one of its own.
var zstdEncoders [zstd.SpeedBestCompression + 1]sync.Pool

// zstdEncoder returns an encoder for the caller alone, who gives it back to the pool of
// its level.
func zstdEncoder(level int) (*zstd.Encoder, error) {
	l := zstd.EncoderLevelFromZstd(level)
	if e, ok := zstdEncoders[l].Get().(*zstd.Encoder); ok {
		return e, nil
	}
	return zstd.NewWriter(nil,
		zstd.WithEncoderLevel(l),
		zstd.WithEncoderConcurrency(1),
		zstd.WithLowerEncoderMem(true))
}

func (zstdCodec) Encode(dst, src []byte, p Params) ([]byte, error) {
	level := p.Level
	if level == 0 {
		level = defaultZSTDLevel
	}
	if level < 1 || level > 22 {
		return dst, fmt.Errorf("codec: ZSTD level %d", level)
	}
	e, err := zstdEncoder(level)
	if err != nil {
		return dst, err
	}
	defer zstdEncoders[zstd.EncoderLevelFromZstd(level)].Put(e)
	return e.EncodeAll(src, dst), nil
}
