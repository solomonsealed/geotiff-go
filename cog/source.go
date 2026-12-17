package cog

import (
	"context"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/codec"
	zarr "github.com/solomonsealed/zarr-go"
)

// ImageSource is a Source that reads an image of an open file, with its overviews
// and its mask. It implements BandSource and MaskSource. A file with no mask makes
// ReadMask an error, and Spec.Mask should stay false.
type ImageSource struct {
	img    *geotiff.Image
	levels []*geotiff.Image
}

// NewImageSource returns a Source for an image and the overviews it holds.
func NewImageSource(img *geotiff.Image) *ImageSource {
	s := &ImageSource{img: img, levels: []*geotiff.Image{img}}
	s.levels = append(s.levels, img.Overviews()...)
	return s
}

// Levels implements Source.
func (s *ImageSource) Levels() []Size {
	if len(s.levels) == 1 {
		return nil
	}
	out := make([]Size, 0, len(s.levels)-1)
	for _, ov := range s.levels[1:] {
		out = append(out, Size{ov.Width(), ov.Height()})
	}
	return out
}

// Read implements Source.
func (s *ImageSource) Read(ctx context.Context, level int, w geotiff.Window) (*zarr.NDArray, error) {
	if level < 0 || level >= len(s.levels) {
		return nil, fmt.Errorf("cog: no level %d", level)
	}
	return s.levels[level].Read(ctx, w, nil)
}

// ReadBand implements BandSource.
func (s *ImageSource) ReadBand(ctx context.Context, level, band int, w geotiff.Window) (*zarr.NDArray, error) {
	if level < 0 || level >= len(s.levels) {
		return nil, fmt.Errorf("cog: no level %d", level)
	}
	return s.levels[level].Read(ctx, w, &geotiff.ReadOptions{Bands: []int{band}})
}

// ReadMask implements MaskSource.
func (s *ImageSource) ReadMask(ctx context.Context, level int, w geotiff.Window) (*zarr.NDArray, error) {
	if level < 0 || level >= len(s.levels) {
		return nil, fmt.Errorf("cog: no level %d", level)
	}
	m := s.levels[level].Mask()
	if m == nil {
		return nil, fmt.Errorf("cog: level %d has no mask", level)
	}
	return m.Read(ctx, w, nil)
}

// SpecFromImage returns a Spec that writes an image as GDAL's COG driver writes a
// file like it with default options: its size, type, CRS, transform, nodata,
// metadata and mask, and LZW compression. The caller can change anything before
// writing.
func SpecFromImage(img *geotiff.Image) (Spec, error) {
	if img.DataType() == "" || img.DataType() == "bool" {
		return Spec{}, fmt.Errorf("%w: %d-bit samples of format %d", geotiff.ErrUnsupported, img.BitsPerSample(), img.SampleFormat())
	}
	if img.Photometric() == geotiff.PhotometricPalette {
		return Spec{}, fmt.Errorf("%w: a palette, whose ColorMap would not be written", geotiff.ErrUnsupported)
	}
	s := Spec{
		Width:       img.Width(),
		Height:      img.Height(),
		Bands:       img.Bands(),
		DataType:    img.DataType(),
		Photometric: img.Photometric(),
		Mask:        img.Mask() != nil,
	}
	if s.Photometric == geotiff.PhotometricMinIsWhite {
		s.ForcePhotometric = true
	}
	if t, ok := img.Tag(geotiff.TagExtraSamples); ok {
		for _, v := range t.Uints() {
			s.ExtraSamples = append(s.ExtraSamples, uint16(v))
		}
	}
	if text, ok := img.NoDataText(); ok {
		nd, err := noDataFromText(text, img.DataType())
		if err != nil {
			return Spec{}, err
		}
		s.NoData = nd
	}
	if gt, ok := img.Transform(); ok {
		s.Transform = gt
	}
	s.PixelIsPoint = img.PixelIsPoint()
	if dir := img.GeoKeys(); dir != nil {
		s.GeoKeys = dir
		if dir.Minor == 1 {
			s.GeoTIFFVersion = "1.1"
		}
	}
	md := img.Metadata("")
	delete(md, "AREA_OR_POINT")
	for k := range md {
		if s.Metadata == nil {
			s.Metadata = map[string]string{}
		}
		s.Metadata[k] = md[k]
	}
	for _, it := range img.MetadataItems() {
		if it.Sample != -1 || it.Domain == "" || strings.EqualFold(it.Domain, "IMAGE_STRUCTURE") {
			continue
		}
		if s.MetadataDomains == nil {
			s.MetadataDomains = map[string]map[string]string{}
		}
		if s.MetadataDomains[it.Domain] == nil {
			s.MetadataDomains[it.Domain] = map[string]string{}
		}
		s.MetadataDomains[it.Domain][it.Name] = it.Value
	}
	bands := make([]BandInfo, img.Bands())
	hasInfo := false
	for b := range bands {
		bi := BandInfo{Description: img.Description(b), Unit: img.Unit(b), ColorInterp: img.ColorInterp(b)}
		if v, ok := img.Scale(b); ok {
			bi.Scale = &v
		}
		if v, ok := img.Offset(b); ok {
			bi.Offset = &v
		}
		if m := img.BandMetadata(b, ""); len(m) > 0 {
			bi.Metadata = m
		}
		if bi.Description != "" || bi.Unit != "" || bi.ColorInterp != "" || bi.Scale != nil || bi.Offset != nil || bi.Metadata != nil {
			hasInfo = true
		}
		bands[b] = bi
	}
	if hasInfo {
		s.BandInfo = bands
	}
	return s, nil
}

