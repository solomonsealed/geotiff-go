package geotiff_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"testing"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
)

const ghostPrefix = "GDAL_STRUCTURAL_METADATA_SIZE="

// ghostSize returns the size the ghost area at 8 declares.
func ghostSize(t *testing.T, data []byte) int64 {
	t.Helper()
	if string(data[8:8+len(ghostPrefix)]) != ghostPrefix {
		t.Fatalf("no ghost area at 8: %q", data[8:8+len(ghostPrefix)])
	}
	n, err := strconv.ParseInt(string(data[8+len(ghostPrefix):8+len(ghostPrefix)+6]), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// A ghost area that declares a size of 0 is empty, as in GDAL's script. The
// check reads nothing after its first line, where it used to ask the store for
// the rest of the file: to a store, a length of 0 means to the end.
func TestValidateGhostSizeZero(t *testing.T) {
	ctx := context.Background()
	data, _ := testCOG(t)
	ghostSize(t, data)
	patched := slices.Clone(data)
	copy(patched[8+len(ghostPrefix):], "000000")

	for _, full := range []bool{false, true} {
		// Open's prefix is the longest read the check needs.
		st := &rangeLimitStore{Store: memStore(t, "f.tif", patched), limit: 16 << 10}
		r, err := cog.Validate(ctx, st, "f.tif", &cog.ValidateOptions{Full: full})
		st.check(t)
		if err != nil {
			t.Fatalf("full %v: %v", full, err)
		}
		// The area's first line ends at 51, and the IFD is expected next.
		want := fmt.Sprintf("The offset of the main IFD should be 52. It is %d instead", r.IFDOffsets[0])
		if !slices.Equal(r.Errors, []string{want}) {
			t.Errorf("full %v: errors %q, want %q", full, r.Errors, want)
		}
	}
}

// The ghost area is metadata, so it counts against Limits.MaxTagBytes.
func TestValidateGhostAreaLimit(t *testing.T) {
	ctx := context.Background()
	src := newMemSource(t, 16, 16, 1, "uint8")
	data := writeCOG(t, cog.Spec{Width: 16, Height: 16, Bands: 1, DataType: "uint8", BlockSize: 16, Compress: cog.None}, src)
	size := ghostSize(t, data)
	st := memStore(t, "f.tif", data)
	for _, tc := range []struct {
		limit int64
		err   error
	}{
		{size, nil},
		{size - 1, geotiff.ErrLimit},
	} {
		opts := &cog.ValidateOptions{Full: true, Open: &geotiff.Options{Limits: geotiff.Limits{MaxTagBytes: tc.limit}}}
		r, err := cog.Validate(ctx, st, "f.tif", opts)
		if !errors.Is(err, tc.err) {
			t.Errorf("a %d-byte ghost area with MaxTagBytes %d: %v, want %v", size, tc.limit, err, tc.err)
		}
		if err == nil && !r.Valid() {
			t.Errorf("MaxTagBytes %d: %+v", tc.limit, r)
		}
	}
}

// The full check merges the leaders and trailers that touch into one request,
// and no request is longer than Limits.MaxBlockArrayBytes, however many touch.
func TestValidatePrefetchWithinLimits(t *testing.T) {
	ctx := context.Background()
	src := maskedSource{newMemSource(t, 128, 128, 1, "uint8")}
	data := writeCOG(t, cog.Spec{Width: 128, Height: 128, Bands: 1, DataType: "uint8", BlockSize: 16,
		Compress: cog.None, Mask: true, Overviews: cog.Overviews{Mode: cog.OverviewsNone}}, src)
	f, err := geotiff.Open(ctx, memStore(t, "f.tif", data), "f.tif", nil)
	if err != nil {
		t.Fatal(err)
	}
	main, mask := f.Main(), f.Main().Mask()
	if mask == nil {
		t.Fatal("no mask")
	}
	first, _, err := main.BlockInfo(ctx, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Point the image's and the mask's blocks, in turn, at 4 bytes each with
	// nothing between a block's trailer and the next leader: 12 bytes a block,
	// all touching.
	put := func(img *geotiff.Image, id uint16, i int, v uint64) {
		tag, ok := img.Tag(id)
		if !ok || tag.Offset == 0 {
			t.Fatalf("tag %d is %+v", id, tag)
		}
		switch size := tag.Size() / int64(tag.Count); size {
		case 2:
			f.ByteOrder().PutUint16(data[tag.Offset+int64(i)*size:], uint16(v))
		case 4:
			f.ByteOrder().PutUint32(data[tag.Offset+int64(i)*size:], uint32(v))
		case 8:
			f.ByteOrder().PutUint64(data[tag.Offset+int64(i)*size:], v)
		}
	}
	across, down := main.Blocks()
	blocks := across * down
	for i := range blocks {
		for j, img := range []*geotiff.Image{main, mask} {
			put(img, 324, i, uint64(first+int64(12*(2*i+j))))
			put(img, 325, i, 4)
		}
	}
	limit := int64(16 * blocks)
	if run := int64(12 * 2 * blocks); run <= limit {
		t.Fatalf("a %d-byte run is within the limit, %d", run, limit)
	}

	st := &rangeLimitStore{Store: memStore(t, "f.tif", data), limit: limit}
	opts := &cog.ValidateOptions{Full: true, Open: &geotiff.Options{PrefixSize: int(limit), Limits: geotiff.Limits{MaxBlockArrayBytes: limit}}}
	if _, err := cog.Validate(ctx, st, "f.tif", opts); err != nil {
		t.Fatal(err)
	}
	st.check(t)
}
