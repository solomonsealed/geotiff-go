package cog

import (
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/codec"
	"github.com/solomonsealed/geotiff-go/cog/overview"
	"github.com/solomonsealed/geotiff-go/geokeys"
	zarr "github.com/solomonsealed/zarr-go"
)

// tagValue is a tag whose bytes are known when the layout is planned.
type tagValue struct {
	id    uint16
	typ   uint16
	count uint64
	data  []byte // little-endian
	off   int64  // where an out-of-line value goes
}

// tiffImage is one IFD of the planned file.
type tiffImage struct {
	level  int // 0 is full resolution
	isMask bool

	width, height int
	tileW, tileH  int
	across, down  int
	bands         int // samples per pixel
	bits          int
	planar        bool
	compression   int
	predictor     int
	sampleFormat  int
	rowBytes      int // of one row of a tile
	tileBytes     int

	subfile     uint32
	tags        []*tagValue // sorted by tag
	valueOrder  []*tagValue // the order libtiff stores out-of-line values in
	offsets     []uint64
	counts      []uint64
	countsType  uint16
	offsetsType uint16
	offsetsOff  int64
	countsOff   int64
	ifdOff      int64
	ifdSize     int64
}

func (img *tiffImage) blockCount() int {
	n := img.across * img.down
	if img.planar {
		n *= img.bands
	}
	return n
}

// level is one level of the file: its imagery and, if any, its mask.
type planLevel struct {
	image *tiffImage
	mask  *tiffImage
}

// plan is a file's layout: every IFD, and where everything before the tile data goes.
type plan struct {
	spec   *Spec
	dt     zarr.DataType
	big    bool
	ghost  []byte
	levels []planLevel // [0] is full resolution, then largest to smallest
	ifds   []*tiffImage
	size   int64 // the header region's size
}

const (
	tiffTypeASCII    = 2
	tiffTypeShort    = 3
	tiffTypeLong     = 4
	tiffTypeRational = 5
	tiffTypeDouble   = 12
	tiffTypeLong8    = 16
)

func shorts(v ...uint16) []byte {
	out := make([]byte, 2*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint16(out[2*i:], x)
	}
	return out
}

func longs(v ...uint32) []byte {
	out := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(out[4*i:], x)
	}
	return out
}

func doubles(v ...float64) []byte {
	out := make([]byte, 8*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint64(out[8*i:], math.Float64bits(x))
	}
	return out
}

func ascii(s string) []byte { return append([]byte(s), 0) }

// shortOrLong is libtiff's TIFFWriteDirectoryTagShortLong.
func shortOrLong(id uint16, v int) *tagValue {
	if v <= math.MaxUint16 {
		return &tagValue{id: id, typ: tiffTypeShort, count: 1, data: shorts(uint16(v))}
	}
	return &tagValue{id: id, typ: tiffTypeLong, count: 1, data: longs(uint32(v))}
}

func shortTag(id uint16, v ...uint16) *tagValue {
	return &tagValue{id: id, typ: tiffTypeShort, count: uint64(len(v)), data: shorts(v...)}
}

func doubleTag(id uint16, v ...float64) *tagValue {
	return &tagValue{id: id, typ: tiffTypeDouble, count: uint64(len(v)), data: doubles(v...)}
}

func asciiTag(id uint16, s string) *tagValue {
	d := ascii(s)
	return &tagValue{id: id, typ: tiffTypeASCII, count: uint64(len(d)), data: d}
}

func rationalTag(id uint16, v float64) *tagValue {
	n, d := doubleToRational(v)
	return &tagValue{id: id, typ: tiffTypeRational, count: 1, data: longs(n, d)}
}

// doubleToRational finds a close fraction, by the Euclidean algorithm as libtiff
// does in DoubleToRational. Integers and the simple fractions resolution tags hold
// come out the same.
func doubleToRational(v float64) (uint32, uint32) {
	if !(v >= 0) {
		return 0, 0
	}
	if v > math.MaxUint32 {
		return math.MaxUint32, 0
	}
	if v == float64(uint32(v)) {
		return uint32(v), 1
	}
	if v < 1.0/float64(math.MaxUint32) {
		return 0, math.MaxUint32
	}
	best := func(nMax uint64) (uint64, uint64) {
		bigDenom := uint64(1)
		value := v
		fMax := float64(nMax)
		for value != math.Floor(value) && value < fMax && bigDenom < nMax {
			bigDenom <<= 1
			value *= 2
		}
		bigNum := uint64(value)
		num := [3]uint64{0, 1, 0}
		den := [3]uint64{1, 0, 0}
		const maxDenom = math.MaxUint32
		for i := 0; i < 64; i++ {
			if bigDenom == 0 {
				break
			}
			val := bigNum / bigDenom
			bigNum, bigDenom = bigDenom, bigNum%bigDenom
			aux := val
			if den[1]*val+den[0] >= maxDenom {
				aux = (maxDenom - den[0]) / den[1]
				if aux*2 >= val || den[1] >= maxDenom {
					i = 65
				} else {
					break
				}
			}
			num[2] = aux*num[1] + num[0]
			num[0], num[1] = num[1], num[2]
			den[2] = aux*den[1] + den[0]
			den[0], den[1] = den[1], den[2]
		}
		for num[1] > maxDenom || den[1] > maxDenom {
			num[1] /= 2
			den[1] /= 2
		}
		return num[1], den[1]
	}
	n1, d1 := best((math.MaxInt64 - 1) / 2)
	n2, d2 := best((math.MaxInt32 - 1) / 2)
	diff := func(n, d uint64) float64 { return math.Abs(v - float64(n)/float64(d)) }
	if diff(n2, d2) < diff(n1, d1) {
		return uint32(n2), uint32(d2)
	}
	return uint32(n1), uint32(d1)
}

