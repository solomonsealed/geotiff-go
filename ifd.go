package geotiff

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	zarr "github.com/solomonsealed/zarr-go"
)

// The TIFF tags this package uses.
const (
	TagNewSubfileType      = 254
	TagImageWidth          = 256
	TagImageLength         = 257
	TagBitsPerSample       = 258
	TagCompression         = 259
	TagPhotometric         = 262
	TagFillOrder           = 266
	TagStripOffsets        = 273
	TagSamplesPerPixel     = 277
	TagRowsPerStrip        = 278
	TagStripByteCounts     = 279
	TagPlanarConfig        = 284
	TagPredictor           = 317
	TagColorMap            = 320
	TagTileWidth           = 322
	TagTileLength          = 323
	TagTileOffsets         = 324
	TagTileByteCounts      = 325
	TagExtraSamples        = 338
	TagSampleFormat        = 339
	TagModelPixelScale     = 33550
	TagModelTiepoint       = 33922
	TagModelTransformation = 34264
	TagGeoKeyDirectory     = 34735
	TagGeoDoubleParams     = 34736
	TagGeoAsciiParams      = 34737
	TagGDALMetadata        = 42112
	TagGDALNoData          = 42113
)

// The TIFF field types.
const (
	TypeByte      = 1
	TypeASCII     = 2
	TypeShort     = 3
	TypeLong      = 4
	TypeRational  = 5
	TypeSByte     = 6
	TypeUndefined = 7
	TypeSShort    = 8
	TypeSLong     = 9
	TypeSRational = 10
	TypeFloat     = 11
	TypeDouble    = 12
	TypeIFD       = 13
	TypeLong8     = 16
	TypeSLong8    = 17
	TypeIFD8      = 18
)

func typeSize(t uint16) int64 {
	switch t {
	case TypeByte, TypeASCII, TypeSByte, TypeUndefined:
		return 1
	case TypeShort, TypeSShort:
		return 2
	case TypeLong, TypeSLong, TypeFloat, TypeIFD:
		return 4
	case TypeRational, TypeSRational, TypeDouble, TypeLong8, TypeSLong8, TypeIFD8:
		return 8
	}
	return 0
}

// Tag is one entry of an IFD.
type Tag struct {
	ID    uint16
	Type  uint16
	Count uint64
	// Offset is where the value is stored, if it does not fit in the entry;
	// otherwise 0.
	Offset int64

	data  []byte // nil for values read on demand: the block arrays
	order binary.ByteOrder
}

// Loaded reports whether the tag's value was read by Open. The block offset and
// byte count arrays are not.
func (t Tag) Loaded() bool { return t.data != nil || t.Count == 0 }

// Bytes returns the raw value, in the file's byte order.
func (t Tag) Bytes() []byte { return t.data }

// Size returns the size of the tag's value in bytes.
func (t Tag) Size() int64 { return int64(t.Count) * typeSize(t.Type) }

// Uints returns a value of an integer type as unsigned integers. Other types
// give nil.
func (t Tag) Uints() []uint64 {
	size := typeSize(t.Type)
	if size == 0 || t.Size() != int64(len(t.data)) {
		return nil
	}
	out := make([]uint64, t.Count)
	for i := range out {
		b := t.data[int64(i)*size:]
		switch t.Type {
		case TypeByte, TypeUndefined:
			out[i] = uint64(b[0])
		case TypeSByte:
			out[i] = uint64(int64(int8(b[0])))
		case TypeShort:
			out[i] = uint64(t.order.Uint16(b))
		case TypeSShort:
			out[i] = uint64(int64(int16(t.order.Uint16(b))))
		case TypeLong, TypeIFD:
			out[i] = uint64(t.order.Uint32(b))
		case TypeSLong:
			out[i] = uint64(int64(int32(t.order.Uint32(b))))
		case TypeLong8, TypeIFD8, TypeSLong8:
			out[i] = t.order.Uint64(b)
		default:
			return nil
		}
	}
	return out
}

