package codec

import (
	"bytes"
	"encoding/binary"
	"hash/adler32"
	"io"
	"sync"

	"github.com/klauspost/compress/flate"
	"github.com/klauspost/compress/zlib"
)

const defaultDeflateLevel = 6

type deflateCodec struct{}

// inflater reads the Deflate data of a zlib stream (RFC 1950) that is in memory. The
// zlib package's reader has one error for both a missing checksum and data that breaks
// off, which Decode has to tell apart.
type inflater struct {
	src  bytes.Reader
	data io.ReadCloser
	buf  [512]byte
}

var inflaters = sync.Pool{New: func() any {
	f := new(inflater)
	f.data = flate.NewReader(&f.src)
	return f
}}

func (deflateCodec) Decode(dst, src []byte, _ Params) error {
	// Method 8, a window of up to 32 KiB, no preset dictionary, and the header's check.
	if len(src) < 2 || src[0]&0x0f != 8 || src[0]>>4 > 7 || src[1]&0x20 != 0 || binary.BigEndian.Uint16(src)%31 != 0 {
		return corrupt("Deflate: %v", zlib.ErrHeader)
	}
	f := inflaters.Get().(*inflater)
	defer inflaters.Put(f)
	f.src.Reset(src[2:])
	if err := f.data.(flate.Resetter).Reset(&f.src, nil); err != nil {
		return corrupt("Deflate: %v", err)
	}
	if _, err := io.ReadFull(f.data, dst); err != nil {
		return corrupt("Deflate: %v", err)
	}

	// Damage often shows only here: the checksum is wrong, or the data goes on past the
	// block and then breaks off. libtiff compares the checksum too, but looks at nothing
	// past the block. Intact streams can hold more than the block, such as rows that the
	// last strip has no room for, so read on to the end, by no more than the block's size.
	sum := adler32.New()
	sum.Write(dst)
	past := 0
	var err error
	for err == nil && past <= len(dst) {
		var n int
		n, err = f.data.Read(f.buf[:])
		sum.Write(f.buf[:n])
		past += n
	}
	switch {
	case err == io.EOF:
		// Some writers leave the checksum out or cut it off, which zlib accepts.
		end := src[len(src)-f.src.Len():]
		if len(end) >= 4 && binary.BigEndian.Uint32(end) != sum.Sum32() {
			return corrupt("Deflate: %v", zlib.ErrChecksum)
		}
	case err == io.ErrUnexpectedEOF && past == 0:
		// Or they never finish the stream. The block is all there.
	case err != nil:
		return corrupt("Deflate: %v past the end of the block", err)
	}
	return nil
}

var zlibWriters [10]sync.Pool

func (deflateCodec) Encode(dst, src []byte, p Params) ([]byte, error) {
	level := p.Level
	if level == 0 {
		level = defaultDeflateLevel
	}
	if level < 1 || level > 9 {
		return dst, corrupt("Deflate: level %d", level)
	}
	buf := bytes.NewBuffer(dst)
	var z *zlib.Writer
	if v := zlibWriters[level].Get(); v != nil {
		z = v.(*zlib.Writer)
		z.Reset(buf)
	} else {
		var err error
		if z, err = zlib.NewWriterLevel(buf, level); err != nil {
			return dst, err
		}
	}
	defer zlibWriters[level].Put(z)
	if _, err := z.Write(src); err != nil {
		return dst, err
	}
	if err := z.Close(); err != nil {
		return dst, err
	}
	return buf.Bytes(), nil
}