// overviewBlockSize is GTIFFGetOverviewBlockSize: overviews take the image's tile
// size if it is a power of two from 64 to 4096, and otherwise 128.
func overviewBlockSize(block int) int {
	if block < 64 || block > 4096 || block&(block-1) != 0 {
		return 128
	}
	return block
}

// writeAsType is libtiff's _WriteAsType: whether a tile's size, whatever its
// compression does, always fits below a threshold.
func writeAsType(compression int, size, threshold int64) bool {
	switch compression {
	case codec.None:
		return size > threshold
	case codec.LZW, codec.Deflate, codec.DeflateOld, codec.LZMA, codec.ZSTD:
		// Assumes the worst case is 10 times the uncompressed size.
		return size >= threshold/10
	}
	return true
}

// byteCountsType is the type libtiff gives a byte count array.
func byteCountsType(big bool, compression, count int, tileBytes int64) uint16 {
	if big && (count <= 1 || writeAsType(compression, tileBytes, math.MaxUint32)) {
		return tiffTypeLong8
	}
	if count <= 1 || writeAsType(compression, tileBytes, math.MaxUint16) {
		return tiffTypeLong
	}
	return tiffTypeShort
}

// normalize checks a Spec and fills in its defaults.
func (s *Spec) normalize() error {
	if s.Width <= 0 || s.Height <= 0 || s.Width > math.MaxInt32 || s.Height > math.MaxInt32 {
		return specError("a size of %d x %d", s.Width, s.Height)
	}
	if s.Bands <= 0 || s.Bands > math.MaxUint16 {
		return specError("%d bands", s.Bands)
	}
	switch s.DataType {
	case "int8", "int16", "int32", "int64", "uint8", "uint16", "uint32", "uint64", "float32", "float64":
	default:
		return specError("data type %q", s.DataType)
	}
	if s.BlockSize == 0 {
		s.BlockSize = 512
	}
	if s.BlockSize < 16 || s.BlockSize%16 != 0 {
		return specError("BlockSize %d is not a multiple of 16", s.BlockSize)
	}
	if _, err := s.Compress.tag(); err != nil {
		return err
	}
	switch s.Interleave {
	case "", Pixel, Band:
	default:
		return specError("interleave %q", string(s.Interleave))
	}
	if s.Interleave == Band && s.Mask {
		return specError("a mask with band interleave")
	}
	switch s.Overviews.Mode {
	case "", OverviewsAuto, OverviewsIgnoreExisting, OverviewsForceExisting, OverviewsNone:
	default:
		return specError("overview mode %q", string(s.Overviews.Mode))
	}
	switch s.GeoTIFFVersion {
	case "", "1.0", "1.1":
	default:
		return specError("GeoTIFF version %q", s.GeoTIFFVersion)
	}
	if s.Photometric == geotiff.PhotometricPalette {
		return specError("a palette: no ColorMap is written")
	}
	if len(s.BandInfo) != 0 && len(s.BandInfo) != s.Bands {
		return specError("%d BandInfo entries for %d bands", len(s.BandInfo), s.Bands)
	}
	if _, err := s.predictorTag(); err != nil {
		return err
	}
	if _, err := noDataText(s.NoData); err != nil {
		return err
	}
	if s.Concurrency < 0 || s.ReadTiles < 0 {
		return specError("negative Concurrency or ReadTiles")
	}
	return nil
}

// predictorTag returns the Predictor tag's value.
func (s *Spec) predictorTag() (int, error) {
	float := strings.HasPrefix(s.DataType, "float")
	var p int
	switch s.Predictor {
	case "", NoPredictor:
		return codec.PredictorNone, nil
	case Horizontal:
		p = codec.PredictorHorizontal
	case FloatingPoint:
		if !float {
			return 0, specError("the floating point predictor with %s", s.DataType)
		}
		p = codec.PredictorFloatingPoint
	case AutoPredictor:
		p = codec.PredictorHorizontal
		if float {
			p = codec.PredictorFloatingPoint
		}
	default:
		return 0, specError("predictor %q", string(s.Predictor))
	}
	switch comp, _ := s.Compress.tag(); comp {
	case codec.LZW, codec.Deflate, codec.ZSTD:
	default:
		// libtiff would write the tag and not use it, and GDAL doesn't set it.
		return 0, specError("a predictor with %s compression: only LZW, DEFLATE and ZSTD have one", s.Compress)
	}
	return p, nil
}

