package geotiff_test

import (
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"testing"

	geotiff "github.com/solomonsealed/geotiff-go"
	zarr "github.com/solomonsealed/zarr-go"
)

// rawStrips is a store with one classic TIFF in it: an uncompressed uint8 image whose
// strips follow the header. It makes the pixels up when they are read, so an image can
// be large, and it counts what is read.
type rawStrips struct {
	head          []byte
	width, height int

	mu       sync.Mutex
	requests int
	bytes    int64
}

func (s *rawStrips) pixel(col, row int) byte { return byte(col*7 + row*13 + row>>8) }

// newRawStrips lays the image out in strips of rowsPerStrip rows. Each byte count is
// short bytes less than the strip holds.
func newRawStrips(width, height, rowsPerStrip, short int) *rawStrips {
	le := binary.LittleEndian
	strips := (height + rowsPerStrip - 1) / rowsPerStrip
	arrays := 8 + 2 + 12*6 + 4 // the header and an IFD of six tags
	data := arrays + 8*strips
	var offsets, counts []byte
	for i := range strips {
		rows := min(rowsPerStrip, height-i*rowsPerStrip)
		offsets = le.AppendUint32(offsets, uint32(data+i*rowsPerStrip*width))
		counts = le.AppendUint32(counts, uint32(rows*width-short))
	}
	offsetsAt, countsAt := uint32(arrays), uint32(arrays+4*strips)
	if strips == 1 { // one value is in the tag itself
		offsetsAt, countsAt = le.Uint32(offsets), le.Uint32(counts)
	}
	head := classicIFD([][3]uint32{
		{256, 1, uint32(width)}, {257, 1, uint32(height)}, {258, 1, 8},
		{273, uint32(strips), offsetsAt}, {278, 1, uint32(rowsPerStrip)}, {279, uint32(strips), countsAt},
	}, nil, append(offsets, counts...))
	return &rawStrips{head: head, width: width, height: height}
}

func (s *rawStrips) Get(_ context.Context, _ string, r zarr.ByteRange) ([]byte, bool, error) {
	size := int64(len(s.head)) + int64(s.width)*int64(s.height)
	if r.Offset < 0 || r.Offset+r.Length > size {
		return nil, true, &zarr.RangeError{Range: r, Size: size}
	}
	out := make([]byte, r.Length)
	n := 0
	if r.Offset < int64(len(s.head)) {
		n = copy(out, s.head[r.Offset:])
	}
	at := int(r.Offset) + n - len(s.head)
	for i := range out[n:] {
		out[n+i] = s.pixel((at+i)%s.width, (at+i)/s.width)
	}
	s.mu.Lock()
	s.requests++
	s.bytes += r.Length
	s.mu.Unlock()
	return out, true, nil
}

// Many writers put an uncompressed image in one strip. A window of it takes the window's
// rows and not the strip, and the limit for a block counts what is read of it.
func TestUncompressedWindowReadsItsRows(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		width, height, rowsPerStrip int
		win                         geotiff.Window
	}{
		{8000, 8000, 8000, geotiff.Window{Col: 1000, Row: 3000, Width: 256, Height: 256}},      // one strip of 64 MB
		{8000, 8000, 1000, geotiff.Window{Col: 1000, Row: 2900, Width: 256, Height: 256}},      // two of eight strips
		{8000, 8000, 3, geotiff.Window{Col: 1000, Row: 3001, Width: 256, Height: 256}},         // 87 strips, the outer ones in part
		{40000, 40000, 40000, geotiff.Window{Col: 39744, Row: 39744, Width: 256, Height: 256}}, // one strip of 1.6 GB, past MaxBlockBytes
	} {
		st := newRawStrips(c.width, c.height, c.rowsPerStrip, 0)
		f, err := geotiff.Open(ctx, st, "a.tif", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.Main().BlockInfo(ctx, 0, 0, 0); err != nil { // reads the block arrays
			t.Fatal(err)
		}
		st.requests, st.bytes = 0, 0
		nd, err := f.Main().Read(ctx, c.win, nil)
		if err != nil {
			t.Errorf("%d x %d in strips of %d rows: %v", c.width, c.height, c.rowsPerStrip, err)
			continue
		}
		for i, v := range nd.Data {
			if want := st.pixel(c.win.Col+i%c.win.Width, c.win.Row+i/c.win.Width); v != want {
				t.Fatalf("%d x %d in strips of %d rows: pixel %d is %d, want %d", c.width, c.height, c.rowsPerStrip, i, v, want)
			}
		}
		if rows := int64(c.win.Height) * int64(c.width); st.requests != 1 || st.bytes != rows {
			t.Errorf("%d x %d in strips of %d rows: %d requests for %d bytes, want 1 for the %d of the window's rows", c.width, c.height, c.rowsPerStrip, st.requests, st.bytes, rows)
		}
	}
}

// The limit still holds for the rows that a window needs.
func TestUncompressedRowsPastTheLimit(t *testing.T) {
	ctx := context.Background()
	st := newRawStrips(1000, 5000, 5000, 0)
	f, err := geotiff.Open(ctx, st, "a.tif", &geotiff.Options{Limits: geotiff.Limits{MaxBlockBytes: 1e6}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Main().Read(ctx, geotiff.Window{Row: 7, Width: 1, Height: 1000}, nil); err != nil {
		t.Errorf("rows of 1 MB with a limit of 1 MB: %v", err)
	}
	st.requests = 0
	if _, err := f.Main().Read(ctx, geotiff.Window{Row: 7, Width: 1, Height: 1001}, nil); !errors.Is(err, geotiff.ErrLimit) {
		t.Errorf("rows past the limit: %v", err)
	}
	if st.requests != 0 {
		t.Errorf("%d requests for rows past the limit", st.requests)
	}
}

// An uncompressed block whose byte count is less than its rows take is corrupt, even if
// the window's rows are there.
func TestUncompressedBlockTooShort(t *testing.T) {
	ctx := context.Background()
	st := newRawStrips(1000, 5000, 1000, 1)
	f, err := geotiff.Open(ctx, st, "a.tif", nil)
	if err != nil {
		t.Fatal(err)
	}
	st.requests = 0
	if _, err := f.Main().Read(ctx, geotiff.Window{Row: 2000, Width: 10, Height: 10}, nil); !errors.Is(err, geotiff.ErrCorrupt) {
		t.Errorf("a strip one byte short: %v", err)
	}
	if st.requests != 0 {
		t.Errorf("%d requests for a strip one byte short", st.requests)
	}
}
