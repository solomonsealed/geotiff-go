package geotiff

import (
	"context"
	"fmt"
	"math"
	"sync"

	"github.com/solomonsealed/geotiff-go/codec"
	"github.com/solomonsealed/geotiff-go/geokeys"
)

// The values of the Photometric and PlanarConfig tags.
const (
	PhotometricMinIsWhite = 0
	PhotometricMinIsBlack = 1
	PhotometricRGB        = 2
	PhotometricPalette    = 3
	PhotometricMask       = 4
	PhotometricYCbCr      = 6

	PlanarChunky = 1
	PlanarPlanar = 2
)

// Image is one IFD: an image, an overview or a mask.
type Image struct {
	file      *File
	index     int
	ifdOffset int64
	tags      []Tag

	width, height int
	bands         int
	bits          int
	sampleFormat  int
	dataType      string // "" for a type this package does not read
	compression   int
	photometric   int
	planar        int
	predictor     int
	fillOrder     int
	subfile       uint32
	tiled         bool
	blockW        int
	blockH        int
	across, down  int // blocks per band

	parent    *Image // the image an overview or a mask belongs to
	isMask    bool
	overviews []*Image
	mask      *Image

	metaOnce sync.Once
	meta     *gdalMetadata

	geoOnce sync.Once
	geoDir  *geokeys.Directory
	geoErr  error

	blocksMu     sync.Mutex
	blocksLoaded bool
	offsets      []uint64
	counts       []uint64
}

// tag returns a tag of the image's IFD.
func (img *Image) tag(id uint16) (Tag, bool) {
	for _, t := range img.tags {
		if t.ID == id {
			return t, true
		}
	}
	return Tag{}, false
}

func (img *Image) tagUint(id uint16, def int) int {
	t, ok := img.tag(id)
	if !ok {
		return def
	}
	if v := t.Uints(); len(v) > 0 && v[0] <= math.MaxInt32 {
		return int(v[0])
	}
	return def
}

// newImage checks an IFD's tags, as GDAL does when it opens a file.
func (f *File) newImage(off int64, tags []Tag) (*Image, error) {
	img := &Image{file: f, ifdOffset: off, tags: tags}

	dim := func(id uint16, name string) (int, error) {
		t, ok := img.tag(id)
		if !ok {
			return 0, fmt.Errorf("%w: IFD at %d has no %s", ErrCorrupt, off, name)
		}
		v := t.Uints()
		if len(v) == 0 {
			return 0, fmt.Errorf("%w: IFD at %d has no value for %s", ErrCorrupt, off, name)
		}
		if v[0] == 0 || v[0] > math.MaxInt32 {
			return 0, fmt.Errorf("%w: IFD at %d has %s %d", ErrCorrupt, off, name, v[0])
		}
		return int(v[0]), nil
	}
	var err error
	if img.width, err = dim(TagImageWidth, "ImageWidth"); err != nil {
		return nil, err
	}
	if img.height, err = dim(TagImageLength, "ImageLength"); err != nil {
		return nil, err
	}

	img.bands = img.tagUint(TagSamplesPerPixel, 1)
	if img.bands <= 0 || img.bands > math.MaxUint16 {
		return nil, fmt.Errorf("%w: IFD at %d has SamplesPerPixel %d", ErrCorrupt, off, img.bands)
	}
	img.compression = img.tagUint(TagCompression, codec.None)
	img.photometric = img.tagUint(TagPhotometric, PhotometricMinIsBlack)
	img.planar = img.tagUint(TagPlanarConfig, PlanarChunky)
	if img.planar != PlanarChunky && img.planar != PlanarPlanar {
		return nil, fmt.Errorf("%w: IFD at %d has PlanarConfig %d", ErrCorrupt, off, img.planar)
	}
	if img.bands == 1 {
		img.planar = PlanarChunky
	}
	img.predictor = img.tagUint(TagPredictor, codec.PredictorNone)
	img.fillOrder = img.tagUint(TagFillOrder, 1)
	// The old SubfileType tag says nothing to libtiff, and so to GDAL, either.
	if t, ok := img.tag(TagNewSubfileType); ok {
		if v := t.Uints(); len(v) > 0 {
			img.subfile = uint32(v[0])
		}
	}

	if err := img.parseSampleType(); err != nil {
		return nil, err
	}
	if err := img.parseBlocks(); err != nil {
		return nil, err
	}
	return img, nil
}