// Floats returns a numeric value as float64s, the way libtiff converts them.
func (t Tag) Floats() []float64 {
	size := typeSize(t.Type)
	if size == 0 || t.Size() != int64(len(t.data)) {
		return nil
	}
	out := make([]float64, t.Count)
	for i := range out {
		b := t.data[int64(i)*size:]
		switch t.Type {
		case TypeDouble:
			out[i] = math.Float64frombits(t.order.Uint64(b))
		case TypeFloat:
			out[i] = float64(math.Float32frombits(t.order.Uint32(b)))
		case TypeRational:
			if d := t.order.Uint32(b[4:]); d != 0 {
				out[i] = float64(t.order.Uint32(b)) / float64(d)
			}
		case TypeSRational:
			if d := int32(t.order.Uint32(b[4:])); d != 0 {
				out[i] = float64(int32(t.order.Uint32(b))) / float64(d)
			}
		case TypeByte, TypeUndefined:
			out[i] = float64(b[0])
		case TypeSByte:
			out[i] = float64(int8(b[0]))
		case TypeShort:
			out[i] = float64(t.order.Uint16(b))
		case TypeSShort:
			out[i] = float64(int16(t.order.Uint16(b)))
		case TypeLong, TypeIFD:
			out[i] = float64(t.order.Uint32(b))
		case TypeSLong:
			out[i] = float64(int32(t.order.Uint32(b)))
		case TypeLong8, TypeIFD8:
			out[i] = float64(t.order.Uint64(b))
		case TypeSLong8:
			out[i] = float64(int64(t.order.Uint64(b)))
		default:
			return nil
		}
	}
	return out
}

// Text returns an ASCII value up to its first NUL.
func (t Tag) Text() string {
	s := string(t.data)
	if i := strings.IndexByte(s, 0); i >= 0 {
		s = s[:i]
	}
	return s
}

// isBlockArray reports whether a tag holds a block offset or byte count array,
// which Open leaves unread.
func isBlockArray(id uint16) bool {
	switch id {
	case TagStripOffsets, TagStripByteCounts, TagTileOffsets, TagTileByteCounts:
		return true
	}
	return false
}

// readChain walks the IFD chain. An error in the first IFD fails Open. A later
// IFD that is broken or past the end of the file ends the chain, and a read that
// fails there fails Open.
func (f *File) readChain(ctx context.Context) error {
	seen := map[int64]bool{}
	off := f.first
	for off != 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if seen[off] {
			f.warnings = append(f.warnings, fmt.Sprintf("IFD at %d repeats an earlier one", off))
			break
		}
		seen[off] = true
		if len(f.images) >= f.opts.Limits.MaxIFDs {
			return fmt.Errorf("%w: more than %d IFDs", ErrLimit, f.opts.Limits.MaxIFDs)
		}
		tags, next, err := f.readIFD(ctx, off)
		if err == nil {
			var img *Image
			img, err = f.newImage(off, tags)
			if err == nil {
				f.addImage(img)
				off = next
				continue
			}
		}
		if len(f.images) == 0 {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !describesFile(err) {
			return err
		}
		f.warnings = append(f.warnings, fmt.Sprintf("IFD at %d: %v", off, err))
		break
	}
	if len(f.images) == 0 {
		return fmt.Errorf("%w: no IFD", ErrCorrupt)
	}
	return nil
}

// describesFile reports whether err is about the file's bytes, as a broken IFD or
// a range past the end of the file is, rather than a read that failed.
func describesFile(err error) bool {
	return errors.Is(err, ErrCorrupt) || errors.Is(err, ErrLimit) || errors.Is(err, ErrUnsupported) ||
		errors.Is(err, zarr.ErrOutOfRange)
}

