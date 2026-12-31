package cog

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog/overview"
	zarr "github.com/solomonsealed/zarr-go"
)

// buildStepRows is how many destination rows a level builds at a time. Results don't
// depend on it; a smaller step holds fewer source rows.
const buildStepRows = 32

// builder is the first pass of a write that builds its overviews. It reads the level
// they are built from once, full resolution or the smallest supplied level, and sends
// rows down the levels, each built from the one above as GDAL does. Each level holds
// only the few source rows it still needs and the row of tiles it is filling, and
// encoded tiles go to a temporary store until the second pass copies them out, in
// file order.
type builder struct {
	w      *writer
	temp   zarr.WritableStore
	prefix string
	seg    int
	from   int           // the level read; the levels after it are built
	levels []*buildLevel // [0] builds level from+1

	alpha   int    // the band that masks the others, or -1
	ownMask []bool // for each band, whether it is an alpha band that masks itself
}

// chooseMask picks what marks the bands' invalid pixels, as GDAL does: the image's mask,
// or else the nodata value if their type can hold it, or else an alpha band, the second
// of two or the fourth of four. If there is any of these, an alpha band is its own mask.
func (b *builder) chooseMask() {
	s := b.w.spec
	extras := b.w.plan.extraSamples()
	// A band's colour interpretation, where it has one, goes before the ExtraSamples tag.
	isAlpha := func(band int) bool {
		if len(s.BandInfo) > 0 && s.BandInfo[band].ColorInterp != "" {
			return strings.EqualFold(s.BandInfo[band].ColorInterp, "Alpha")
		}
		i := band - (s.Bands - len(extras))
		return i >= 0 && (extras[i] == 1 || extras[i] == 2)
	}
	b.alpha, b.ownMask = -1, make([]bool, s.Bands)
	if !s.Mask && !b.levels[0].step.HasNoDataMask() {
		if (s.Bands != 2 && s.Bands != 4) || (s.DataType != "uint8" && s.DataType != "uint16") || !isAlpha(s.Bands-1) {
			return
		}
		b.alpha = s.Bands - 1
	}
	for band := range b.ownMask {
		b.ownMask[band] = isAlpha(band)
	}
}

// buildLevel builds one overview level from the rows of the level above.
type buildLevel struct {
	index     int // the plan's level
	step      *overview.Step
	alphaStep *overview.Step // for a band that is its own mask
	maskStep  *overview.Step
	srcW      int
	img       *tiffImage
	mask      *tiffImage

	next   int // the next destination row to build
	in     *rowBuffer
	stream []*tempStream // one per band for planar, otherwise one

	// The row of tiles being filled.
	pending     [][]byte
	pendingMask []byte
	pendingRow  int
}

// rowBuffer holds consecutive rows of a level, one plane per band.
type rowBuffer struct {
	width  int
	size   int
	start  int
	end    int
	planes [][]byte
	mask   []byte
}

func (r *rowBuffer) push(rows int, planes [][]byte, mask []byte) {
	for b := range r.planes {
		r.planes[b] = append(r.planes[b], planes[b]...)
	}
	if mask != nil {
		r.mask = append(r.mask, mask...)
	}
	r.end += rows
}

// drop forgets the rows before y.
func (r *rowBuffer) drop(y int) {
	if y <= r.start {
		return
	}
	n := y - r.start
	for b := range r.planes {
		cut := min(n*r.width*r.size, len(r.planes[b]))
		r.planes[b] = r.planes[b][:copy(r.planes[b], r.planes[b][cut:])]
	}
	if r.mask != nil {
		cut := min(n*r.width, len(r.mask))
		r.mask = r.mask[:copy(r.mask, r.mask[cut:])]
	}
	r.start = y
}

// tempStream holds a level's encoded tiles as a sequence of objects.
type tempStream struct {
	b    *builder
	base string
	buf  []byte
	keys []string

	// For reading back.
	cur     []byte
	nextKey int
}

func (t *tempStream) write(ctx context.Context, data []byte) error {
	t.buf = append(t.buf, data...)
	if len(t.buf) >= t.b.seg {
		return t.flush(ctx)
	}
	return nil
}

