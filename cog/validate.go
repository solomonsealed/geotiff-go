package cog

// Validate is a port of GDAL's validate_cloud_optimized_geotiff.py, which is under
// the MIT licence:
//
// Copyright (c) 2017, Even Rouault
//
// SPDX-License-Identifier: MIT
//
// Its checks, their order and its messages are the script's, so Validate and the
// script reject the same files with the same words. The port is of GDAL 3.10.1's
// script, and for images whose bands have tiles of their own of GDAL 3.11's, the first
// to look at more than one band.

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"strings"

	geotiff "github.com/solomonsealed/geotiff-go"
	zarr "github.com/solomonsealed/zarr-go"
)

// ValidateOptions configures Validate.
type ValidateOptions struct {
	// Full checks each tile's leader and trailer and the order of the tiles, the
	// script's --full-check. It reads every leader and trailer in ranged
	// requests, one for each run of them that touch: in GDAL's layout a tile's
	// trailer and the leader after it, so about one request a tile.
	Full bool
	// CheckTiled reports a large untiled file as an error. The script's default,
	// and this one's unless SkipTiled is set.
	SkipTiled bool
	// Open passes options to geotiff.Open. Its Concurrency also limits the
	// requests the full check has in flight. Its Limits also bound the
	// validator's own reads: MaxTagBytes the ghost area, and MaxBlockArrayBytes
	// each request for leaders and trailers.
	Open *geotiff.Options
}

// Report is what Validate found. A file is a valid COG if it has no errors. Warnings
// don't make it invalid.
type Report struct {
	Errors   []string
	Warnings []string
	// IFDOffsets and DataOffsets give the offset of each image's IFD and first
	// tile, with the full-resolution image first.
	IFDOffsets  []int64
	DataOffsets []int64
}

// Valid reports whether the file has no errors.
func (r *Report) Valid() bool { return len(r.Errors) == 0 }

// HeadersSize returns the number of bytes holding every IFD, which is what a reader
// needs to fetch at the start of a valid COG: the first tile's offset.
func (r *Report) HeadersSize() int64 {
	var size int64
	for _, o := range r.DataOffsets {
		if size == 0 || (o != 0 && o < size) {
			size = o
		}
	}
	return size
}

// ErrNotGeoTIFF is the script's complaint about a file it can't open: the error
// wraps what stopped it.
var ErrNotGeoTIFF = errors.New("cog: invalid file")

// Validate checks that the file at key in st has a Cloud Optimized structure. An
// error means it isn't a TIFF that can be opened, or that reading it failed.
func Validate(ctx context.Context, st zarr.Store, key string, opts *ValidateOptions) (*Report, error) {
	if opts == nil {
		opts = &ValidateOptions{}
	}
	st = &headStore{Store: st, key: key}
	f, err := geotiff.Open(ctx, st, key, opts.Open)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotGeoTIFF, err)
	}
	return validateFile(ctx, st, f, opts)
}

// headStore keeps the start of a file, which is what Open reads first. It holds the
// ghost area, which the script reads again.
type headStore struct {
	zarr.Store
	key  string
	head []byte
}

func (s *headStore) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	if key != s.key {
		return s.Store.Get(ctx, key, r)
	}
	if n := int64(len(s.head)); r.Offset >= 0 && r.Length > 0 && r.Length <= n && r.Offset <= n-r.Length {
		return s.head[r.Offset:][:r.Length], true, nil
	}
	data, ok, err := s.Store.Get(ctx, key, r)
	if s.head == nil && r.Offset == 0 { // Open's first request, which no other overlaps
		s.head = data
	}
	return data, ok, err
}