// parseSampleType reads BitsPerSample and SampleFormat. A value that differs
// between bands is not an error for Open, but Read refuses it.
func (img *Image) parseSampleType() error {
	img.bits = 1
	if t, ok := img.tag(TagBitsPerSample); ok {
		v := t.Uints()
		if len(v) == 0 {
			return fmt.Errorf("%w: IFD at %d has no value for BitsPerSample", ErrCorrupt, img.ifdOffset)
		}
		img.bits = int(min(v[0], 1<<16))
		for _, b := range v[1:] {
			if int(min(b, 1<<16)) != img.bits {
				img.bits = 0
				break
			}
		}
	}
	img.sampleFormat = 1
	if t, ok := img.tag(TagSampleFormat); ok {
		v := t.Uints()
		if len(v) > 0 {
			img.sampleFormat = int(min(v[0], 1<<16))
			for _, b := range v[1:] {
				if int(min(b, 1<<16)) != img.sampleFormat {
					img.sampleFormat = 0
					break
				}
			}
		}
	}
	switch img.sampleFormat {
	case 1, 4: // unsigned or "void"
		switch img.bits {
		case 8, 16, 32, 64:
			img.dataType = fmt.Sprintf("uint%d", img.bits)
		case 1:
			img.dataType = "bool"
		}
	case 2:
		switch img.bits {
		case 8, 16, 32, 64:
			img.dataType = fmt.Sprintf("int%d", img.bits)
		}
	case 3:
		switch img.bits {
		case 32, 64:
			img.dataType = fmt.Sprintf("float%d", img.bits)
		}
	}
	return nil
}

// parseBlocks works out the block layout, checking that sizes can be computed.
func (img *Image) parseBlocks() error {
	off := img.ifdOffset
	_, hasTW := img.tag(TagTileWidth)
	_, hasTL := img.tag(TagTileLength)
	if hasTW || hasTL {
		img.tiled = true
		img.blockW = img.tagUint(TagTileWidth, 0)
		img.blockH = img.tagUint(TagTileLength, 0)
		if img.blockW <= 0 || img.blockH <= 0 {
			return fmt.Errorf("%w: IFD at %d has tiles of %d x %d", ErrCorrupt, off, img.blockW, img.blockH)
		}
	} else {
		img.blockW = img.width
		// The default is 2^32-1, which means one strip.
		img.blockH = img.height
		if t, ok := img.tag(TagRowsPerStrip); ok {
			if v := t.Uints(); len(v) > 0 && v[0] != 0 && v[0] < uint64(img.height) {
				img.blockH = int(v[0])
			}
		}
	}
	img.across = (img.width-1)/img.blockW + 1
	img.down = (img.height-1)/img.blockH + 1

	offsetsTag, countsTag := uint16(TagStripOffsets), uint16(TagStripByteCounts)
	if img.tiled {
		offsetsTag, countsTag = TagTileOffsets, TagTileByteCounts
	}
	if _, ok := img.tag(offsetsTag); !ok {
		return fmt.Errorf("%w: IFD at %d has no block offsets", ErrCorrupt, off)
	}
	if _, ok := img.tag(countsTag); !ok {
		// libtiff accepts this only for what looks like one uncompressed strip
		// per band, and estimates the sizes from the file's. There is no asking
		// a store for that, so compressed data gets an error here.
		nblocks := int64(img.across) * int64(img.down)
		if img.planar == PlanarPlanar {
			if nblocks != 1 {
				return fmt.Errorf("%w: IFD at %d has no block byte counts", ErrCorrupt, off)
			}
		} else if nblocks > 1 {
			return fmt.Errorf("%w: IFD at %d has no block byte counts", ErrCorrupt, off)
		}
		if img.compression != codec.None {
			return fmt.Errorf("%w: IFD at %d has no block byte counts for compressed data", ErrUnsupported, off)
		}
	}
	// across and down are below 2^31, so only the bands can overflow, and a file
	// that big is past any limit.
	blocks := float64(img.across) * float64(img.down) * float64(img.bandBlocks())
	if blocks*16 > float64(img.file.opts.Limits.MaxBlockArrayBytes) {
		return fmt.Errorf("%w: IFD at %d has %.0f blocks", ErrLimit, off, blocks)
	}
	return nil
}

func (img *Image) blockCount() int64 {
	n := int64(img.across) * int64(img.down)
	if img.planar == PlanarPlanar {
		n *= int64(img.bands)
	}
	return n
}

// Width returns the image's width in pixels.
func (img *Image) Width() int { return img.width }

// Height returns the image's height in pixels.
func (img *Image) Height() int { return img.height }

// Bands returns the number of bands.
func (img *Image) Bands() int { return img.bands }

// DataType returns the type of the image's samples, as zarr-go names it:
// "float32", "uint8" and so on. A type this package cannot read gives "", and
// the 1-bit samples of a mask give "bool".
func (img *Image) DataType() string { return img.dataType }

// BitsPerSample returns the size of a sample, or 0 if bands differ.
func (img *Image) BitsPerSample() int { return img.bits }

