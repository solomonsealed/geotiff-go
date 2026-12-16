package codec

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"

	"github.com/ulikunitz/xz/lzma"
)

// LZMA in TIFF is an .xz stream ("The .xz File Format", version 1.2.1) with no
// integrity check, and libtiff writes it with a delta filter in front of LZMA2.
// github.com/ulikunitz/xz's own stream reader refuses the delta filter, so this
// file reads and writes the container and uses only its LZMA2 coder.

const (
	defaultLZMAPreset = 6

	xzFilterDelta = 0x03
	xzFilterLZMA2 = 0x21

	xzCheckNone = 0
)

var (
	xzMagic       = []byte{0xFD, '7', 'z', 'X', 'Z', 0x00}
	xzFooterMagic = []byte{'Y', 'Z'}
)

type lzmaCodec struct{}

func (lzmaCodec) Decode(dst, src []byte, _ Params) (err error) {
	// A third-party decoder must not be able to crash a caller on bad data.
	defer func() {
		if r := recover(); r != nil {
			err = corrupt("LZMA: %v", r)
		}
	}()
	if len(src) < 12 || !bytes.Equal(src[:6], xzMagic) {
		return corrupt("LZMA: not an .xz stream")
	}
	flags := src[6:8]
	if flags[0] != 0 || flags[1] > 0x0f {
		return corrupt("LZMA: unknown stream flags")
	}
	if crc32.ChecksumIEEE(flags) != binary.LittleEndian.Uint32(src[8:12]) {
		return corrupt("LZMA: bad stream header")
	}
	check := xzCheckSize(flags[1])
	rest := src[12:]
	op := 0
	for op < len(dst) {
		if len(rest) == 0 {
			return corrupt("LZMA: not enough data (short %d bytes)", len(dst)-op)
		}
		if rest[0] == 0 { // the index: no more blocks
			return corrupt("LZMA: not enough data (short %d bytes)", len(dst)-op)
		}
		n, consumed, err := xzDecodeBlock(dst[op:], rest)
		if err != nil {
			return err
		}
		op += n
		if op == len(dst) {
			return nil
		}
		rest = rest[consumed:]
		// Block padding to four bytes (counted from the block's start, which
		// the caller aligned), then the check.
		if pad := consumed & 3; pad != 0 {
			pad = 4 - pad
			if len(rest) < pad {
				return corrupt("LZMA: truncated block")
			}
			rest = rest[pad:]
		}
		if len(rest) < check {
			return corrupt("LZMA: truncated block")
		}
		rest = rest[check:]
	}
	return nil
}

func xzCheckSize(id byte) int {
	return [16]int{0, 4, 4, 4, 8, 8, 8, 16, 16, 16, 32, 32, 32, 64, 64, 64}[id&0x0f]
}

func xzReadVLI(b []byte) (uint64, int, error) {
	var v uint64
	for i := 0; i < len(b) && i < 9; i++ {
		v |= uint64(b[i]&0x7f) << (7 * i)
		if b[i]&0x80 == 0 {
			if b[i] == 0 && i > 0 {
				return 0, 0, corrupt("LZMA: bad variable-length integer")
			}
			return v, i + 1, nil
		}
	}
	return 0, 0, corrupt("LZMA: bad variable-length integer")
}

// xzDecodeBlock decodes up to len(dst) bytes of the block at the start of b. It
// returns how many bytes it decoded and, if it reached the block's end, how
// many bytes of b the block header and compressed data took.
func xzDecodeBlock(dst, b []byte) (int, int, error) {
	headerSize := (int(b[0]) + 1) * 4
	if headerSize < 8 || len(b) < headerSize {
		return 0, 0, corrupt("LZMA: bad block header size")
	}
	if crc32.ChecksumIEEE(b[:headerSize-4]) != binary.LittleEndian.Uint32(b[headerSize-4:headerSize]) {
		return 0, 0, corrupt("LZMA: bad block header")
	}
	flags := b[1]
	if flags&0x3c != 0 {
		return 0, 0, corrupt("LZMA: unknown block flags")
	}
	nFilters := int(flags&3) + 1
	p := b[2 : headerSize-4]
	for _, present := range []bool{flags&0x40 != 0, flags&0x80 != 0} { // sizes
		if present {
			_, n, err := xzReadVLI(p)
			if err != nil {
				return 0, 0, err
			}
			p = p[n:]
		}
	}
	delta := 0
	var dictCap int64 = -1
	for i := range nFilters {
		id, n, err := xzReadVLI(p)
		if err != nil {
			return 0, 0, err
		}
		p = p[n:]
		size, n, err := xzReadVLI(p)
		if err != nil {
			return 0, 0, err
		}
		p = p[n:]
		if size > uint64(len(p)) {
			return 0, 0, corrupt("LZMA: bad filter properties")
		}
		props := p[:size]
		p = p[size:]
		switch {
		case id == xzFilterDelta && i < nFilters-1 && size == 1 && delta == 0:
			delta = int(props[0]) + 1
		case id == xzFilterLZMA2 && i == nFilters-1 && size == 1:
			if dictCap, err = lzma2DictSize(props[0]); err != nil {
				return 0, 0, err
			}
		default:
			return 0, 0, fmt.Errorf("%w: LZMA filter %#x", ErrUnsupported, id)
		}
	}
	if dictCap < 0 {
		return 0, 0, corrupt("LZMA: no LZMA2 filter")
	}
	for _, c := range p {
		if c != 0 {
			return 0, 0, corrupt("LZMA: bad block header padding")
		}
	}
	// A match can't reach further back than what was already decoded, so a
	// dictionary the size of the block is enough, however large the stream's.
	compressed := bytes.NewReader(b[headerSize:])
	r, err := lzma.Reader2Config{DictCap: int(max(min(dictCap, int64(len(dst))), 4096))}.NewReader2(compressed)
	if err != nil {
		return 0, 0, corrupt("LZMA: %v", err)
	}
	n, err := io.ReadFull(r, dst)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return n, 0, corrupt("LZMA: %v", err)
	}
	if delta > 0 {
		deltaDecode(dst[:n], delta)
	}
	return n, headerSize + len(b[headerSize:]) - compressed.Len(), nil
}

