package cog

// Validate is a port of GDAL's validate_cloud_optimized_geotiff.py, which is under
// the MIT licence:
//
// Copyright (c) 2017, Even Rouault
//
// SPDX-License-Identifier: MIT
//
// Its checks, their order and its messages are the script's, so Validate and the
// script reject the same files with the same words.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	geotiff "github.com/solomonsealed/geotiff-go"
	zarr "github.com/solomonsealed/zarr-go"
)

// ValidateOptions configures Validate.
type ValidateOptions struct {
	// Full checks each tile's leader and trailer and the order of the tiles, the
	// script's --full-check. It reads every leader and trailer, in ranged requests.
	Full bool
	// CheckTiled reports a large untiled file as an error. The script's default,
	// and this one's unless SkipTiled is set.
	SkipTiled bool
	// Open passes options to geotiff.Open.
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
	f, err := geotiff.Open(ctx, st, key, opts.Open)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotGeoTIFF, err)
	}
	return validateFile(ctx, st, f, opts)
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
	if sidecar(".ovr") {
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
			text, ok, err := st.Get(ctx, f.Key(), zarr.ByteRange{Offset: expected + int64(len(pattern)), Length: int64(size)})
			if err != nil {
				return nil, err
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
	first, err := firstBlockOffset(ctx, main)
	if err != nil {
		return nil, err
	}
	r.DataOffsets = []int64{first}
	for _, ov := range ovs {
		o, err := firstBlockOffset(ctx, ov)
		if err != nil {
			return nil, err
		}
		r.DataOffsets = append(r.DataOffsets, o)
	}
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
		c := fullChecker{ctx: ctx, st: st, key: f.Key(), r: r, orderMajor: orderMajor, leader: leader, trailer: trailer}
		if err := c.band("Main resolution image", main, maskInterleaved); err != nil {
			return nil, err
		}
		if main.Mask() != nil && !sidecar(".msk") {
			if err := c.band("Mask band of main resolution image", main.Mask(), false); err != nil {
				return nil, err
			}
		}
		for i, ov := range ovs {
			if err := c.band(fmt.Sprintf("Overview %d", i), ov, maskInterleaved); err != nil {
				return nil, err
			}
			if ov.Mask() != nil && !sidecar(".msk") {
				if err := c.band(fmt.Sprintf("Mask band of overview %d", i), ov.Mask(), false); err != nil {
					return nil, err
				}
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

// fullChecker is the script's full_check_band. It fetches a run of leaders and
// trailers in one ranged request where it can.
type fullChecker struct {
	ctx                         context.Context
	st                          zarr.Store
	key                         string
	r                           *Report
	orderMajor, leader, trailer bool
}

func (c *fullChecker) band(name string, img *geotiff.Image, maskInterleaved bool) error {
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
	var last int64
	for y := range down {
		for x := range across {
			off, count, err := img.BlockInfo(c.ctx, x, y, 0)
			if err != nil {
				return err
			}
			if off > 0 {
				if c.orderMajor && off < last {
					c.r.Errors = append(c.r.Errors, fmt.Sprintf("%s: offset of block (%d, %d) is smaller than previous block", name, x, y))
				}
				if c.leader {
					b, ok, err := c.st.Get(c.ctx, c.key, zarr.ByteRange{Offset: off - 4, Length: 4})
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
					b, ok, err := c.st.Get(c.ctx, c.key, zarr.ByteRange{Offset: off + count - 4, Length: 8})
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
					if c.orderMajor && maskOff < last {
						c.r.Errors = append(c.r.Errors, fmt.Sprintf("Mask of %s: offset of block (%d, %d) is smaller than previous block", name, x, y))
					}
					off = maskOff
				}
			}
			last = off
		}
	}
	return nil
}