func sampleFormat(dt string) int {
	switch dt[0] {
	case 'i':
		return 2
	case 'f':
		return 3
	}
	return 1
}

// bitsOf returns the bits per sample of a data type.
func bitsOf(dt zarr.DataType) int { return dt.Size * 8 }

// newPlan lays out a file. levels are the overview sizes, largest first.
func newPlan(s *Spec, levels []Size) (*plan, error) {
	dt, err := zarr.ParseDataType(s.DataType)
	if err != nil {
		return nil, err
	}
	p := &plan{spec: s, dt: dt}
	for i, l := range levels {
		prevW, prevH := s.Width, s.Height
		if i > 0 {
			prevW, prevH = levels[i-1].Width, levels[i-1].Height
		}
		if l.Width <= 0 || l.Height <= 0 || l.Width > prevW || l.Height > prevH || (l.Width == prevW && l.Height == prevH) {
			return nil, specError("overview level %d of %d x %d follows %d x %d", i+1, l.Width, l.Height, prevW, prevH)
		}
	}
	// The worst case of a classic file decides BigTIFF, because emit can't go past 4 GiB.
	switch s.BigTIFF {
	case Yes:
		p.big = true
	case No:
		p.big = false
	default:
		p.big = false
		if err := p.layout(levels); err != nil {
			return nil, err
		}
		if p.worstCase() > math.MaxUint32 {
			p.big = true
		}
	}
	if err := p.layout(levels); err != nil {
		return nil, err
	}
	return p, nil
}

// worstCase is the file's size with every tile as large as its codec can make it.
func (p *plan) worstCase() int64 {
	total := p.size
	for _, img := range p.ifds {
		total += int64(img.blockCount()) * (maxEncoded(img.compression, int64(img.tileBytes), int64(img.tileH)) + 8)
	}
	return total
}

// maxEncoded returns a size that a tile of n bytes never passes when it is encoded.
// Tiles that don't compress grow, and by far the most under LZW, the default.
func maxEncoded(compression int, n, rows int64) int64 {
	switch compression {
	case codec.None:
		return n
	case codec.LZW:
		// A table takes 3836 codes before it is cleared. They have 9 to 12 bits, 11.27
		// on average, and each may stand for a single byte.
		return n + n*41/100 + 16
	case codec.PackBits:
		// Five bytes like abbcc take six, and each row is encoded on its own.
		return n + n/5 + rows
	}
	// Deflate, ZSTD and LZMA store what they can't compress, with a few bytes for each
	// piece and up to 60 for the whole.
	return n + n/256 + 128
}

func (p *plan) layout(levels []Size) error {
	s := p.spec
	p.ifds, p.levels = nil, nil
	mainTags, err := p.mainTags()
	if err != nil {
		return err
	}

	block := s.BlockSize
	ovBlock := overviewBlockSize(block)
	main := p.newImage(0, s.Width, s.Height, block, false)
	p.finishTags(main, mainTags)
	first := planLevel{image: main}
	p.ifds = append(p.ifds, main)
	if s.Mask {
		first.mask = p.newImage(0, s.Width, s.Height, block, true)
		p.finishTags(first.mask, nil)
		p.ifds = append(p.ifds, first.mask)
	}
	p.levels = append(p.levels, first)

	noData, _ := noDataText(s.NoData)
	for i, l := range levels {
		ov := p.newImage(i+1, l.Width, l.Height, ovBlock, false)
		var extra []*tagValue
		// GDAL carries nodata to overviews as a double, and so not for 64-bit
		// integers, whose exact value it keeps apart.
		if s.NoData != nil && s.DataType != "int64" && s.DataType != "uint64" {
			extra = append(extra, asciiTag(geotiff.TagGDALNoData, noData))
		}
		p.finishTags(ov, extra)
		p.levels = append(p.levels, planLevel{image: ov})
		p.ifds = append(p.ifds, ov)
	}
	if s.Mask {
		for i, l := range levels {
			m := p.newImage(i+1, l.Width, l.Height, ovBlock, true)
			p.finishTags(m, nil)
			p.levels[i+1].mask = m
			p.ifds = append(p.ifds, m)
		}
	}
	p.buildGhost()
	p.place()
	return nil
}

