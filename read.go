package geotiff

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"

	"github.com/solomonsealed/geotiff-go/codec"
	zarr "github.com/solomonsealed/zarr-go"
)

// Window selects a rectangle of pixels. The zero Window selects the whole image.
type Window struct {
	Col, Row, Width, Height int
}

// ReadOptions configures one read. A nil pointer takes the defaults, which come
// from the Options given to Open.
type ReadOptions struct {
	// Bands lists the bands to read, 0-based, in the order they should come
	// back. Nil reads all of them.
	Bands []int
	// Concurrency limits the tiles fetched and decoded at once.
	Concurrency int
	// MaxGap and MaxSpan control merging; see Options.
	MaxGap, MaxSpan int64
}

// Read returns the pixels of a window as a *zarr.NDArray shaped (band, y, x),
// whatever the file's interleave, in the image's data type, little-endian. A
// mask reads as one band of uint8, 0 or 255. A block that was never written
// reads as the nodata value, or 0.
func (img *Image) Read(ctx context.Context, w Window, o *ReadOptions) (*zarr.NDArray, error) {
	if w == (Window{}) {
		w = Window{Width: img.width, Height: img.height}
	}
	if w.Col < 0 || w.Row < 0 || w.Width <= 0 || w.Height <= 0 ||
		w.Col > img.width-w.Width || w.Row > img.height-w.Height {
		return nil, fmt.Errorf("geotiff: window %+v is outside an image of %d x %d", w, img.width, img.height)
	}
	r := reader{img: img, w: w}
	f := img.file
	r.concurrency, r.maxGap, r.maxSpan = f.opts.Concurrency, f.opts.MaxGap, f.opts.MaxSpan
	if o != nil {
		if o.Concurrency > 0 {
			r.concurrency = o.Concurrency
		}
		if o.MaxGap > 0 {
			r.maxGap = o.MaxGap
		}
		if o.MaxSpan > 0 {
			r.maxSpan = o.MaxSpan
		}
		r.bands = o.Bands
	}
	if r.bands == nil {
		r.bands = make([]int, img.bands)
		for i := range r.bands {
			r.bands[i] = i
		}
	}
	for _, b := range r.bands {
		if b < 0 || b >= img.bands {
			return nil, fmt.Errorf("geotiff: band %d of an image with %d", b, img.bands)
		}
	}
	if len(r.bands) == 0 {
		return nil, errors.New("geotiff: no bands selected")
	}
	if err := r.prepare(); err != nil {
		return nil, err
	}
	if err := r.run(ctx); err != nil {
		return nil, err
	}
	return r.out, nil
}

// reader is one call to Read.
type reader struct {
	img   *Image
	w     Window
	bands []int
	// bandSlot maps a band in the file to its positions in the result.
	bandSlot [][]int

	concurrency     int
	maxGap, maxSpan int64

	dt    zarr.DataType
	size  int // bytes per element in the result
	out   *zarr.NDArray
	plane int64 // bytes of one band in the result
	bit   bool  // a 1-bit mask, expanded to bytes
}