// noDataFromText turns the GDAL_NODATA tag's text into the Spec's form, keeping
// 64-bit integers exact.
func noDataFromText(text, dt string) (any, error) {
	text = strings.TrimSpace(text)
	switch dt {
	case "int64":
		if v, err := strconv.ParseInt(text, 10, 64); err == nil {
			return v, nil
		}
	case "uint64":
		if v, err := strconv.ParseUint(text, 10, 64); err == nil {
			return v, nil
		}
	}
	if strings.EqualFold(text, "nan") {
		return math.NaN(), nil
	}
	v, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return nil, fmt.Errorf("cog: nodata %q: %w", text, err)
	}
	return v, nil
}

// CompressionOf returns the Compression for a file's Compression tag, and false for
// one a COG can't be written with.
func CompressionOf(tag int) (Compression, bool) {
	switch tag {
	case codec.None:
		return None, true
	case codec.LZW:
		return LZW, true
	case codec.Deflate, codec.DeflateOld:
		return Deflate, true
	case codec.PackBits:
		return PackBits, true
	case codec.ZSTD:
		return ZSTD, true
	case codec.LZMA:
		return LZMA, true
	}
	return "", false
}

// FileOutput is an Output on an open file.
type FileOutput struct {
	f   *os.File
	pos int64
}

// NewFileOutput returns an Output that writes to f from offset 0, wherever its
// current position is.
func NewFileOutput(f *os.File) *FileOutput { return &FileOutput{f: f} }

// Write implements Output.
func (o *FileOutput) Write(b []byte) (int, error) {
	n, err := o.f.WriteAt(b, o.pos)
	o.pos += int64(n)
	return n, err
}

// PatchStart implements Output.
func (o *FileOutput) PatchStart(offset int, b []byte) error {
	if int64(offset)+int64(len(b)) > o.pos {
		return fmt.Errorf("cog: patching past the end of the file")
	}
	_, err := o.f.WriteAt(b, int64(offset))
	return err
}

// Buffer is an Output in memory, for small files and tests.
type Buffer struct {
	data []byte
}

// Write implements Output.
func (b *Buffer) Write(p []byte) (int, error) {
	b.data = append(b.data, p...)
	return len(p), nil
}

// PatchStart implements Output.
func (b *Buffer) PatchStart(offset int, p []byte) error {
	if offset+len(p) > len(b.data) {
		return fmt.Errorf("cog: patching past the end of the buffer")
	}
	copy(b.data[offset:], p)
	return nil
}

// Bytes returns the file.
func (b *Buffer) Bytes() []byte { return b.data }

// Reset empties the buffer.
func (b *Buffer) Reset() { b.data = b.data[:0] }
