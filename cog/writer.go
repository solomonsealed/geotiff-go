package cog

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"runtime"
	"sync"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/codec"
	zarr "github.com/solomonsealed/zarr-go"
)

// Write writes a COG to out. It reads each level from src in file order, smallest
// overview first, and holds one row of tiles at a time. If src supplies no overview
// levels and they are needed, it builds them with Spec.Overviews.Resampling: that
// reads full resolution twice, and keeps the encoded overviews in Spec.Overviews.Temp
// until their place in the file. With Spec.Overviews.Complete, it builds the levels
// below the smallest one src supplies in the same way, reading that level twice.
func Write(ctx context.Context, out Output, spec Spec, src Source) error {
	s := spec
	if err := s.normalize(); err != nil {
		return err
	}
	if s.Mask {
		if _, ok := src.(MaskSource); !ok {
			return specError("Spec.Mask is set and the source is no MaskSource")
		}
	}
	levels, built, err := overviewSizes(&s, src)
	if err != nil {
		return err
	}
	s.overviewLevels = len(levels)
	p, err := newPlan(&s, levels)
	if err != nil {
		return err
	}
	w := &writer{ctx: ctx, out: out, plan: p, spec: &s, src: src}
	w.concurrency = s.Concurrency
	if w.concurrency == 0 {
		w.concurrency = runtime.GOMAXPROCS(0)
	}

	if built > 0 {
		b, err := newBuilder(w, len(levels)-built)
		if err != nil {
			return err
		}
		defer b.cleanup(ctx)
		if err := b.run(ctx); err != nil {
			return err
		}
		w.builder = b
	}
	if err := w.writeAll(); err != nil {
		return err
	}
	header, err := p.header()
	if err != nil {
		return err
	}
	return out.PatchStart(0, header)
}

type writer struct {
	ctx         context.Context
	out         Output
	plan        *plan
	spec        *Spec
	src         Source
	builder     *builder
	concurrency int
	pos         int64
	scratch     []byte
}