func validateFile(ctx context.Context, st zarr.Store, f *geotiff.File, opts *ValidateOptions) (*Report, error) {
	r := &Report{}
	main := f.Main()
	ovs := main.Overviews()

	// A sidecar file only exists where its store can show one.
	sidecar := func(ext string) bool {
		data, ok, err := st.Get(ctx, f.Key()+ext, zarr.ByteRange{Offset: 0, Length: 1})
		return err == nil && ok && len(data) > 0
	}
	concurrency := runtime.GOMAXPROCS(0)
	if opts.Open != nil && opts.Open.Concurrency > 0 {
		concurrency = opts.Open.Concurrency
	}
	// What needs a request of its own is asked for at the same time: whether there is a
	// sidecar, and where each image's blocks start.
	images := append([]*geotiff.Image{main}, ovs...)
	offsets, offsetErrs := make([]int64, len(images)), make([]error, len(images))
	var ovrFile bool
	err := parallel(ctx, len(images)+1, concurrency, func(i int) error {
		if i == 0 {
			ovrFile = sidecar(".ovr")
		} else {
			offsets[i-1], offsetErrs[i-1] = firstBlockOffset(ctx, images[i-1])
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if ovrFile {
		r.Errors = append(r.Errors, "Overviews found in external .ovr file. They should be internal")
	}

	blockW, _ := main.TileSize()
	if main.Width() > 512 || main.Height() > 512 {
		if !opts.SkipTiled && blockW == main.Width() && blockW > 1024 {
			r.Errors = append(r.Errors, "The file is greater than 512xH or Wx512, but is not tiled")
		}
		if len(ovs) == 0 {
			r.Warnings = append(r.Warnings, "The file is greater than 512xH or Wx512, it is recommended to include internal overviews")
		}
	}

	ifdOffset := main.IFDOffset()
	r.IFDOffsets = []int64{ifdOffset}
	var orderMajor, leader, trailer, maskInterleaved bool
	if ifdOffset != 8 && ifdOffset != 16 {
		expected := int64(8)
		if f.BigTIFF() {
			expected = 16
		}
		// Whether a ghost area is present is judged by its first line.
		const pattern = "GDAL_STRUCTURAL_METADATA_SIZE=000000 bytes\n"
		head, ok, err := st.Get(ctx, f.Key(), zarr.ByteRange{Offset: expected, Length: int64(len(pattern))})
		if err != nil || !ok {
			head = nil
		}
		if len(head) == len(pattern) && strings.HasPrefix(string(head), "GDAL_STRUCTURAL_METADATA_SIZE=") {
			size := 0
			for _, c := range head[len("GDAL_STRUCTURAL_METADATA_SIZE=") : len("GDAL_STRUCTURAL_METADATA_SIZE=")+6] {
				if c < '0' || c > '9' {
					return nil, fmt.Errorf("%w: bad ghost area size", ErrNotGeoTIFF)
				}
				size = 10*size + int(c-'0')
			}
			// The area is metadata, so it counts against MaxTagBytes, whose
			// defaults are past the most six digits can declare.
			if opts.Open != nil && opts.Open.Limits.MaxTagBytes > 0 && int64(size) > opts.Open.Limits.MaxTagBytes {
				return nil, fmt.Errorf("%w: %w: a ghost area of %d bytes", ErrNotGeoTIFF, geotiff.ErrLimit, size)
			}
			// An area of size 0 is empty, as the script reads it. To a store, a
			// length of 0 means to the end of the file.
			var text []byte
			if size > 0 {
				text, ok, err = st.Get(ctx, f.Key(), zarr.ByteRange{Offset: expected + int64(len(pattern)), Length: int64(size)})
				if err != nil {
					return nil, err
				}
			}
			if ok {
				md := string(text)
				orderMajor = strings.Contains(md, "BLOCK_ORDER=ROW_MAJOR")
				leader = strings.Contains(md, "BLOCK_LEADER=SIZE_AS_UINT4")
				trailer = strings.Contains(md, "BLOCK_TRAILER=LAST_4_BYTES_REPEATED")
				maskInterleaved = strings.Contains(md, "MASK_INTERLEAVED_WITH_IMAGERY=YES")
				if strings.Contains(md, "KNOWN_INCOMPATIBLE_EDITION=YES") {
					r.Errors = append(r.Errors, "KNOWN_INCOMPATIBLE_EDITION=YES is declared in the file")
				}
			}
			expected += int64(len(pattern)) + int64(size)
			expected += expected % 2 // IFDs start on a 2-byte boundary
		}
		if expected != ifdOffset {
			r.Errors = append(r.Errors, fmt.Sprintf("The offset of the main IFD should be %d. It is %d instead", expected, ifdOffset))
		}
	}

	for i, ov := range ovs {
		// Overviews by descending sizes.
		if i == 0 {
			if ov.Width() > main.Width() || ov.Height() > main.Height() {
				r.Errors = append(r.Errors, "First overview has larger dimension than main band")
			}
		} else {
			prev := ovs[i-1]
			if ov.Width() > prev.Width() || ov.Height() > prev.Height() {
				r.Errors = append(r.Errors, fmt.Sprintf("Overview of index %d has larger dimension than overview of index %d", i, i-1))
			}
		}
		if bw, _ := ov.TileSize(); !opts.SkipTiled && bw == ov.Width() && bw > 1024 {
			r.Errors = append(r.Errors, fmt.Sprintf("Overview of index %d is not tiled", i))
		}
		// IFDs of descending overviews by increasing offsets.
		off := ov.IFDOffset()
		r.IFDOffsets = append(r.IFDOffsets, off)
		if off < r.IFDOffsets[len(r.IFDOffsets)-2] {
			if i == 0 {
				r.Errors = append(r.Errors, fmt.Sprintf("The offset of the IFD for overview of index %d is %d, whereas it should be greater than the one of the main image, which is at byte %d", i, off, r.IFDOffsets[len(r.IFDOffsets)-2]))
			} else {
				r.Errors = append(r.Errors, fmt.Sprintf("The offset of the IFD for overview of index %d is %d, whereas it should be greater than the one of index %d, which is at byte %d", i, off, i-1, r.IFDOffsets[len(r.IFDOffsets)-2]))
			}
		}
	}

	// The imagery starts with the smallest overview and ends with full resolution.
	for _, err := range offsetErrs {
		if err != nil {
			return nil, err
		}
	}
	r.DataOffsets = offsets
	d := r.DataOffsets
	if last := d[len(d)-1]; last != 0 && last < r.IFDOffsets[len(r.IFDOffsets)-1] {
		if len(ovs) > 0 {
			r.Errors = append(r.Errors, "The offset of the first block of the smallest overview should be after its IFD")
		} else {
			r.Errors = append(r.Errors, "The offset of the first block of the image should be after its IFD")
		}
	}
	for i := len(d) - 2; i > 0; i-- {
		if d[i] != 0 && d[i] < d[i+1] {
			r.Errors = append(r.Errors, fmt.Sprintf("The offset of the first block of overview of index %d should be after the one of the overview of index %d", i-1, i))
		}
	}
	if len(d) >= 2 && d[0] != 0 && d[0] < d[1] {
		r.Errors = append(r.Errors, fmt.Sprintf("The offset of the first block of the main resolution image should be after the one of the overview of index %d", len(ovs)-1))
	}

	if opts.Full && (orderMajor || leader || trailer || maskInterleaved) {
		// A mask is checked as a band of its own unless it is in a sidecar. The
		// script asks for each image with a mask; this asks once.
		checked, external := false, false
		internalMask := func(img *geotiff.Image) bool {
			if img.Mask() == nil {
				return false
			}
			if !checked {
				checked, external = true, sidecar(".msk")
			}
			return !external
		}
		bands := []fullBand{{"Main resolution image", main, maskInterleaved}}
		if internalMask(main) {
			bands = append(bands, fullBand{"Mask band of main resolution image", main.Mask(), false})
		}
		for i, ov := range ovs {
			bands = append(bands, fullBand{fmt.Sprintf("Overview %d", i), ov, maskInterleaved})
			if internalMask(ov) {
				bands = append(bands, fullBand{fmt.Sprintf("Mask band of overview %d", i), ov.Mask(), false})
			}
		}
		maxRun := int64(maxPrefetchRun)
		if opts.Open != nil {
			if l := opts.Open.Limits.MaxBlockArrayBytes; l > 0 {
				maxRun = min(maxRun, l)
			}
		}
		c := fullChecker{
			ctx: ctx, st: st, key: f.Key(), r: r, orderMajor: orderMajor, leader: leader, trailer: trailer,
			// The ghost area says INTERLEAVE=BAND for this layout too.
			tileInterleaved: main.Metadata("IMAGE_STRUCTURE")["INTERLEAVE"] == "TILE",
		}
		c.prefetch(bands, concurrency, maxRun)
		for _, b := range bands {
			if err := c.image(b); err != nil {
				return nil, err
			}
		}
	}
	return r, nil
}

// firstBlockOffset returns the offset of an image's first block that exists, or 0.
func firstBlockOffset(ctx context.Context, img *geotiff.Image) (int64, error) {
	across, down := img.Blocks()
	for y := range down {
		for x := range across {
			off, _, err := img.BlockInfo(ctx, x, y, 0)
			if err != nil {
				return 0, err
			}
			if off != 0 {
				return off, nil
			}
		}
	}
	return 0, nil
}

// fullBand is an image or a mask that the full check looks at.
type fullBand struct {
	name            string
	img             *geotiff.Image
	maskInterleaved bool
}

// fullChecker is the script's full_check_band. It reads the leaders and trailers
// it checks from what prefetch fetched.
type fullChecker struct {
	ctx                         context.Context
	st                          zarr.Store
	key                         string
	r                           *Report
	orderMajor, leader, trailer bool
	// tileInterleaved says that a band-interleaved image has the first tile of each
	// band, then the second of each, and not band after band.
	tileInterleaved bool
	// last is the offset of the block checked before.
	last int64
	// runs holds what prefetch fetched, by offset. A run it didn't fetch has
	// no data.
	runs []fetched
}

type fetched struct {
	off  int64
	data []byte
}

// maxPrefetchRun bounds a request of prefetch's. In GDAL's layout a run is a
// trailer and the next leader, 12 bytes: only a malformed file makes a long one.
const maxPrefetchRun = 1 << 20

// prefetch fetches every leader and trailer that checking the bands will read.
// Ranges that touch or overlap share a request of up to maxRun bytes: in GDAL's
// layout a block's trailer runs into the leader of the next block, or of its
// mask's block. Up to concurrency requests are in flight. A run whose request
// fails stops the fetching and is left out, and so is anything after a block
// that can't be found: the check then reads those ranges one by one, as the
// script does, and returns the same error.
func (c *fullChecker) prefetch(bands []fullBand, concurrency int, maxRun int64) {
	type span struct{ off, end int64 }
	var spans []span
plan:
	for _, b := range bands {
		across, down := b.img.Blocks()
		for i := range b.img.BlockCount() {
			off, count, err := b.img.BlockInfo(c.ctx, i%across, i/across%down, i/across/down)
			if err != nil {
				break plan
			}
			if off <= 0 {
				continue
			}
			// A range that would start before the file, or whose end
			// overflows, is left for the check, which finds it missing.
			if c.leader && off >= 4 {
				spans = append(spans, span{off - 4, off})
			}
			if c.trailer && count >= 4 && count <= math.MaxInt64-4-off {
				spans = append(spans, span{off + count - 4, off + count + 4})
			}
		}
	}
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.off, b.off) })
	runs := spans[:0]
	for _, s := range spans {
		if n := len(runs); n > 0 && s.off <= runs[n-1].end && max(runs[n-1].end, s.end)-runs[n-1].off <= maxRun {
			runs[n-1].end = max(runs[n-1].end, s.end)
		} else {
			runs = append(runs, s)
		}
	}
	c.runs = make([]fetched, len(runs))
	for i, s := range runs {
		c.runs[i].off = s.off
	}
	parallel(c.ctx, len(runs), concurrency, func(i int) error {
		s := runs[i]
		data, ok, err := c.st.Get(c.ctx, c.key, zarr.ByteRange{Offset: s.off, Length: s.end - s.off})
		if err != nil || !ok {
			return errStopPrefetch
		}
		c.runs[i].data = data
		return nil
	})
}