func (t *tempStream) flush(ctx context.Context) error {
	if len(t.buf) == 0 {
		return nil
	}
	key := fmt.Sprintf("%s-%06d", t.base, len(t.keys))
	if err := t.b.temp.Set(ctx, key, t.buf); err != nil {
		return fmt.Errorf("cog: writing temporary overview tiles: %w", err)
	}
	t.keys = append(t.keys, key)
	t.buf = t.buf[:0]
	return nil
}

// release lets go of the write buffer once a stream is complete.
func (t *tempStream) release() { t.buf = nil }

// read returns the next n bytes, which stay valid until the next call.
func (t *tempStream) read(ctx context.Context, n int) ([]byte, error) {
	var out []byte
	for {
		if len(t.cur) >= n && out == nil {
			d := t.cur[:n]
			t.cur = t.cur[n:]
			return d, nil
		}
		// A tile can cross objects.
		if len(t.cur) > 0 {
			take := min(n-len(out), len(t.cur))
			out = append(out, t.cur[:take]...)
			t.cur = t.cur[take:]
			if len(out) == n {
				return out, nil
			}
		}
		if t.nextKey >= len(t.keys) {
			return nil, fmt.Errorf("cog: temporary overview tiles ran out")
		}
		data, ok, err := t.b.temp.Get(ctx, t.keys[t.nextKey], zarr.ByteRange{})
		if err != nil {
			return nil, fmt.Errorf("cog: reading temporary overview tiles: %w", err)
		}
		if !ok {
			return nil, fmt.Errorf("cog: temporary object %s is gone", t.keys[t.nextKey])
		}
		// An object is deleted as soon as it is read, so the store's use falls
		// as the file grows.
		if err := t.b.temp.Delete(ctx, t.keys[t.nextKey]); err != nil {
			return nil, fmt.Errorf("cog: deleting a temporary object: %w", err)
		}
		t.keys[t.nextKey] = ""
		t.nextKey++
		t.cur = data
		if n == 0 {
			return nil, nil
		}
	}
}

func newBuilder(w *writer, from int) (*builder, error) {
	s := w.spec
	b := &builder{w: w, temp: s.Overviews.Temp, prefix: s.Overviews.TempPrefix, seg: s.Overviews.TempSegment, from: from}
	if b.temp == nil {
		b.temp = zarr.NewMemoryStore()
	}
	if b.seg <= 0 {
		b.seg = 2 << 20
	}
	if b.prefix == "" {
		b.prefix = "geotiff-cog-tmp"
	}
	// This write's objects have a name of their own, so writes can share a store.
	name := rand.Text()
	srcW, srcH := w.plan.levels[from].image.width, w.plan.levels[from].image.height
	planar := w.plan.levels[0].image.planar
	for i := from + 1; i < len(w.plan.levels); i++ {
		l := w.plan.levels[i]
		params := overview.Params{
			Method:    s.Overviews.Resampling,
			DataType:  s.DataType,
			SrcWidth:  srcW,
			SrcHeight: srcH,
			DstWidth:  l.image.width,
			DstHeight: l.image.height,
			Bands:     s.Bands,
			NoData:    overviewNoData(s.NoData),

			FusedArithmetic: s.Overviews.FusedArithmetic,
		}
		step, err := overview.New(params)
		if err != nil {
			return nil, err
		}
		lvl := &buildLevel{index: i, step: step, srcW: srcW, img: l.image, mask: l.mask}
		params.IsMask = true
		if lvl.alphaStep, err = overview.New(params); err != nil {
			return nil, err
		}
		if l.mask != nil {
			params.DataType = "uint8"
			params.NoData = nil
			params.Bands = 1
			if lvl.maskStep, err = overview.New(params); err != nil {
				return nil, err
			}
		}
		n := 1
		if planar {
			n = l.image.bands
		}
		for k := range n {
			lvl.stream = append(lvl.stream, &tempStream{b: b, base: fmt.Sprintf("%s/%d/%d/%s", b.prefix, i, k, name)})
		}
		b.levels = append(b.levels, lvl)
		srcW, srcH = l.image.width, l.image.height
	}
	return b, nil
}