// newImage plans one IFD with the tags every image has.
func (p *plan) newImage(level, width, height, block int, isMask bool) *tiffImage {
	s := p.spec
	img := &tiffImage{
		level: level, isMask: isMask,
		width: width, height: height,
		tileW: block, tileH: block,
		across: (width-1)/block + 1, down: (height-1)/block + 1,
	}
	if isMask {
		img.bands = 1
		img.bits = 1
		img.compression = codec.Deflate
		img.predictor = codec.PredictorNone
		img.sampleFormat = 1
		img.rowBytes = (block + 7) / 8
		img.tileBytes = img.rowBytes * block
		img.subfile = 4
		if level > 0 {
			img.subfile = 5
		}
		return img
	}
	img.bands = s.Bands
	img.bits = bitsOf(p.dt)
	img.planar = s.Interleave == Band && s.Bands > 1
	img.compression, _ = s.Compress.tag()
	img.predictor, _ = s.predictorTag()
	img.sampleFormat = sampleFormat(s.DataType)
	samples := s.Bands
	if img.planar {
		samples = 1
	}
	img.rowBytes = block * samples * p.dt.Size
	img.tileBytes = img.rowBytes * block
	if level > 0 {
		img.subfile = 1
	}
	return img
}

// finishTags assembles an IFD's tags. extra holds the custom tags in the order GDAL
// sets them, which is the order their values are stored in.
func (p *plan) finishTags(img *tiffImage, extra []*tagValue) {
	bits := make([]uint16, img.bands)
	formats := make([]uint16, img.bands)
	for i := range bits {
		bits[i] = uint16(img.bits)
		formats[i] = uint16(img.sampleFormat)
	}
	planarValue := uint16(1)
	if img.planar {
		planarValue = 2
	}
	photometric := uint16(p.photometric())
	var extras []uint16
	if img.isMask {
		photometric = geotiff.PhotometricMask
	} else {
		extras = p.extraSamples()
	}

	blocks := img.blockCount()
	img.offsets = make([]uint64, blocks)
	img.counts = make([]uint64, blocks)
	img.offsetsType = tiffTypeLong
	if p.big {
		img.offsetsType = tiffTypeLong8
	}
	img.countsType = byteCountsType(p.big, img.compression, blocks, int64(img.tileBytes))

	// Values libtiff stores before any custom tag, in the order it stores them.
	var res []*tagValue
	for _, t := range extra {
		if t.typ == tiffTypeRational {
			res = append(res, t)
		}
	}
	bitsTag := shortTag(geotiff.TagBitsPerSample, bits...)
	formatTag := shortTag(geotiff.TagSampleFormat, formats...)
	img.valueOrder = append(img.valueOrder, res...)
	img.valueOrder = append(img.valueOrder, bitsTag)
	var extraTag *tagValue
	if len(extras) > 0 {
		extraTag = shortTag(geotiff.TagExtraSamples, extras...)
		img.valueOrder = append(img.valueOrder, extraTag)
	}
	img.valueOrder = append(img.valueOrder, formatTag)
	for _, t := range extra {
		if t.typ != tiffTypeRational {
			img.valueOrder = append(img.valueOrder, t)
		}
	}

	tags := []*tagValue{
		shortOrLong(geotiff.TagImageWidth, img.width),
		shortOrLong(geotiff.TagImageLength, img.height),
		bitsTag,
		shortTag(geotiff.TagCompression, uint16(img.compression)),
		shortTag(geotiff.TagPhotometric, photometric),
		shortTag(geotiff.TagSamplesPerPixel, uint16(img.bands)),
		shortTag(geotiff.TagPlanarConfig, planarValue),
		shortOrLong(geotiff.TagTileWidth, img.tileW),
		shortOrLong(geotiff.TagTileLength, img.tileH),
		formatTag,
	}
	if img.subfile != 0 {
		tags = append(tags, &tagValue{id: geotiff.TagNewSubfileType, typ: tiffTypeLong, count: 1, data: longs(img.subfile)})
	}
	if extraTag != nil {
		tags = append(tags, extraTag)
	}
	switch img.compression {
	case codec.LZW, codec.Deflate, codec.ZSTD:
		tags = append(tags, shortTag(geotiff.TagPredictor, uint16(img.predictor)))
	}
	tags = append(tags, extra...)
	// The block arrays are in the sorted list too, but hold no value yet.
	tags = append(tags,
		&tagValue{id: geotiff.TagTileOffsets, typ: img.offsetsType, count: uint64(blocks)},
		&tagValue{id: geotiff.TagTileByteCounts, typ: img.countsType, count: uint64(blocks)},
	)
	sort.SliceStable(tags, func(i, j int) bool { return tags[i].id < tags[j].id })
	img.tags = tags
}

// photometric returns the Photometric tag's value.
func (p *plan) photometric() int {
	s := p.spec
	if s.ForcePhotometric || s.Photometric > 0 {
		return s.Photometric
	}
	if s.DataType == "uint8" && (s.Bands == 3 || s.Bands == 4) {
		return geotiff.PhotometricRGB
	}
	return geotiff.PhotometricMinIsBlack
}