// writeAll reserves the header region and writes every tile in file order.
func (w *writer) writeAll() error {
	p := w.plan
	zeros := make([]byte, min(p.size, 1<<16))
	for left := p.size; left > 0; {
		n := min(left, int64(len(zeros)))
		if _, err := w.out.Write(zeros[:n]); err != nil {
			return fmt.Errorf("cog: writing the header region: %w", err)
		}
		left -= n
	}
	w.pos = p.size
	for i := len(p.levels) - 1; i >= 0; i-- {
		var err error
		if w.builder != nil && i > w.builder.from {
			err = w.copyBuilt(i)
		} else {
			err = w.writeLevel(i)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// emit writes one tile with its leader and trailer, and records where it went.
func (w *writer) emit(img *tiffImage, index int, tile []byte) error {
	if !w.plan.big && w.pos+int64(len(tile))+8 > math.MaxUint32 {
		return specError("the file passes 4 GiB in classic TIFF: set BigTIFF to Yes or Auto")
	}
	if int64(len(tile)) > math.MaxUint32 {
		return fmt.Errorf("cog: a tile of %d bytes", len(tile))
	}
	var leader [4]byte
	binary.LittleEndian.PutUint32(leader[:], uint32(len(tile)))
	if _, err := w.out.Write(leader[:]); err != nil {
		return err
	}
	if _, err := w.out.Write(tile); err != nil {
		return err
	}
	img.offsets[index] = uint64(w.pos + 4)
	img.counts[index] = uint64(len(tile))
	w.pos += 4 + int64(len(tile))
	if len(tile) >= 4 {
		if _, err := w.out.Write(tile[len(tile)-4:]); err != nil {
			return err
		}
		w.pos += 4
	}
	return nil
}

// checkArray checks an array from a source, and returns its data with band first.
func checkArray(nd *zarr.NDArray, bands, height, width int, dt zarr.DataType, what string) ([]byte, error) {
	if nd == nil {
		return nil, fmt.Errorf("cog: %s: a nil array", what)
	}
	if !nd.DataType.Equal(dt) {
		return nil, fmt.Errorf("cog: %s: data type %s, wanted %s", what, nd.DataType.Name, dt.Name)
	}
	switch {
	case len(nd.Shape) == 3 && nd.Shape[0] == uint64(bands) && nd.Shape[1] == uint64(height) && nd.Shape[2] == uint64(width):
	case len(nd.Shape) == 2 && bands == 1 && nd.Shape[0] == uint64(height) && nd.Shape[1] == uint64(width):
	default:
		return nil, fmt.Errorf("cog: %s: shape %v, wanted (%d, %d, %d)", what, nd.Shape, bands, height, width)
	}
	if want := bands * height * width * dt.Size; len(nd.Data) != want {
		return nil, fmt.Errorf("cog: %s: %d bytes, wanted %d", what, len(nd.Data), want)
	}
	return nd.Data, nil
}

// readPixels reads a window of a level. band < 0 reads all bands.
func (w *writer) readPixels(level, band int, win geotiff.Window) ([]byte, error) {
	bands := w.spec.Bands
	what := fmt.Sprintf("level %d window %+v", level, win)
	if band >= 0 {
		if bs, ok := w.src.(BandSource); ok {
			nd, err := bs.ReadBand(w.ctx, level, band, win)
			if err != nil {
				return nil, fmt.Errorf("cog: reading %s: %w", what, err)
			}
			return checkArray(nd, 1, win.Height, win.Width, w.plan.dt, what)
		}
	}
	nd, err := w.src.Read(w.ctx, level, win)
	if err != nil {
		return nil, fmt.Errorf("cog: reading %s: %w", what, err)
	}
	data, err := checkArray(nd, bands, win.Height, win.Width, w.plan.dt, what)
	if err != nil {
		return nil, err
	}
	if band >= 0 {
		plane := win.Height * win.Width * w.plan.dt.Size
		return data[band*plane : (band+1)*plane], nil
	}
	return data, nil
}

// readMask reads a window of a level's mask, as bytes.
func (w *writer) readMask(level int, win geotiff.Window) ([]byte, error) {
	what := fmt.Sprintf("the mask of level %d window %+v", level, win)
	nd, err := w.src.(MaskSource).ReadMask(w.ctx, level, win)
	if err != nil {
		return nil, fmt.Errorf("cog: reading %s: %w", what, err)
	}
	return checkArray(nd, 1, win.Height, win.Width, maskType, what)
}

var maskType = zarr.MustDataType("uint8")

// writeLevel reads one level from the source and writes its tiles.
func (w *writer) writeLevel(level int) error {
	img := w.plan.levels[level].image
	if img.planar {
		for band := range img.bands {
			if err := w.writeLevelBand(level, band); err != nil {
				return err
			}
		}
		return nil
	}
	return w.writeLevelBand(level, -1)
}

// writeLevelBand writes the tiles of one band of a planar level, or of a chunky
// level with band -1, reading a row of tiles at a time, or ReadTiles across.
func (w *writer) writeLevelBand(level, band int) error {
	l := w.plan.levels[level]
	img := l.image
	readAcross := img.across
	if w.spec.ReadTiles > 0 {
		readAcross = min(w.spec.ReadTiles, img.across)
	}
	for y := range img.down {
		for x0 := 0; x0 < img.across; x0 += readAcross {
			x1 := min(x0+readAcross, img.across)
			win := geotiff.Window{
				Col:    x0 * img.tileW,
				Row:    y * img.tileH,
				Width:  min(x1*img.tileW, img.width) - x0*img.tileW,
				Height: min((y+1)*img.tileH, img.height) - y*img.tileH,
			}
			data, err := w.readPixels(level, band, win)
			if err != nil {
				return err
			}
			var mask []byte
			if l.mask != nil {
				if mask, err = w.readMask(level, win); err != nil {
					return err
				}
			}
			if err := w.encodeTiles(l, band, y, x0, x1, win, data, mask); err != nil {
				return err
			}
		}
	}
	return nil
}

// encodeTiles encodes tiles [x0, x1) of a row, up to the concurrency limit at once,
// and writes them in order.
func (w *writer) encodeTiles(l planLevel, band, y, x0, x1 int, win geotiff.Window, data, mask []byte) error {
	img := l.image
	count := x1 - x0
	group := min(max(w.concurrency, 1), count)
	tiles := make([][]byte, group)
	masks := make([][]byte, group)
	for start := 0; start < count; start += group {
		n := min(group, count-start)
		err := parallel(w.ctx, n, w.concurrency, func(i int) error {
			x := x0 + start + i
			t, err := encodeTile(img, w.plan.dt.Size, band, data, win, x, y, w.spec.Level)
			if err != nil {
				return err
			}
			tiles[i] = t
			if l.mask != nil {
				m, err := encodeMaskTile(l.mask, mask, win, x, y)
				if err != nil {
					return err
				}
				masks[i] = m
			}
			return nil
		})
		if err != nil {
			return err
		}
		for i := range n {
			x := x0 + start + i
			index := blockIndex(img, x, y, band)
			if err := w.emit(img, index, tiles[i]); err != nil {
				return err
			}
			tiles[i] = nil
			if l.mask != nil {
				if err := w.emit(l.mask, y*img.across+x, masks[i]); err != nil {
					return err
				}
				masks[i] = nil
			}
		}
	}
	return nil
}

func blockIndex(img *tiffImage, x, y, band int) int {
	i := y*img.across + x
	if img.planar {
		i += band * img.across * img.down
	}
	return i
}

// tilePool holds tile buffers: a Worker's memory is mostly garbage otherwise.
var tilePool sync.Pool

func getTile(n int) []byte {
	if v := tilePool.Get(); v != nil {
		b := *v.(*[]byte)
		if cap(b) >= n {
			b = b[:n]
			clear(b)
			return b
		}
	}
	return make([]byte, n)
}

func putTile(b []byte) { tilePool.Put(&b) }

// encodeTile cuts tile (x, y) out of a window of pixels shaped (band, y, x), pads it
// with zeros past the image's edge as GDAL does, and encodes it. band >= 0 means the
// window holds that one band of a planar image.
func encodeTile(img *tiffImage, size, band int, data []byte, win geotiff.Window, x, y, level int) ([]byte, error) {
	tile := getTile(img.tileBytes)
	defer putTile(tile)

	// The overlap of the tile and the image, relative to the window.
	col0 := x*img.tileW - win.Col
	row0 := y*img.tileH - win.Row
	cols := min((x+1)*img.tileW, img.width) - x*img.tileW
	rows := min((y+1)*img.tileH, img.height) - y*img.tileH
	if col0 < 0 || row0 < 0 || col0+cols > win.Width || row0+rows > win.Height {
		return nil, fmt.Errorf("cog: tile (%d, %d) is outside window %+v", x, y, win)
	}
	if img.planar || img.bands == 1 {
		for r := range rows {
			src := (row0+r)*win.Width*size + col0*size
			copy(tile[r*img.rowBytes:], data[src:src+cols*size])
		}
	} else {
		plane := win.Width * win.Height * size
		for b := range img.bands {
			for r := range rows {
				src := data[b*plane+((row0+r)*win.Width+col0)*size:]
				dst := tile[r*img.rowBytes+b*size:]
				pixel := img.bands * size
				switch size {
				case 1:
					for c := range cols {
						dst[c*pixel] = src[c]
					}
				case 2:
					for c := range cols {
						p := dst[c*pixel : c*pixel+2]
						q := src[2*c : 2*c+2]
						p[0], p[1] = q[0], q[1]
					}
				default:
					for c := range cols {
						copy(dst[c*pixel:c*pixel+size], src[c*size:(c+1)*size])
					}
				}
			}
		}
	}

	if img.predictor != codec.PredictorNone {
		stride := img.bands
		if img.planar {
			stride = 1
		}
		err := codec.ApplyPredictor(tile, codec.PredictorParams{
			Predictor:   img.predictor,
			RowBytes:    img.rowBytes,
			SampleBytes: size,
			Stride:      stride,
			Float:       img.sampleFormat == 3,
		})
		if err != nil {
			return nil, err
		}
	}
	return codec.Encode(img.compression, nil, tile, codec.Params{
		RowBytes:      img.rowBytes,
		BitsPerSample: img.bits,
		Level:         level,
	})
}

// encodeMaskTile packs a mask tile into 1-bit samples and encodes it. As GDAL does,
// any non-zero value is valid.
func encodeMaskTile(img *tiffImage, mask []byte, win geotiff.Window, x, y int) ([]byte, error) {
	tile := getTile(img.tileBytes)
	defer putTile(tile)
	col0 := x*img.tileW - win.Col
	row0 := y*img.tileH - win.Row
	cols := min((x+1)*img.tileW, img.width) - x*img.tileW
	rows := min((y+1)*img.tileH, img.height) - y*img.tileH
	for r := range rows {
		src := mask[(row0+r)*win.Width+col0:]
		dst := tile[r*img.rowBytes:]
		for c := range cols {
			if src[c] != 0 {
				dst[c>>3] |= 0x80 >> (c & 7)
			}
		}
	}
	return codec.Encode(img.compression, nil, tile, codec.Params{RowBytes: img.rowBytes, BitsPerSample: 1})
}

// parallel runs f(0) to f(n-1), at most limit at once, and returns the first error.
func parallel(ctx context.Context, n, limit int, f func(i int) error) error {
	if n == 1 || limit <= 1 {
		for i := range n {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := f(i); err != nil {
				return err
			}
		}
		return nil
	}
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
		next     int
	)
	for range min(limit, n) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				i := next
				next++
				stop := i >= n || firstErr != nil
				mu.Unlock()
				if stop || ctx.Err() != nil {
					return
				}
				if err := f(i); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					return
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}