// SampleFormat returns the SampleFormat tag's value: 1 for unsigned integers, 2
// for signed integers, 3 for floats, or 0 if bands differ.
func (img *Image) SampleFormat() int { return img.sampleFormat }

// TileSize returns the size of a block: of a tile, or of a strip, which is the
// image's width by RowsPerStrip.
func (img *Image) TileSize() (width, height int) { return img.blockW, img.blockH }

// Tiled reports whether the image is tiled rather than stripped.
func (img *Image) Tiled() bool { return img.tiled }

// Compression returns the Compression tag's value; see the constants in codec.
func (img *Image) Compression() int { return img.compression }

// Predictor returns the Predictor tag's value.
func (img *Image) Predictor() int { return img.predictor }

// Photometric returns the PhotometricInterpretation tag's value.
func (img *Image) Photometric() int { return img.photometric }

// PlanarConfig returns PlanarChunky if a block holds all bands, and PlanarPlanar
// if each holds one.
func (img *Image) PlanarConfig() int { return img.planar }

// Subfile returns the NewSubfileType tag's value: bit 0 for a reduced image, and
// bit 2 for a mask.
func (img *Image) Subfile() uint32 { return img.subfile }

// IFDOffset returns the offset of the image's IFD.
func (img *Image) IFDOffset() int64 { return img.ifdOffset }

// Index returns the image's position in the IFD chain.
func (img *Image) Index() int { return img.index }

// Tags returns the image's tags in file order. The slice is the image's own, and
// callers must not change it.
func (img *Image) Tags() []Tag { return img.tags }

// Tag returns one of the image's tags.
func (img *Image) Tag(id uint16) (Tag, bool) { return img.tag(id) }

// Overviews returns the image's overviews in the file's order, which in a COG is
// largest first.
func (img *Image) Overviews() []*Image { return img.overviews }

// Mask returns the image's internal mask (an IFD with bit 2 of NewSubfileType
// set), or nil. Its Read gives one band of uint8: 0 where the image's pixels are
// invalid and 255 where they are valid, as GDAL's mask band does.
func (img *Image) Mask() *Image { return img.mask }

// IsMask reports whether the image is the mask of another.
func (img *Image) IsMask() bool { return img.isMask }

// Base returns the full-resolution image an overview or a mask belongs to, or
// the image itself.
func (img *Image) Base() *Image {
	for img.parent != nil {
		img = img.parent
	}
	return img
}

// BlockCount returns the number of tiles or strips.
func (img *Image) BlockCount() int { return int(img.blockCount()) }

// Blocks returns the number of blocks per band across and down the image.
func (img *Image) Blocks() (across, down int) { return img.across, img.down }

// BlockInfo returns where the block at (x, y) of a band is stored. In a chunky
// image, all bands share a block, and band must be 0. A block that was never
// written has offset and size 0.
func (img *Image) BlockInfo(ctx context.Context, x, y, band int) (offset, size int64, err error) {
	if x < 0 || x >= img.across || y < 0 || y >= img.down || band < 0 || band >= img.bandBlocks() {
		return 0, 0, fmt.Errorf("geotiff: no block (%d, %d) of band %d in an image of %d x %d x %d blocks", x, y, band, img.across, img.down, img.bandBlocks())
	}
	if err := img.loadBlocks(ctx); err != nil {
		return 0, 0, err
	}
	o, c := img.block(img.blockIndex(x, y, band))
	if o > math.MaxInt64 || c > math.MaxInt64 {
		return 0, 0, fmt.Errorf("%w: block (%d, %d) at %d, %d bytes", ErrCorrupt, x, y, o, c)
	}
	return int64(o), int64(c), nil
}

func (img *Image) bandBlocks() int {
	if img.planar == PlanarPlanar {
		return img.bands
	}
	return 1
}

func (img *Image) blockIndex(x, y, band int) int64 {
	i := int64(y)*int64(img.across) + int64(x)
	if img.planar == PlanarPlanar {
		i += int64(band) * int64(img.across) * int64(img.down)
	}
	return i
}

// loadBlocks reads the block offset and byte count arrays. It reads them once; a
// failure can be retried by the next read.
func (img *Image) loadBlocks(ctx context.Context) error {
	img.blocksMu.Lock()
	defer img.blocksMu.Unlock()
	if img.blocksLoaded {
		return nil
	}
	offsetsTag, countsTag := uint16(TagStripOffsets), uint16(TagStripByteCounts)
	if img.tiled {
		offsetsTag, countsTag = TagTileOffsets, TagTileByteCounts
	}
	n := img.blockCount()
	both := img.fetchBlockArrays(ctx, offsetsTag, countsTag, n)
	offsets, err := img.readBlockArray(ctx, offsetsTag, n, both)
	if err != nil {
		return err
	}
	var counts []uint64
	if _, ok := img.tag(countsTag); ok {
		if counts, err = img.readBlockArray(ctx, countsTag, n, both); err != nil {
			return err
		}
	} else {
		// Only for uncompressed images: every block has its full size.
		counts = make([]uint64, len(offsets))
		for i := range counts {
			if offsets[i] != 0 {
				w, h := img.blockPixels(int64(i))
				counts[i] = uint64(img.blockBytes(w, h))
			}
		}
	}
	img.offsets, img.counts = offsets, counts
	img.blocksLoaded = true
	return nil
}