// extraSamples returns the ExtraSamples tag's values: the bands past the colour
// samples, of which the fourth of RGB is an alpha.
func (p *plan) extraSamples() []uint16 {
	s := p.spec
	if s.ExtraSamples != nil {
		return s.ExtraSamples
	}
	colours := 1
	if p.photometric() == geotiff.PhotometricRGB {
		colours = 3
	}
	if s.Bands <= colours {
		return nil
	}
	out := make([]uint16, s.Bands-colours)
	if colours == 3 && s.Bands == 4 {
		out[0] = 2 // unassociated alpha
	}
	return out
}

// baselineTags maps metadata items to baseline tags, as WriteMDMetadata does.
var baselineTextTags = map[string]uint16{
	"TIFFTAG_DOCUMENTNAME":     269,
	"TIFFTAG_IMAGEDESCRIPTION": 270,
	"TIFFTAG_SOFTWARE":         305,
	"TIFFTAG_DATETIME":         306,
	"TIFFTAG_ARTIST":           315,
	"TIFFTAG_HOSTCOMPUTER":     316,
	"TIFFTAG_COPYRIGHT":        33432,
}

// mainTags assembles the custom tags of the full-resolution IFD, in the order GDAL
// sets them: its text tags and metadata, nodata, then georeferencing.
func (p *plan) mainTags() ([]*tagValue, error) {
	s := p.spec
	var out []*tagValue

	items := sortedKeys(s.Metadata)
	for _, k := range items {
		up := strings.ToUpper(k)
		if id, ok := baselineTextTags[up]; ok {
			out = append(out, asciiTag(id, s.Metadata[k]))
		}
	}
	for _, r := range []struct {
		name string
		id   uint16
	}{{"TIFFTAG_XRESOLUTION", 282}, {"TIFFTAG_YRESOLUTION", 283}} {
		for _, k := range items {
			if strings.EqualFold(k, r.name) {
				v, err := strconv.ParseFloat(strings.TrimSpace(s.Metadata[k]), 64)
				if err != nil {
					return nil, specError("metadata %s: %v", k, err)
				}
				out = append(out, rationalTag(r.id, v))
			}
		}
	}
	for _, k := range items {
		if strings.EqualFold(k, "TIFFTAG_RESOLUTIONUNIT") {
			// atoi, as in GDAL: GDAL reports this item as "2 (pixels/inch)".
			text := strings.TrimSpace(s.Metadata[k])
			if i := strings.IndexFunc(text, func(r rune) bool { return r < '0' || r > '9' }); i >= 0 {
				text = text[:i]
			}
			v, _ := strconv.Atoi(text)
			if v == 0 {
				v = 1
			}
			out = append(out, shortTag(296, uint16(v)))
		}
	}

	dir, err := p.geoKeys()
	if err != nil {
		return nil, err
	}
	inZ := p.scaleInZ(dir)
	if md := p.gdalMetadata(inZ); md != "" {
		out = append(out, asciiTag(geotiff.TagGDALMetadata, md))
	}
	if s.NoData != nil {
		text, err := noDataText(s.NoData)
		if err != nil {
			return nil, err
		}
		out = append(out, asciiTag(geotiff.TagGDALNoData, text))
	}

	gt := s.Transform
	if gt != ([6]float64{}) && gt != ([6]float64{0, 1, 0, 0, 0, 1}) {
		if northUp(gt) {
			scale, offset := 0.0, 0.0
			if inZ {
				scale, offset = s.scaleOffset(0)
			}
			tie := []float64{0, 0, 0, gt[0], gt[3], offset}
			if s.PixelIsPoint {
				tie[3] += float64(gt[1]*0.5) + float64(gt[2]*0.5)
				tie[4] += float64(gt[4]*0.5) + float64(gt[5]*0.5)
			}
			out = append(out, doubleTag(geotiff.TagModelPixelScale, gt[1], math.Abs(gt[5]), scale))
			out = append(out, doubleTag(geotiff.TagModelTiepoint, tie...))
		} else {
			m := make([]float64, 16)
			m[0], m[1], m[3] = gt[1], gt[2], gt[0]
			m[4], m[5], m[7] = gt[4], gt[5], gt[3]
			m[15] = 1
			if s.PixelIsPoint {
				m[3] += float64(gt[1]*0.5) + float64(gt[2]*0.5)
				m[7] += float64(gt[4]*0.5) + float64(gt[5]*0.5)
			}
			out = append(out, doubleTag(geotiff.TagModelTransformation, m...))
		}
	}

	if dir != nil {
		d, dbl, asc := dir.Encode()
		out = append(out, &tagValue{id: geotiff.TagGeoKeyDirectory, typ: tiffTypeShort, count: uint64(len(d)), data: shorts(d...)})
		if len(dbl) > 0 {
			out = append(out, doubleTag(geotiff.TagGeoDoubleParams, dbl...))
		}
		if asc != "" {
			out = append(out, asciiTag(geotiff.TagGeoAsciiParams, asc))
		}
	}
	return out, nil
}