// lzma2DictSize decodes LZMA2's one-byte dictionary size.
func lzma2DictSize(b byte) (int64, error) {
	if b > 40 {
		return 0, corrupt("LZMA: bad dictionary size")
	}
	if b == 40 {
		return 1<<32 - 1, nil
	}
	return (2 | int64(b&1)) << (b/2 + 11), nil
}

// lzma2DictCode is the inverse of lzma2DictSize, for sizes it can represent.
func lzma2DictCode(size int64) byte {
	for c := byte(0); c < 40; c++ {
		if s, _ := lzma2DictSize(c); s >= size {
			return c
		}
	}
	return 40
}

func deltaDecode(buf []byte, dist int) {
	for i := dist; i < len(buf); i++ {
		buf[i] += buf[i-dist]
	}
}

// lzmaPresetDict is liblzma's dictionary size for presets 0 to 9.
var lzmaPresetDict = [10]int{
	1 << 18, 1 << 20, 1 << 21, 1 << 22, 1 << 22, 1 << 23, 1 << 23, 1 << 24, 1 << 25, 1 << 26,
}

func (lzmaCodec) Encode(dst, src []byte, p Params) ([]byte, error) {
	level := p.Level
	if level == 0 {
		level = defaultLZMAPreset
	}
	if level < 0 || level > 9 {
		return dst, fmt.Errorf("codec: LZMA preset %d", level)
	}
	dist := 1
	if p.BitsPerSample > 0 && p.BitsPerSample%8 == 0 {
		dist = p.BitsPerSample / 8
	}
	// As with decoding, no dictionary needs to be larger than the block.
	dictCap := max(min(lzmaPresetDict[level], len(src)), 4096)
	filtered := make([]byte, len(src))
	copy(filtered, src[:min(dist, len(src))])
	for i := dist; i < len(src); i++ {
		filtered[i] = src[i] - src[i-dist]
	}
	var lz bytes.Buffer
	w, err := lzma.Writer2Config{DictCap: dictCap}.NewWriter2(&lz)
	if err != nil {
		return dst, err
	}
	if _, err := w.Write(filtered); err != nil {
		return dst, err
	}
	if err := w.Close(); err != nil {
		return dst, err
	}

	dst = append(dst, xzMagic...)
	flags := []byte{0, xzCheckNone}
	dst = append(dst, flags...)
	dst = binary.LittleEndian.AppendUint32(dst, crc32.ChecksumIEEE(flags))

	blockStart := len(dst)
	// Block header: size, flags (two filters), delta and LZMA2 with their
	// properties, padding to 4 bytes, and the CRC32.
	header := []byte{0, 1, xzFilterDelta, 1, byte(dist - 1), xzFilterLZMA2, 1, lzma2DictCode(int64(dictCap))}
	for len(header)%4 != 0 {
		header = append(header, 0)
	}
	header[0] = byte((len(header)+4)/4 - 1)
	dst = append(dst, header...)
	dst = binary.LittleEndian.AppendUint32(dst, crc32.ChecksumIEEE(header))
	dst = append(dst, lz.Bytes()...)
	unpadded := len(dst) - blockStart
	for (len(dst)-blockStart)%4 != 0 {
		dst = append(dst, 0)
	}

	// The index holds one record.
	indexStart := len(dst)
	dst = append(dst, 0) // indicator
	dst = xzAppendVLI(dst, 1)
	dst = xzAppendVLI(dst, uint64(unpadded))
	dst = xzAppendVLI(dst, uint64(len(src)))
	for (len(dst)-indexStart)%4 != 0 {
		dst = append(dst, 0)
	}
	dst = binary.LittleEndian.AppendUint32(dst, crc32.ChecksumIEEE(dst[indexStart:]))
	backward := uint32((len(dst)-indexStart)/4 - 1)

	var footer [6]byte
	binary.LittleEndian.PutUint32(footer[:], backward)
	copy(footer[4:], flags)
	dst = binary.LittleEndian.AppendUint32(dst, crc32.ChecksumIEEE(footer[:]))
	dst = append(dst, footer[:]...)
	dst = append(dst, xzFooterMagic...)
	return dst, nil
}

func xzAppendVLI(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}