// block returns where a block is stored. As in libtiff, entries past an array's end
// are 0, which is a block never written.
func (img *Image) block(i int64) (offset, count uint64) {
	if i < int64(len(img.offsets)) {
		offset = img.offsets[i]
	}
	if i < int64(len(img.counts)) {
		count = img.counts[i]
	}
	return offset, count
}

// fetchBlockArrays fetches the offset and the byte count array of n blocks with one
// request, if Open has neither and they lie side by side, as GDAL and libtiff write them.
// Otherwise it returns nothing, and readBlockArray fetches each. It does so too if the
// request fails, for the error of the array that can't be read.
func (img *Image) fetchBlockArrays(ctx context.Context, offsetsTag, countsTag uint16, n int64) segment {
	f := img.file
	var start, end, sizes int64
	for _, id := range []uint16{offsetsTag, countsTag} {
		t, _ := img.tag(id)
		size := min(int64(t.Count), n) * typeSize(t.Type)
		if _, ok := f.cached(t.Offset, size); ok || t.data != nil || size <= 0 {
			return segment{}
		}
		if sizes == 0 {
			start = t.Offset
		}
		start, end, sizes = min(start, t.Offset), max(end, t.Offset+size), sizes+size
	}
	if end-start > min(sizes+valueGap, f.opts.Limits.MaxBlockArrayBytes) {
		return segment{}
	}
	data, err := f.fetch(ctx, start, end-start)
	if err != nil {
		return segment{}
	}
	return segment{start, data}
}

// readBlockArray reads a block array, as libtiff does: entries past the blocks that
// exist are ignored. It holds only the entries the file has, so a small file can't
// ask for much memory by claiming many blocks. The array may be in fetched already.
func (img *Image) readBlockArray(ctx context.Context, id uint16, n int64, fetched segment) ([]uint64, error) {
	t, _ := img.tag(id)
	size := typeSize(t.Type)
	switch t.Type {
	case TypeShort, TypeLong, TypeLong8, TypeIFD, TypeIFD8, TypeSLong8:
	default:
		return nil, fmt.Errorf("%w: IFD at %d has tag %d of type %d", ErrCorrupt, img.ifdOffset, id, t.Type)
	}
	count := min(int64(t.Count), n)
	if count == 0 {
		return nil, nil
	}
	// Fetch first: an array past the end of the file then costs nothing.
	raw := t.data
	if raw == nil {
		raw, _ = fetched.bytes(t.Offset, count*size)
	}
	if raw == nil {
		var err error
		raw, err = img.file.fetch(ctx, t.Offset, count*size)
		if err != nil {
			return nil, fmt.Errorf("tag %d of IFD at %d: %w", id, img.ifdOffset, err)
		}
	}
	out := make([]uint64, count)
	o := img.file.order
	for i := range count {
		b := raw[i*size:]
		switch size {
		case 2:
			out[i] = uint64(o.Uint16(b))
		case 4:
			out[i] = uint64(o.Uint32(b))
		default:
			out[i] = o.Uint64(b)
		}
	}
	return out, nil
}

// blockPixels returns the pixel size of a block. Tiles all have their full size;
// the last strip holds only the rows that remain.
func (img *Image) blockPixels(index int64) (w, h int) {
	if img.tiled {
		return img.blockW, img.blockH
	}
	row := index
	if img.planar == PlanarPlanar {
		row = index % int64(img.down)
	}
	return img.blockW, min(img.blockH, img.height-int(row)*img.blockH)
}

// blockBytes returns the decoded size of a block of w x h pixels, or MaxInt64 if it
// doesn't fit: width, bands and bits alone stay below 2^63, but height may not.
func (img *Image) blockBytes(w, h int) int64 {
	samples := int64(1)
	if img.planar == PlanarChunky {
		samples = int64(img.bands)
	}
	row := (int64(w)*samples*int64(img.bits) + 7) / 8
	if row != 0 && int64(h) > math.MaxInt64/row {
		return math.MaxInt64
	}
	return row * int64(h)
}

// blockRowBytes returns the size of one row of a block.
func (img *Image) blockRowBytes() int64 {
	samples := int64(1)
	if img.planar == PlanarChunky {
		samples = int64(img.bands)
	}
	return (int64(img.blockW)*samples*int64(img.bits) + 7) / 8
}