// northUp reports whether a transform goes into ModelPixelScale and ModelTiepoint,
// and not into a matrix.
func northUp(gt [6]float64) bool { return gt[2] == 0 && gt[4] == 0 && gt[5] < 0 }

// scaleOffset returns a band's scale and offset, 1 and 0 where the Spec has none.
func (s *Spec) scaleOffset(band int) (scale, offset float64) {
	scale = 1
	if band < len(s.BandInfo) {
		if v := s.BandInfo[band].Scale; v != nil {
			scale = *v
		}
		if v := s.BandInfo[band].Offset; v != nil {
			offset = *v
		}
	}
	return scale, offset
}

// scaleInZ reports whether the scale and offset go into the Z values of
// ModelPixelScale and ModelTiepoint. GDAL writes them there for one band with a
// vertical CRS, and reads them there if it knows the CRS and the scale isn't 0. In
// any other case they are items of GDAL_METADATA, which GDAL always reads.
func (p *plan) scaleInZ(dir *geokeys.Directory) bool {
	s := p.spec
	if s.Bands != 1 || !northUp(s.Transform) || !dir.HasVertical() {
		return false
	}
	scale, offset := s.scaleOffset(0)
	if finite := scale-scale == 0 && offset-offset == 0; !finite || scale == 0 {
		return false
	}
	if datum, _ := dir.Short(geokeys.VerticalDatum); datum == 6030 {
		return false // The ellipsoid of WGS 84, which GDAL takes for a 3-D CRS.
	}
	code, _ := dir.Short(geokeys.VerticalCRS)
	if code == geokeys.UserDefined {
		return true
	}
	// The table has units for a vertical CRS, and no model type.
	d, err := geokeys.ForEPSG(code, geokeys.V11)
	if err != nil {
		return false
	}
	_, model := d.Short(geokeys.GTModelType)
	_, units := d.Short(geokeys.GeogAngularUnits)
	return !model && units
}

func (p *plan) geoKeys() (*geokeys.Directory, error) {
	s := p.spec
	version := geokeys.V10
	if s.GeoTIFFVersion == "1.1" {
		version = geokeys.V11
	}
	var dir *geokeys.Directory
	switch {
	case s.GeoKeys != nil:
		copied := *s.GeoKeys
		copied.Keys = append([]geokeys.Key(nil), s.GeoKeys.Keys...)
		dir = &copied
	case s.EPSG != 0:
		var err error
		if dir, err = geokeys.ForEPSG(s.EPSG, version); err != nil {
			return nil, fmt.Errorf("cog: %w; set Spec.GeoKeys for a CRS outside the table", err)
		}
	case s.PixelIsPoint:
		// Without a CRS, GDAL writes a directory for this one key.
		dir = &geokeys.Directory{Version: 1, Revision: 1}
	default:
		return nil, nil
	}
	// The tiepoint is where PixelIsPoint put it, so the raster type has to agree.
	raster := geokeys.Key{ID: geokeys.GTRasterType, Short: []uint16{geokeys.RasterPixelIsArea}}
	if s.PixelIsPoint {
		raster.Short[0] = geokeys.RasterPixelIsPoint
	}
	if i := slices.IndexFunc(dir.Keys, func(k geokeys.Key) bool { return k.ID == raster.ID }); i >= 0 {
		dir.Keys[i] = raster
	} else if s.PixelIsPoint {
		dir.Keys = append(dir.Keys, raster)
	}
	return dir, nil
}

// sortedKeys sorts as GDAL's metadata lists do, ignoring case.
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := strings.ToUpper(keys[i]), strings.ToUpper(keys[j])
		if a != b {
			return a < b
		}
		return keys[i] < keys[j]
	})
	return keys
}

