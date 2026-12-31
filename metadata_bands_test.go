package geotiff_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
)

// bandsTIFF is an int16 image of one pixel in n bands with the given GDAL_METADATA.
func bandsTIFF(t *testing.T, n int, metadata string) *geotiff.Image {
	t.Helper()
	md := "<GDALMetadata>" + metadata + "</GDALMetadata>\x00"
	le := binary.LittleEndian
	entries := [][4]uint32{ // tag, type, count, value
		{256, 4, 1, 1}, {257, 4, 1, 1}, {258, 3, 1, 16}, {259, 3, 1, 1}, {262, 3, 1, 1}, {273, 4, 1, 0},
		{277, 3, 1, uint32(n)}, {279, 4, 1, uint32(2 * n)}, {339, 3, 1, 2}, {42112, 2, uint32(len(md)), 0},
	}
	tail := uint32(8 + 2 + 12*len(entries) + 4)
	entries[9][3], entries[5][3] = tail, tail+uint32(len(md))
	b := le.AppendUint16(le.AppendUint32([]byte("II*\x00"), 8), uint16(len(entries)))
	for _, e := range entries {
		b = le.AppendUint16(le.AppendUint16(b, uint16(e[0])), uint16(e[1]))
		b = le.AppendUint32(le.AppendUint32(b, e[2]), e[3])
	}
	b = append(append(le.AppendUint32(b, 0), md...), make([]byte, 2*n)...)
	f, err := geotiff.Open(context.Background(), memStore(t, "a.tif", b), "a.tif", nil)
	if err != nil {
		t.Fatal(err)
	}
	return f.Main()
}

// Reading the metadata of every band takes time in proportion to the bands and the items.
// Going through all items for each band took 32 seconds for this file of 1 MB.
func TestManyBandsManyItems(t *testing.T) {
	img := bandsTIFF(t, 65535, strings.Repeat(`<Item name="a">b</Item>`, 40000))
	start := time.Now()
	s, err := cog.SpecFromImage(img)
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("SpecFromImage took %v", took)
	}
	if !maps.Equal(s.Metadata, map[string]string{"a": "b"}) {
		t.Errorf("metadata %v", s.Metadata)
	}
}

// The items of a band are those with its number, wherever they stand. Of several with the
// same role the first counts, and of several with the same name the last.
func TestBandItems(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 42112))
	for range 300 {
		bands := 1 + rng.IntN(6)
		var md strings.Builder
		for i := range rng.IntN(40) {
			fmt.Fprintf(&md, `<Item name="n%d"`, rng.IntN(4))
			if rng.IntN(4) > 0 {
				fmt.Fprintf(&md, ` sample="%d"`, rng.IntN(bands+2))
			}
			if rng.IntN(3) == 0 {
				fmt.Fprintf(&md, ` role="%s"`, []string{"scale", "Offset", "unittype", "description", "colorinterp", "other"}[rng.IntN(6)])
			}
			if rng.IntN(4) == 0 {
				md.WriteString(` domain="D"`)
			}
			fmt.Fprintf(&md, `>%d</Item>`, i)
		}
		img := bandsTIFF(t, bands, md.String())
		for _, band := range []int{-1, 0, 1, bands - 1, bands, math.MaxInt, math.MinInt} {
			roles, names := map[string]string{}, map[string]map[string]string{"": {}, "D": {}}
			for _, it := range img.MetadataItems() {
				if it.Sample != band {
					continue
				}
				role := strings.ToLower(it.Role)
				if _, ok := roles[role]; !ok {
					roles[role] = it.Value
				}
				if role == "" || role == "other" {
					names[it.Domain][it.Name] = it.Value
				}
			}
			if d, u, c := img.Description(band), img.Unit(band), img.ColorInterp(band); d != roles["description"] || u != roles["unittype"] || c != roles["colorinterp"] {
				t.Fatalf("band %d of %s: description %q, unit %q and colour %q, want %v", band, md.String(), d, u, c, roles)
			}
			scale, ok := img.Scale(band)
			if want, wantOK := roles["scale"]; ok != wantOK || ok && fmt.Sprint(scale) != want {
				t.Fatalf("band %d of %s: scale %v, %v, want %v", band, md.String(), scale, ok, want)
			}
			offset, ok := img.Offset(band)
			if want, wantOK := roles["offset"]; ok != wantOK || ok && fmt.Sprint(offset) != want {
				t.Fatalf("band %d of %s: offset %v, %v, want %v", band, md.String(), offset, ok, want)
			}
			for domain, want := range names {
				if got := img.BandMetadata(band, domain); !maps.Equal(got, want) {
					t.Fatalf("band %d of %s: metadata %v of domain %q, want %v", band, md.String(), got, domain, want)
				}
			}
		}
	}
}