// run is the first pass. A planar image with a BandSource runs once per band, holding
// one band in memory; otherwise one run reads all the bands.
func (b *builder) run(ctx context.Context) error {
	w := b.w
	_, bandSource := w.src.(BandSource)
	b.chooseMask()
	// An alpha band is the other bands' mask, so they can't go one at a time.
	if w.plan.levels[0].image.planar && bandSource && b.alpha < 0 {
		for band := range w.spec.Bands {
			if err := b.runBands(ctx, []int{band}); err != nil {
				return err
			}
		}
	} else {
		bands := make([]int, w.spec.Bands)
		for i := range bands {
			bands[i] = i
		}
		return b.runBands(ctx, bands)
	}
	return nil
}

func (b *builder) runBands(ctx context.Context, bands []int) error {
	w := b.w
	s := w.spec
	size := w.plan.dt.Size
	for _, lvl := range b.levels {
		lvl.next = 0
		lvl.in = &rowBuffer{width: lvl.srcW, size: size, planes: make([][]byte, len(bands))}
		lvl.pending = make([][]byte, len(bands))
		lvl.pendingMask, lvl.pendingRow = nil, 0
		if lvl.mask != nil {
			lvl.in.mask = []byte{}
		}
	}
	// One read holds about as much as the second pass's reads will. The levels take
	// whole rows, so rows that hold more than that are read a few columns at a time.
	src := w.plan.levels[b.from].image
	width, height := src.width, src.height
	rowsPerRead, colsPerRead := src.tileH, width
	if s.ReadTiles > 0 {
		pixels := s.ReadTiles * src.tileW * src.tileH
		rowsPerRead = max(2*buildStepRows, min(rowsPerRead, pixels/width))
		colsPerRead = pixels / rowsPerRead
	}
	band := -1
	if len(bands) == 1 && s.Bands > 1 {
		band = bands[0]
	}
	for y := 0; y < height; y += rowsPerRead {
		if err := ctx.Err(); err != nil {
			return err
		}
		h := min(rowsPerRead, height-y)
		data, err := readRows(width, y, h, colsPerRead, size, func(win geotiff.Window) ([]byte, error) {
			return w.readPixels(b.from, band, win)
		})
		if err != nil {
			return err
		}
		planes := make([][]byte, len(bands))
		plane := h * width * size
		for i := range bands {
			planes[i] = data[i*plane : (i+1)*plane]
		}
		var mask []byte
		if w.plan.levels[b.from+1].mask != nil {
			mask, err = readRows(width, y, h, colsPerRead, 1, func(win geotiff.Window) ([]byte, error) {
				return w.readMask(b.from, win)
			})
			if err != nil {
				return err
			}
		}
		// Feed the levels a little at a time, so that they hold few rows.
		const feedRows = 2 * buildStepRows
		for r := 0; r < h; r += feedRows {
			n := min(feedRows, h-r)
			part := make([][]byte, len(planes))
			for i, plane := range planes {
				part[i] = plane[r*width*size : (r+n)*width*size]
			}
			var partMask []byte
			if mask != nil {
				partMask = mask[r*width : (r+n)*width]
			}
			if err := b.feed(ctx, 0, bands, n, part, partMask); err != nil {
				return err
			}
		}
	}
	// The streams of these bands are complete. Those of other bands hold nothing.
	for _, lvl := range b.levels {
		for _, st := range lvl.stream {
			if err := st.flush(ctx); err != nil {
				return err
			}
			st.release()
		}
		lvl.in, lvl.pending, lvl.pendingMask = nil, nil, nil
	}
	return nil
}

// readRows reads rows of the whole width, cols columns at a time, and returns what
// one read of them would: lines of width pixels, each pixel of size bytes.
func readRows(width, row, rows, cols, size int, read func(geotiff.Window) ([]byte, error)) ([]byte, error) {
	win := geotiff.Window{Row: row, Width: width, Height: rows}
	if cols >= width {
		return read(win)
	}
	var out []byte
	for ; win.Col < width; win.Col += cols {
		win.Width = min(cols, width-win.Col)
		part, err := read(win)
		if err != nil {
			return nil, err
		}
		line := win.Width * size
		if out == nil {
			out = make([]byte, len(part)/line*width*size)
		}
		for i := 0; i*line < len(part); i++ {
			copy(out[(i*width+win.Col)*size:], part[i*line:(i+1)*line])
		}
	}
	return out, nil
}