// errStopPrefetch stops prefetch's requests. The check reports what went wrong.
var errStopPrefetch = errors.New("cog: a prefetched range is missing")

// get returns n bytes at off, from a prefetched run that holds them all, or else
// from the store.
func (c *fullChecker) get(off, n int64) ([]byte, bool, error) {
	// The run that can hold off is the last one to start at or before it.
	i, found := slices.BinarySearchFunc(c.runs, off, func(r fetched, off int64) int { return cmp.Compare(r.off, off) })
	if !found {
		i--
	}
	if i >= 0 {
		r := c.runs[i]
		if at := off - r.off; at+n <= int64(len(r.data)) {
			return r.data[at : at+n], true, nil
		}
	}
	return c.st.Get(c.ctx, c.key, zarr.ByteRange{Offset: off, Length: n})
}

// image checks the blocks of an image, band after band if each band has blocks of its
// own.
func (c *fullChecker) image(b fullBand) error {
	c.last = 0
	bands := b.img.Bands()
	if bands == 1 || b.img.PlanarConfig() == geotiff.PlanarChunky {
		return c.band(b.name, b.img, 0, b.maskInterleaved)
	}
	for band := range bands {
		if c.tileInterleaved {
			c.last = 0
		}
		name := fmt.Sprintf("Band %d of %s%s", band+1, strings.ToLower(b.name[:1]), b.name[1:])
		// A mask's tile follows the last band's.
		if err := c.band(name, b.img, band, b.maskInterleaved && c.tileInterleaved && band == bands-1); err != nil {
			return err
		}
	}
	if !c.tileInterleaved || !c.orderMajor {
		return nil
	}
	// The order of the bands within each tile. For an overview, the script looks at
	// the blocks of the full image again.
	across, down := b.img.Blocks()
	c.last = 0
	for i := range across * down * bands {
		x, y := i/bands%across, i/bands/across
		off, _, err := b.img.BlockInfo(c.ctx, x, y, i%bands)
		if err != nil {
			return err
		}
		if off > 0 {
			if off < c.last {
				c.r.Errors = append(c.r.Errors, fmt.Sprintf("%s: offset of block (%d, %d) is smaller than previous block", b.name, x, y))
			}
			c.last = off
		}
	}
	return nil
}