// readIFD reads the tags of the IFD at off and the offset of the next one.
func (f *File) readIFD(ctx context.Context, off int64) ([]Tag, int64, error) {
	countSize, entrySize, nextSize := int64(2), int64(12), int64(4)
	if f.big {
		countSize, entrySize, nextSize = 8, 20, 8
	}
	head, err := f.readAhead(ctx, off, countSize)
	if err != nil {
		return nil, 0, err
	}
	var n int64
	if f.big {
		v := f.order.Uint64(head)
		if v > uint64(f.opts.Limits.MaxTags) {
			return nil, 0, fmt.Errorf("%w: IFD at %d has %d tags", ErrLimit, off, v)
		}
		n = int64(v)
	} else {
		n = int64(f.order.Uint16(head))
		if n > int64(f.opts.Limits.MaxTags) {
			return nil, 0, fmt.Errorf("%w: IFD at %d has %d tags", ErrLimit, off, n)
		}
	}
	if n == 0 {
		return nil, 0, fmt.Errorf("%w: IFD at %d has no tags", ErrCorrupt, off)
	}
	body, err := f.fetch(ctx, off+countSize, n*entrySize)
	if err != nil {
		return nil, 0, err
	}

	var next int64
	if nb, err := f.fetch(ctx, off+countSize+n*entrySize, nextSize); err != nil {
		// A file may end right after its last IFD's entries, without a next
		// offset, and libtiff treats that as the last IFD.
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		if !describesFile(err) {
			return nil, 0, err
		}
		f.warnings = append(f.warnings, fmt.Sprintf("IFD at %d: no next offset: %v", off, err))
	} else if f.big {
		v := f.order.Uint64(nb)
		if v > 1<<62 {
			f.warnings = append(f.warnings, fmt.Sprintf("IFD at %d: next IFD at %d", off, v))
			v = 0
		}
		next = int64(v)
	} else {
		next = int64(f.order.Uint32(nb))
	}

	tags := make([]Tag, 0, n)
	seenTags := make(map[uint16]bool, n)
	var values []tagValue
	for i := range n {
		e := body[i*entrySize:]
		t := Tag{ID: f.order.Uint16(e), Type: f.order.Uint16(e[2:]), order: f.order}
		var field []byte
		if f.big {
			t.Count = f.order.Uint64(e[4:])
			field = e[12:20]
		} else {
			t.Count = uint64(f.order.Uint32(e[4:]))
			field = e[8:12]
		}
		// As in libtiff: the first of two entries with one tag wins, and
		// an entry of an unknown type is kept but holds no value.
		if seenTags[t.ID] {
			f.warnings = append(f.warnings, fmt.Sprintf("IFD at %d: duplicate tag %d", off, t.ID))
			continue
		}
		seenTags[t.ID] = true
		size := typeSize(t.Type)
		if size == 0 {
			tags = append(tags, t)
			continue
		}
		// count * size, guarded against overflow.
		if t.Count > uint64(1<<62)/uint64(size) {
			return nil, 0, fmt.Errorf("%w: tag %d has %d values", ErrCorrupt, t.ID, t.Count)
		}
		total := int64(t.Count) * size
		if total <= int64(len(field)) {
			t.data = append([]byte(nil), field[:total]...)
			if t.data == nil {
				t.data = []byte{}
			}
			tags = append(tags, t)
			continue
		}
		var valueOff uint64
		if f.big {
			valueOff = f.order.Uint64(field)
		} else {
			valueOff = uint64(f.order.Uint32(field))
		}
		if valueOff > 1<<62 {
			return nil, 0, fmt.Errorf("%w: tag %d is at %d", ErrCorrupt, t.ID, valueOff)
		}
		t.Offset = int64(valueOff)
		if !isBlockArray(t.ID) {
			f.tagBytes += total
			if f.tagBytes > f.opts.Limits.MaxTagBytes {
				return nil, 0, fmt.Errorf("%w: more than %d bytes of tag values", ErrLimit, f.opts.Limits.MaxTagBytes)
			}
			values = append(values, tagValue{len(tags), t.Offset, total})
		}
		tags = append(tags, t)
	}
	if err := f.readValues(ctx, tags, values); err != nil {
		return nil, 0, err
	}
	return tags, next, nil
}

// tagValue is the value of tags[tag], n bytes at off.
type tagValue struct {
	tag    int
	off, n int64
}

// valueGap is the most bytes between two tag values that Open reads to fetch
// both in one request, as a read merges nearby tiles. The bytes between count
// against Limits.MaxTagBytes, so a file can't make Open read much more than its
// values: two values whose gap would go past that limit take two requests.
const valueGap = 4 << 10