// gdalMetadata builds the GDAL_METADATA tag: dataset items by domain, then each
// band's items, scale, offset, unit and description, then how overviews were made.
// Values are escaped twice, as GDAL does, and leading blanks dropped as
// CPLParseNameValue drops them. It returns "" if there is nothing to write.
func (p *plan) gdalMetadata(scaleInZ bool) string {
	s := p.spec
	var b strings.Builder
	item := func(name, value string, band int, role, domain string) {
		if b.Len() == 0 {
			b.WriteString("<GDALMetadata>\n")
		}
		fmt.Fprintf(&b, `  <Item name="%s"`, escapeXML(name, true))
		if band >= 0 {
			fmt.Fprintf(&b, ` sample="%d"`, band)
		}
		if role != "" {
			fmt.Fprintf(&b, ` role="%s"`, role)
		}
		if domain != "" {
			fmt.Fprintf(&b, ` domain="%s"`, escapeXML(domain, true))
		}
		fmt.Fprintf(&b, ">%s</Item>\n", escapeXML(escapeXML(value, true), false))
	}
	trim := func(v string) string { return strings.TrimLeft(v, " \t") }

	for _, k := range sortedKeys(s.Metadata) {
		up := strings.ToUpper(k)
		if strings.HasPrefix(up, "TIFFTAG_") || up == "AREA_OR_POINT" {
			continue
		}
		item(k, trim(s.Metadata[k]), -1, "", "")
	}
	domains := make(map[string]string, len(s.MetadataDomains))
	for d := range s.MetadataDomains {
		domains[d] = d
	}
	for _, d := range sortedKeys(domains) {
		for _, k := range sortedKeys(s.MetadataDomains[d]) {
			item(k, trim(s.MetadataDomains[d][k]), -1, "", d)
		}
	}
	for band, info := range s.BandInfo {
		for _, k := range sortedKeys(info.Metadata) {
			item(k, trim(info.Metadata[k]), band, "", "")
		}
		if scale, offset := s.scaleOffset(band); !scaleInZ && (offset != 0 || scale != 1) {
			item("OFFSET", strconv.FormatFloat(offset, 'g', 17, 64), band, "offset", "")
			item("SCALE", strconv.FormatFloat(scale, 'g', 17, 64), band, "scale", "")
		}
		if info.Unit != "" {
			item("UNITTYPE", trim(info.Unit), band, "unittype", "")
		}
		if info.Description != "" {
			item("DESCRIPTION", trim(info.Description), band, "description", "")
		}
		if info.ColorInterp != "" {
			item("COLORINTERP", info.ColorInterp, band, "colorinterp", "")
		}
	}
	if s.Overviews.Resampling != "" && s.Overviews.Mode != OverviewsNone && p.hasOverviewItem() {
		item("OVERVIEW_RESAMPLING", string(s.Overviews.Resampling), -1, "", "IMAGE_STRUCTURE")
	}
	if b.Len() == 0 {
		return ""
	}
	b.WriteString("</GDALMetadata>\n")
	return b.String()
}

// hasOverviewItem says whether the file has overviews to describe.
func (p *plan) hasOverviewItem() bool { return p.spec.overviewLevels > 0 }

// buildGhost writes GDAL's ghost area.
func (p *plan) buildGhost() {
	var body strings.Builder
	body.WriteString("LAYOUT=IFDS_BEFORE_DATA\nBLOCK_ORDER=ROW_MAJOR\nBLOCK_LEADER=SIZE_AS_UINT4\nBLOCK_TRAILER=LAST_4_BYTES_REPEATED\n")
	if p.spec.Interleave == Band && p.spec.Bands > 1 {
		body.WriteString("INTERLEAVE=BAND\n")
	}
	body.WriteString("KNOWN_INCOMPATIBLE_EDITION=NO\n ")
	if p.spec.Mask {
		body.WriteString("MASK_INTERLEAVED_WITH_IMAGERY=YES\n")
	}
	p.ghost = []byte(fmt.Sprintf("GDAL_STRUCTURAL_METADATA_SIZE=%06d bytes\n%s", body.Len(), body.String()))
}

// place assigns every IFD, value and array its offset. Values follow their IFD,
// word-aligned, and the block arrays follow the last IFD, by level.
func (p *plan) place() {
	headerSize, countSize, entrySize, nextSize, inline := int64(8), int64(2), int64(12), int64(4), int64(4)
	if p.big {
		headerSize, countSize, entrySize, nextSize, inline = 16, 8, 20, 8, 8
	}
	// IFDs and values start on even offsets. Nothing pads the end of the last value:
	// libtiff appends the block arrays where the file ends, so they can start on an
	// odd offset, and GDAL's readers don't mind.
	pos := headerSize + int64(len(p.ghost))
	for _, img := range p.ifds {
		pos += pos & 1
		img.ifdOff = pos
		img.ifdSize = countSize + int64(len(img.tags))*entrySize + nextSize
		pos += img.ifdSize
		for _, t := range img.valueOrder {
			if int64(len(t.data)) > inline {
				pos += pos & 1
				t.off = pos
				pos += int64(len(t.data))
			}
		}
	}
	arraySize := func(count int, typ uint16) int64 {
		switch typ {
		case tiffTypeShort:
			return int64(count) * 2
		case tiffTypeLong:
			return int64(count) * 4
		}
		return int64(count) * 8
	}
	for _, l := range p.levels {
		for _, img := range []*tiffImage{l.image, l.mask} {
			if img == nil {
				continue
			}
			blocks := img.blockCount()
			if size := arraySize(blocks, img.offsetsType); size > inline {
				img.offsetsOff = pos
				pos += size
			}
			if size := arraySize(blocks, img.countsType); size > inline {
				img.countsOff = pos
				pos += size
			}
		}
	}
	p.size = pos
}