// band is the script's full_check_band. Band 0 stands for all bands of a chunky image.
func (c *fullChecker) band(name string, img *geotiff.Image, band int, maskInterleaved bool) error {
	across, down := img.Blocks()
	var mask *geotiff.Image
	if maskInterleaved {
		mask = img.Mask()
		if mask != nil {
			mw, mh := mask.TileSize()
			iw, ih := img.TileSize()
			if mw != iw || mh != ih {
				c.r.Errors = append(c.r.Errors, name+": mask block size is different from its imagery band")
				mask = nil
			}
		}
	}
	for y := range down {
		for x := range across {
			off, count, err := img.BlockInfo(c.ctx, x, y, band)
			if err != nil {
				return err
			}
			if off > 0 {
				if c.orderMajor && off < c.last {
					c.r.Errors = append(c.r.Errors, fmt.Sprintf("%s: offset of block (%d, %d) is smaller than previous block", name, x, y))
				}
				// A leader that would start before the file, or a trailer whose
				// end overflows, is missing. It isn't asked for: its range would
				// wrap to a negative offset or end, and a store takes a negative
				// offset as a suffix.
				if c.leader {
					if off < 4 {
						return fmt.Errorf("%w: no leader for block (%d, %d)", ErrNotGeoTIFF, x, y)
					}
					b, ok, err := c.get(off-4, 4)
					if err != nil {
						return err
					}
					if !ok || len(b) < 4 {
						return fmt.Errorf("%w: no leader for block (%d, %d)", ErrNotGeoTIFF, x, y)
					}
					if size := int64(binary.LittleEndian.Uint32(b)); size != count {
						c.r.Errors = append(c.r.Errors, fmt.Sprintf("%s: for block (%d, %d), size in leader bytes is %d instead of %d", name, x, y, size, count))
					}
				}
				if c.trailer && count >= 4 {
					if count > math.MaxInt64-4-off {
						return fmt.Errorf("%w: no trailer for block (%d, %d)", ErrNotGeoTIFF, x, y)
					}
					b, ok, err := c.get(off+count-4, 8)
					if err != nil {
						return err
					}
					if !ok || len(b) < 8 {
						return fmt.Errorf("%w: no trailer for block (%d, %d)", ErrNotGeoTIFF, x, y)
					}
					if string(b[:4]) != string(b[4:8]) {
						c.r.Errors = append(c.r.Errors, fmt.Sprintf("%s: for block (%d, %d), trailer bytes are invalid", name, x, y))
					}
				}
			}
			if mask != nil {
				maskOff, _, err := mask.BlockInfo(c.ctx, x, y, 0)
				if err != nil {
					return err
				}
				if off > 0 && maskOff > 0 {
					expected := off + count
					if c.leader {
						expected += 4
					}
					if c.trailer {
						expected += 4
					}
					if maskOff != expected {
						c.r.Errors = append(c.r.Errors, fmt.Sprintf("Mask of %s: for block (%d, %d), offset is %d, whereas %d was expected", name, x, y, maskOff, expected))
					}
				} else if off == 0 && maskOff > 0 {
					if c.orderMajor && maskOff < c.last {
						c.r.Errors = append(c.r.Errors, fmt.Sprintf("Mask of %s: offset of block (%d, %d) is smaller than previous block", name, x, y))
					}
					off = maskOff
				}
			}
			c.last = off
		}
	}
	return nil
}