// readValues reads the values of an IFD's tags, merging those outside what Open
// has fetched into as few requests as valueGap allows.
func (f *File) readValues(ctx context.Context, tags []Tag, values []tagValue) error {
	values = slices.DeleteFunc(values, func(v tagValue) bool {
		data, ok := f.cached(v.off, v.n)
		if ok {
			tags[v.tag].data = data
		}
		return ok
	})
	slices.SortFunc(values, func(a, b tagValue) int { return cmp.Compare(a.off, b.off) })
	for i := 0; i < len(values); {
		start, end := values[i].off, values[i].off+values[i].n
		j := i + 1
		for ; j < len(values); j++ {
			gap := max(values[j].off-end, 0)
			if gap > valueGap || f.tagBytes+gap > f.opts.Limits.MaxTagBytes {
				break
			}
			f.tagBytes += gap
			end = max(end, values[j].off+values[j].n)
		}
		data, err := f.fetch(ctx, start, end-start)
		if err != nil {
			return fmt.Errorf("tag %d: %w", tags[values[i].tag].ID, err)
		}
		for _, v := range values[i:j] {
			tags[v.tag].data = data[v.off-start : v.off-start+v.n]
		}
		i = j
	}
	return nil
}

// readAhead reads n bytes at off, also fetching what follows if that is outside
// what is already fetched: an IFD's entries and values are usually next to it.
func (f *File) readAhead(ctx context.Context, off, n int64) ([]byte, error) {
	for _, s := range f.segments {
		if off >= s.off && off+n <= s.off+int64(len(s.data)) {
			// Make sure the entries are likely to be covered too: a prefix
			// that ends inside the IFD is extended below by exact reads.
			return s.data[off-s.off : off-s.off+n], nil
		}
	}
	data, err := f.fetchUpTo(ctx, off, int64(f.opts.PrefixSize), n)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) < n {
		return nil, fmt.Errorf("%w: %d bytes at %d", ErrCorrupt, len(data), off)
	}
	f.segments = append(f.segments, segment{off, data})
	return data[:n], nil
}

// addImage records an image and attaches it to its parent the way GDAL does: an
// overview or mask belongs to the last image that is neither, and an overview's
// mask to that image's overview of the same size. An overview or mask that can't
// attach, such as a second mask or an overview with other bands, belongs to no
// image, and Warnings says so.
func (f *File) addImage(img *Image) {
	img.index = len(f.images)
	f.images = append(f.images, img)
	if img.standalone() {
		return
	}
	reduced := img.subfile&1 != 0
	mask := img.subfile&4 != 0
	base := f.images[0]
	for i := img.index - 1; i >= 0; i-- {
		if f.images[i].standalone() {
			base = f.images[i]
			break
		}
	}
	switch {
	case reduced && !mask:
		if img.bands == base.bands && len(base.overviews) < maxOverviews {
			img.parent = base
			base.overviews = append(base.overviews, img)
		}
	case mask && !reduced:
		if base.mask == nil && img.width == base.width && img.height == base.height &&
			(img.bands == 1 || img.bands == base.bands) && img.bits <= 8 {
			img.parent = base
			img.isMask = true
			base.mask = img
		}
	case mask && reduced:
		for _, ov := range base.overviews {
			if ov.mask == nil && img.width == ov.width && img.height == ov.height &&
				(img.bands == 1 || img.bands == base.bands) && img.bits <= 8 {
				img.parent = ov
				img.isMask = true
				ov.mask = img
				break
			}
		}
	}
	if img.parent == nil {
		kind := "an overview"
		switch {
		case mask && reduced:
			kind = "an overview's mask"
		case mask:
			kind = "a mask"
		}
		f.warnings = append(f.warnings, fmt.Sprintf("IFD at %d: %s, %dx%dx%d, belongs to no image", img.ifdOffset, kind, img.width, img.height, img.bands))
	}
}

// standalone reports whether img is the first image in the chain or neither an
// overview nor a mask by its NewSubfileType: an image of its own, which Images
// lists and later overviews and masks attach to.
func (img *Image) standalone() bool { return img.index == 0 || img.subfile&5 == 0 }

// maxOverviews is GDAL's limit.
const maxOverviews = 30