func (r *reader) prepare() error {
	img := r.img
	if _, ok := codec.Lookup(img.compression); !ok {
		return fmt.Errorf("%w: %s compression", ErrUnsupported, codec.Name(img.compression))
	}
	name := img.dataType
	switch {
	case img.isMask && img.bits == 1 && img.bands == 1:
		name = "uint8"
		r.bit = true
	case name == "" || name == "bool":
		return fmt.Errorf("%w: %d-bit samples of format %d", ErrUnsupported, img.bits, img.sampleFormat)
	case img.photometric == PhotometricYCbCr:
		return fmt.Errorf("%w: YCbCr without JPEG", ErrUnsupported)
	}
	dt, err := zarr.ParseDataType(name)
	if err != nil {
		return err
	}
	r.dt = dt
	r.size = dt.Size
	limits := img.file.opts.Limits
	plane := int64(r.w.Width) * int64(r.w.Height) * int64(r.size)
	if plane/int64(r.size)/int64(r.w.Width) != int64(r.w.Height) {
		return fmt.Errorf("%w: a window of %d x %d", ErrLimit, r.w.Width, r.w.Height)
	}
	total := plane * int64(len(r.bands))
	if total/int64(len(r.bands)) != plane || total > limits.MaxDecodedBytes {
		return fmt.Errorf("%w: a read of %d x %d x %d %s, past MaxDecodedBytes %d", ErrLimit, len(r.bands), r.w.Width, r.w.Height, name, limits.MaxDecodedBytes)
	}
	r.plane = plane
	rows := img.blockH
	if img.compression == codec.None {
		rows = min(rows, r.w.Height) // run reads no others
	}
	if bb := img.blockBytes(img.blockW, rows); bb > limits.MaxBlockBytes || bb >= math.MaxInt32*1024 {
		return fmt.Errorf("%w: a block of %d bytes, past MaxBlockBytes %d", ErrLimit, bb, limits.MaxBlockBytes)
	}
	r.bandSlot = make([][]int, img.bands)
	for slot, b := range r.bands {
		r.bandSlot[b] = append(r.bandSlot[b], slot)
	}
	data := make([]byte, total)
	fill := img.fillElement(r.size)
	if !allZero(fill) {
		fillBytes(data, fill)
	}
	r.out = &zarr.NDArray{
		Shape:    []uint64{uint64(len(r.bands)), uint64(r.w.Height), uint64(r.w.Width)},
		DataType: dt,
		Data:     data,
	}
	return nil
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func fillBytes(buf, elem []byte) {
	copy(buf, elem)
	for filled := len(elem); filled < len(buf); filled *= 2 {
		copy(buf[filled:], buf[:filled])
	}
}

// blockRef is one block a read needs.
type blockRef struct {
	x, y, band int // the block's position; band is -1 for a chunky block
	row, rows  int // the rows to read: all of them, unless the block is uncompressed
	off, n     int64
}

// run fetches and decodes the blocks a read touches.
func (r *reader) run(ctx context.Context) error {
	img := r.img
	if err := img.loadBlocks(ctx); err != nil {
		return err
	}
	x0, x1 := r.w.Col/img.blockW, (r.w.Col+r.w.Width-1)/img.blockW
	y0, y1 := r.w.Row/img.blockH, (r.w.Row+r.w.Height-1)/img.blockH
	var refs []blockRef
	var limitErr error
	maxStored := img.file.opts.Limits.MaxBlockBytes
	rowBytes := uint64(img.blockRowBytes())
	add := func(band int) {
		for y := y0; y <= y1; y++ {
			for x := x0; x <= x1; x++ {
				i := img.blockIndex(x, y, max(band, 0))
				off, n := img.block(i)
				// A block with no bytes was never written, as in GDAL; the
				// result already holds the fill value.
				if n == 0 || off == 0 {
					continue
				}
				w, h := img.blockPixels(i)
				size := img.blockBytes(w, h)
				// As in libtiff, a block's stored size can't be far above its
				// decoded size, which keeps a bad byte count from forcing a
				// huge allocation.
				if n > 1<<20 && size != 0 && (n-4096)/10 > uint64(size) {
					n = uint64(size)*10 + 4096
				}
				if off > 1<<62 || n > 1<<62 {
					limitErr = fmt.Errorf("%w: block (%d, %d) at %d, %d bytes", ErrCorrupt, x, y, off, n)
					return
				}
				row, rows := 0, h
				if img.compression == codec.None {
					if n < uint64(size) {
						limitErr = fmt.Errorf("geotiff: block (%d, %d) of IFD %d: %w: %d bytes for a block of %d", x, y, img.index, ErrCorrupt, n, size)
						return
					}
					// Each row has its place, so the window's rows can be read alone.
					// Many writers put a whole uncompressed image in one strip.
					row = max(r.w.Row-y*img.blockH, 0)
					rows = min(r.w.Row+r.w.Height-y*img.blockH, h) - row
					off += uint64(row) * rowBytes
					n = uint64(rows) * rowBytes
				}
				if int64(n) > 2*maxStored {
					limitErr = fmt.Errorf("%w: block (%d, %d) stores %d bytes", ErrLimit, x, y, n)
					return
				}
				refs = append(refs, blockRef{x, y, band, row, rows, int64(off), int64(n)})
			}
		}
	}
	if img.planar == PlanarPlanar {
		for b, slots := range r.bandSlot {
			if len(slots) > 0 {
				add(b)
			}
		}
	} else {
		add(-1)
	}
	if limitErr != nil {
		return limitErr
	}
	if len(refs) == 0 {
		return nil
	}

	// Merge nearby blocks into groups, each one request.
	slices.SortFunc(refs, func(a, b blockRef) int {
		switch {
		case a.off < b.off:
			return -1
		case a.off > b.off:
			return 1
		}
		return 0
	})
	type group struct {
		refs     []blockRef
		off, end int64
	}
	var groups []group
	for i := 0; i < len(refs); {
		start, end := refs[i].off, refs[i].off+refs[i].n
		j := i + 1
		for j < len(refs) && refs[j].off-end <= r.maxGap && refs[j].off+refs[j].n-start <= r.maxSpan {
			end = max(end, refs[j].off+refs[j].n)
			j++
		}
		groups = append(groups, group{refs[i:j], start, end})
		i = j
	}

	// A worker takes one group at a time, so memory is bounded by the
	// concurrency limit times the span limit, and each worker reuses one
	// block buffer.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
	)
	work := make(chan group)
	fail := func(err error) {
		errOnce.Do(func() {
			firstErr = err
			cancel()
		})
	}
	workers := min(r.concurrency, len(groups))
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var buf []byte
			for g := range work {
				if ctx.Err() != nil {
					continue
				}
				data, err := img.file.fetch(ctx, g.off, g.end-g.off)
				if err != nil {
					fail(err)
					continue
				}
				for _, ref := range g.refs {
					buf, err = r.decodeBlock(ref, data[ref.off-g.off:ref.off-g.off+ref.n], buf)
					if err != nil {
						fail(fmt.Errorf("geotiff: block (%d, %d) of IFD %d: %w", ref.x, ref.y, img.index, err))
						break
					}
				}
			}
		}()
	}
	for _, g := range groups {
		select {
		case work <- g:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(work)
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

// decodeBlock decodes the raw bytes of a block's rows and copies what the window
// needs into the result. It returns the block buffer for reuse.
func (r *reader) decodeBlock(ref blockRef, raw, buf []byte) ([]byte, error) {
	img := r.img
	if img.fillOrder == 2 {
		raw = append([]byte(nil), raw...)
		codec.ReverseBits(raw)
	}

	var block []byte
	swap := img.file.order == binary.BigEndian && img.bits > 8
	if img.compression == codec.None && !swap {
		block = raw
	} else {
		size := int(img.blockBytes(img.blockW, ref.rows))
		if cap(buf) < size {
			buf = make([]byte, size)
		}
		block = buf[:size]
		p := codec.Params{RowBytes: int(img.blockRowBytes()), BitsPerSample: img.bits}
		if err := codec.Decode(img.compression, block, raw, p); err != nil {
			return buf, err
		}
		if err := r.undoPrediction(block, swap); err != nil {
			return buf, err
		}
	}
	r.copyBlock(ref, block)
	return buf, nil
}

// undoPrediction turns decoded bytes into little-endian samples. libtiff installs
// a predictor only for LZW, Deflate, LZMA and ZSTD, and ignores the tag for other
// codecs. A file with predictor 2 holds file-order samples and has to be swapped
// first; predictor 3 ends up the same in both byte orders.
func (r *reader) undoPrediction(block []byte, swap bool) error {
	img := r.img
	predictor := img.predictor
	switch img.compression {
	case codec.LZW, codec.Deflate, codec.DeflateOld, codec.LZMA, codec.ZSTD:
	default:
		predictor = codec.PredictorNone
	}
	if r.bit {
		predictor = codec.PredictorNone
	}
	stride := 1
	if img.planar == PlanarChunky {
		stride = img.bands
	}
	p := codec.PredictorParams{
		Predictor:   predictor,
		RowBytes:    int(img.blockRowBytes()),
		SampleBytes: img.bits / 8,
		Stride:      stride,
		Float:       img.sampleFormat == 3,
	}
	if predictor == codec.PredictorFloatingPoint {
		return codec.UndoPredictor(block, p)
	}
	if swap {
		codec.SwapBytes(block, img.bits/8)
	}
	return codec.UndoPredictor(block, p)
}

// copyBlock copies the overlap of a block's decoded rows and the window into the
// result.
func (r *reader) copyBlock(ref blockRef, block []byte) {
	img := r.img
	w := img.blockW
	blockCol, blockRow := ref.x*w, ref.y*img.blockH+ref.row
	col0 := max(r.w.Col, blockCol)
	col1 := min(r.w.Col+r.w.Width, blockCol+w)
	row0 := max(r.w.Row, blockRow)
	row1 := min(r.w.Row+r.w.Height, blockRow+ref.rows)
	if col0 >= col1 || row0 >= row1 {
		return
	}
	out := r.out.Data
	size := int64(r.size)
	outRow := func(slot, row int) int64 {
		return int64(slot)*r.plane + int64(row-r.w.Row)*int64(r.w.Width)*size + int64(col0-r.w.Col)*size
	}
	n := col1 - col0

	if r.bit {
		// The mask has one band, which the read may repeat: expand each row
		// into its first copy and copy that to the others.
		rowBytes := int(img.blockRowBytes())
		slots := r.bandSlot[0]
		for row := row0; row < row1; row++ {
			src := block[(row-blockRow)*rowBytes:]
			dst := out[outRow(slots[0], row):][:n]
			for i := range dst {
				bit := col0 - blockCol + i
				if src[bit>>3]&(0x80>>(bit&7)) != 0 {
					dst[i] = 255
				} else {
					dst[i] = 0
				}
			}
			for _, slot := range slots[1:] {
				copy(out[outRow(slot, row):], dst)
			}
		}
		return
	}

	if ref.band >= 0 || img.bands == 1 { // the block holds one band
		band := max(ref.band, 0)
		rowBytes := int(size) * w
		for row := row0; row < row1; row++ {
			src := block[(row-blockRow)*rowBytes+(col0-blockCol)*int(size):]
			src = src[:n*int(size)]
			for _, slot := range r.bandSlot[band] {
				copy(out[outRow(slot, row):], src)
			}
		}
		return
	}

	// A chunky block: pick each band's samples out of its pixels.
	pixel := int(size) * img.bands
	rowBytes := pixel * w
	for b, slots := range r.bandSlot {
		for _, slot := range slots {
			for row := row0; row < row1; row++ {
				src := block[(row-blockRow)*rowBytes+(col0-blockCol)*pixel+b*int(size):]
				dst := out[outRow(slot, row):]
				switch size {
				case 1:
					for i := range n {
						dst[i] = src[i*pixel]
					}
				case 2:
					for i := range n {
						p := src[i*pixel : i*pixel+2]
						d := dst[2*i : 2*i+2]
						d[0], d[1] = p[0], p[1]
					}
				case 4:
					for i := range n {
						copy(dst[4*i:4*i+4], src[i*pixel:i*pixel+4])
					}
				default:
					for i := range n {
						copy(dst[8*i:8*i+8], src[i*pixel:i*pixel+8])
					}
				}
			}
		}
	}
}