// feed gives rows to a level, which builds what it can and feeds the next level.
func (b *builder) feed(ctx context.Context, k int, bands []int, rows int, planes [][]byte, mask []byte) error {
	lvl := b.levels[k]
	lvl.in.push(rows, planes, mask)
	size := b.w.plan.dt.Size
	img := lvl.img
	for lvl.next < img.height {
		dy0 := lvl.next
		tileEnd := min((dy0/img.tileH+1)*img.tileH, img.height)
		dy1 := min(dy0+buildStepRows, tileEnd)
		y0, y1 := lvl.step.SourceRows(dy0, dy1)
		if lvl.in.end < y1 {
			return nil // it needs more rows
		}
		srcOff := (y0 - lvl.in.start) * lvl.srcW * size
		srcLen := (y1 - y0) * lvl.srcW * size
		var srcMask []byte
		if lvl.in.mask != nil {
			off := (y0 - lvl.in.start) * lvl.srcW
			srcMask = lvl.in.mask[off : off+(y1-y0)*lvl.srcW]
		}
		dstPlanes := make([][]byte, len(bands))
		alphaMask := alphaRows(b.alpha, bands, lvl.in.planes, srcOff, srcLen, size)
		err := parallel(ctx, len(bands), b.w.concurrency, func(i int) error {
			dst := make([]byte, (dy1-dy0)*img.width*size)
			step, mask := lvl.step, srcMask
			switch {
			case b.ownMask[bands[i]]:
				step, mask = lvl.alphaStep, nil
			case alphaMask != nil:
				mask = alphaMask
			}
			if err := step.Resample(dst, dy0, dy1, lvl.in.planes[i][srcOff:srcOff+srcLen], mask); err != nil {
				return err
			}
			dstPlanes[i] = dst
			return nil
		})
		if err != nil {
			return err
		}
		var dstMask []byte
		if lvl.mask != nil {
			dstMask = make([]byte, (dy1-dy0)*img.width)
			if err := lvl.maskStep.Resample(dstMask, dy0, dy1, srcMask, nil); err != nil {
				return err
			}
		}
		if lvl.pendingRow == 0 && dy0%img.tileH == 0 {
			for i := range lvl.pending {
				if lvl.pending[i] == nil {
					lvl.pending[i] = make([]byte, 0, img.tileH*img.width*size)
				}
				lvl.pending[i] = lvl.pending[i][:0]
			}
			if lvl.mask != nil {
				if lvl.pendingMask == nil {
					lvl.pendingMask = make([]byte, 0, img.tileH*img.width)
				}
				lvl.pendingMask = lvl.pendingMask[:0]
			}
		}
		for i := range lvl.pending {
			lvl.pending[i] = append(lvl.pending[i], dstPlanes[i]...)
		}
		if lvl.mask != nil {
			lvl.pendingMask = append(lvl.pendingMask, dstMask...)
		}
		lvl.pendingRow += dy1 - dy0
		lvl.next = dy1
		if dy1 == tileEnd {
			if err := b.encodeRow(ctx, lvl, bands, dy1-lvl.pendingRow, dy1, lvl.pending, lvl.pendingMask); err != nil {
				return err
			}
			lvl.pendingRow = 0
		}
		if dy1 < img.height {
			nextY0, _ := lvl.step.SourceRows(dy1, min(dy1+buildStepRows, min((dy1/img.tileH+1)*img.tileH, img.height)))
			lvl.in.drop(nextY0)
		} else {
			lvl.in.drop(lvl.in.end)
		}
		if k+1 < len(b.levels) {
			if err := b.feed(ctx, k+1, bands, dy1-dy0, dstPlanes, dstMask); err != nil {
				return err
			}
		}
	}
	return nil
}

