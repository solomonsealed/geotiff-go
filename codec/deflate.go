package codec

import (
	"bytes"
	"io"
	"sync"

	"github.com/klauspost/compress/zlib"
)

const defaultDeflateLevel = 6

type deflateCodec struct{}

var zlibReaders sync.Pool

func (deflateCodec) Decode(dst, src []byte, _ Params) error {
	r := bytes.NewReader(src)
	var z io.ReadCloser
	if v := zlibReaders.Get(); v != nil {
		z = v.(io.ReadCloser)
		if err := z.(zlib.Resetter).Reset(r, nil); err != nil {
			zlibReaders.Put(z)
			return corrupt("Deflate: %v", err)
		}
	} else {
		var err error
		if z, err = zlib.NewReader(r); err != nil {
			return corrupt("Deflate: %v", err)
		}
	}
	defer zlibReaders.Put(z)
	if _, err := io.ReadFull(z, dst); err != nil {
		return corrupt("Deflate: %v", err)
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
