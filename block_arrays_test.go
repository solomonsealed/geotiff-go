package geotiff_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"strings"
	"testing"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
)

// The first read of an image fetches its tile offsets and byte counts with one request if
// they lie side by side, as they do in a COG. In a large file Open has neither.
func TestBlockArraysTogether(t *testing.T) {
	src := newMemSource(t, 1024, 1024, 1, "uint16")
	data := writeCOG(t, cog.Spec{Width: 1024, Height: 1024, Bands: 1, DataType: "uint16", BlockSize: 16, Compress: cog.None, Overviews: cog.Overviews{Resampling: cog.Nearest}}, src)
	// move returns the file with the byte counts of the main image elsewhere.
	move := func(to int, data []byte) []byte {
		f, err := geotiff.Open(context.Background(), memStore(t, "a.tif", data), "a.tif", nil)
		if err != nil {
			t.Fatal(err)
		}
		counts, _ := f.Main().Tag(geotiff.TagTileByteCounts)
		le := binary.LittleEndian
		entry := le.AppendUint32(le.AppendUint32(le.AppendUint16(le.AppendUint16(nil, counts.ID), counts.Type), uint32(counts.Count)), uint32(counts.Offset))
		at := bytes.Index(data, entry)
		if at < 0 {
			t.Fatal("the entry of the byte counts is not there")
		}
		out := append(bytes.Clone(data), data[counts.Offset:counts.Offset+counts.Size()]...)
		le.PutUint32(out[at+8:], uint32(to))
		return out
	}
	for _, c := range []struct {
		name     string
		data     []byte
		requests int // for the arrays and a tile
		err      string
	}{
		{"side by side", data, 2, ""},
		{"apart", move(len(data), data), 3, ""},
		{"past the end", move(1<<30, data), 3, "tag 325 of IFD"},
	} {
		st := &countingStore{Store: memStore(t, "a.tif", c.data)}
		f, err := geotiff.Open(context.Background(), st, "a.tif", nil)
		if err != nil {
			t.Fatal(err)
		}
		for level, img := range []*geotiff.Image{f.Main(), f.Main().Overviews()[0]} {
			st.reset()
			nd, err := img.Read(context.Background(), geotiff.Window{Col: 32, Row: 48, Width: 16, Height: 16}, nil)
			want := c.requests
			if level > 0 {
				want = 2 // its arrays are where they were
			} else if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Errorf("%s: %v, want an error with %q", c.name, err, c.err)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if st.count() != want {
				t.Errorf("%s, level %d: %d requests, want %d: %v", c.name, level, st.count(), want, st.requests)
			}
			if got, want := nd.Data[:2], src.data[2*(1024*(48<<level)+32<<level):][:2]; level == 0 && !bytes.Equal(got, want) {
				t.Errorf("%s: the first pixel is %x, want %x", c.name, got, want)
			}
		}
	}
}