// alphaRows returns source rows of the alpha band as a mask: one byte per pixel, not
// zero where the pixel is valid.
func alphaRows(alpha int, bands []int, planes [][]byte, off, n, size int) []byte {
	if alpha < 0 {
		return nil
	}
	for i, band := range bands {
		if band != alpha {
			continue
		}
		rows := planes[i][off : off+n]
		if size == 1 {
			return rows
		}
		mask := make([]byte, n/size)
		for p := range mask {
			for _, c := range rows[p*size : (p+1)*size] {
				mask[p] |= c
			}
		}
		return mask
	}
	return nil
}

// encodeRow encodes a row of tiles of an overview into its temporary stream.
func (b *builder) encodeRow(ctx context.Context, lvl *buildLevel, bands []int, dy0, dy1 int, planes [][]byte, mask []byte) error {
	img := lvl.img
	size := b.w.plan.dt.Size
	y := dy0 / img.tileH
	win := geotiff.Window{Row: dy0, Width: img.width, Height: dy1 - dy0}
	level := b.w.spec.Level
	if img.planar {
		for i, band := range bands {
			tiles := make([][]byte, img.across)
			err := parallel(ctx, img.across, b.w.concurrency, func(x int) error {
				t, err := encodeTile(img, size, band, planes[i], win, x, y, level)
				tiles[x] = t
				return err
			})
			if err != nil {
				return err
			}
			for x, t := range tiles {
				img.counts[blockIndex(img, x, y, band)] = uint64(len(t))
				if err := lvl.stream[band].write(ctx, t); err != nil {
					return err
				}
			}
		}
		return nil
	}
	data := planes[0]
	if len(planes) > 1 {
		data = make([]byte, 0, len(planes)*len(planes[0]))
		for _, p := range planes {
			data = append(data, p...)
		}
	}
	tiles := make([][]byte, img.across)
	var masks [][]byte
	if lvl.mask != nil {
		masks = make([][]byte, img.across)
	}
	err := parallel(ctx, img.across, b.w.concurrency, func(x int) error {
		t, err := encodeTile(img, size, -1, data, win, x, y, level)
		if err != nil {
			return err
		}
		tiles[x] = t
		if lvl.mask != nil {
			m, err := encodeMaskTile(lvl.mask, mask, win, x, y)
			if err != nil {
				return err
			}
			masks[x] = m
		}
		return nil
	})
	if err != nil {
		return err
	}
	for x, t := range tiles {
		index := y*img.across + x
		img.counts[index] = uint64(len(t))
		if err := lvl.stream[0].write(ctx, t); err != nil {
			return err
		}
		if lvl.mask != nil {
			lvl.mask.counts[index] = uint64(len(masks[x]))
			if err := lvl.stream[0].write(ctx, masks[x]); err != nil {
				return err
			}
		}
	}
	return nil
}

// copyBuilt is the second pass for one overview level: it copies the encoded tiles
// out of the temporary store with their leaders and trailers.
func (w *writer) copyBuilt(level int) error {
	lvl := w.builder.levels[level-w.builder.from-1]
	img := lvl.img
	for k, st := range lvl.stream {
		for y := range img.down {
			for x := range img.across {
				index := blockIndex(img, x, y, k)
				t, err := st.read(w.ctx, int(img.counts[index]))
				if err != nil {
					return err
				}
				if err := w.emit(img, index, t); err != nil {
					return err
				}
				if lvl.mask != nil {
					mi := y*img.across + x
					m, err := st.read(w.ctx, int(lvl.mask.counts[mi]))
					if err != nil {
						return err
					}
					if err := w.emit(lvl.mask, mi, m); err != nil {
						return err
					}
				}
			}
		}
		st.cur = nil // empty, but at the end of the last object, which it would keep
	}
	return nil
}

// cleanup deletes what is left of the temporary objects.
func (b *builder) cleanup(ctx context.Context) {
	for _, lvl := range b.levels {
		for _, st := range lvl.stream {
			for _, k := range st.keys {
				if k != "" {
					b.temp.Delete(context.WithoutCancel(ctx), k)
				}
			}
		}
	}
}