// header serializes the header region, with the block arrays as they stand.
func (p *plan) header() ([]byte, error) {
	out := make([]byte, p.size)
	le := binary.LittleEndian
	out[0], out[1] = 'I', 'I'
	var pos int64
	if p.big {
		le.PutUint16(out[2:], 43)
		le.PutUint16(out[4:], 8)
		le.PutUint64(out[8:], uint64(p.ifds[0].ifdOff))
		pos = 16
	} else {
		le.PutUint16(out[2:], 42)
		le.PutUint32(out[4:], uint32(p.ifds[0].ifdOff))
		pos = 8
	}
	copy(out[pos:], p.ghost)

	putArray := func(values []uint64, typ uint16, dst []byte) error {
		for i, v := range values {
			switch typ {
			case tiffTypeShort:
				if v > math.MaxUint16 {
					return fmt.Errorf("cog: a tile of %d bytes doesn't fit its SHORT byte count", v)
				}
				le.PutUint16(dst[2*i:], uint16(v))
			case tiffTypeLong:
				if v > math.MaxUint32 {
					return fmt.Errorf("cog: offset or size %d doesn't fit a classic TIFF: set BigTIFF", v)
				}
				le.PutUint32(dst[4*i:], uint32(v))
			default:
				le.PutUint64(dst[8*i:], v)
			}
		}
		return nil
	}

	for n, img := range p.ifds {
		q := img.ifdOff
		if p.big {
			le.PutUint64(out[q:], uint64(len(img.tags)))
			q += 8
		} else {
			le.PutUint16(out[q:], uint16(len(img.tags)))
			q += 2
		}
		for _, t := range img.tags {
			le.PutUint16(out[q:], t.id)
			le.PutUint16(out[q+2:], t.typ)
			var field []byte
			if p.big {
				le.PutUint64(out[q+4:], t.count)
				field = out[q+12 : q+20]
				q += 20
			} else {
				le.PutUint32(out[q+4:], uint32(t.count))
				field = out[q+8 : q+12]
				q += 12
			}
			var data []byte
			var off int64
			switch t.id {
			case geotiff.TagTileOffsets, geotiff.TagTileByteCounts:
				values, typ, at := img.offsets, img.offsetsType, img.offsetsOff
				if t.id == geotiff.TagTileByteCounts {
					values, typ, at = img.counts, img.countsType, img.countsOff
				}
				size := 8
				switch typ {
				case tiffTypeShort:
					size = 2
				case tiffTypeLong:
					size = 4
				}
				if at == 0 {
					if err := putArray(values, typ, field); err != nil {
						return nil, err
					}
					continue
				}
				if err := putArray(values, typ, out[at:at+int64(size)*int64(len(values))]); err != nil {
					return nil, err
				}
				off = at
			default:
				data, off = t.data, t.off
				if off == 0 {
					copy(field, data)
					continue
				}
				copy(out[off:], data)
			}
			if p.big {
				le.PutUint64(field, uint64(off))
			} else {
				le.PutUint32(field, uint32(off))
			}
		}
		next := int64(0)
		if n+1 < len(p.ifds) {
			next = p.ifds[n+1].ifdOff
		}
		if p.big {
			le.PutUint64(out[q:], uint64(next))
		} else {
			le.PutUint32(out[q:], uint32(next))
		}
	}
	return out, nil
}

// overviewSizes decides a file's overview levels, as GDAL's COG driver does, and
// how many of the smallest are built.
func overviewSizes(s *Spec, src Source) (levels []Size, built int, err error) {
	mode := s.Overviews.Mode
	if mode == "" {
		mode = OverviewsAuto
	}
	if mode == OverviewsNone {
		return nil, 0, nil
	}
	// The levels are built from full resolution, or with Complete from the
	// smallest supplied level.
	w, h := s.Width, s.Height
	supplied := src.Levels()
	if mode != OverviewsIgnoreExisting && len(supplied) > 0 {
		if !s.Overviews.Complete {
			return supplied, 0, nil
		}
		levels = slices.Clone(supplied)
		w, h = levels[len(levels)-1].Width, levels[len(levels)-1].Height
	} else if mode == OverviewsForceExisting {
		return nil, 0, nil
	}
	sizes := overview.Sizes(w, h, s.BlockSize)
	if s.Overviews.Count > 0 {
		sizes = nil
		for len(sizes) < s.Overviews.Count && (w > 1 || h > 1) {
			w, h = max(w/2, 1), max(h/2, 1)
			sizes = append(sizes, [2]int{w, h})
		}
	}
	if len(sizes) == 0 {
		return levels, 0, nil
	}
	if s.Overviews.Resampling == "" {
		return nil, 0, specError("overviews must be built, and Overviews.Resampling is not set: GDAL's default, CUBIC, is not available here")
	}
	for _, sz := range sizes {
		levels = append(levels, Size{sz[0], sz[1]})
	}
	return levels, len(sizes), nil
}
