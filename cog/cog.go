// Package cog writes Cloud Optimized GeoTIFFs in GDAL's layout (a ghost header,
// every IFD before any data, the smallest overview first, and a leader and trailer
// on each tile) and validates them with a port of GDAL's validator.
//
// Write streams a COG of any size in bounded memory. It reserves the header region,
// writes tiles in file order holding one row of tiles at a time, then patches the
// header once it knows every tile's offset and size, so the output needs only to
// support forward writes and one patch of its start. An R2 multipart upload can.
//
// Option names and defaults follow GDAL's COG driver, with two exceptions: overview
// resampling has no default, and BigTIFF follows the worst-case size. Files are the
// same as the COG driver's for the same pixels and options, byte for byte with NONE,
// LZW and PackBits, and in structure and decoded values with Deflate, ZSTD and LZMA.
package cog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/codec"
	"github.com/solomonsealed/geotiff-go/cog/overview"
	"github.com/solomonsealed/geotiff-go/geokeys"
	zarr "github.com/solomonsealed/zarr-go"
)

// Compression selects a codec, as GDAL's COMPRESS option does. The zero value is
// LZW, GDAL's default.
type Compression string

// The compressions a COG can use.
const (
	LZW      Compression = "LZW"
	None     Compression = "NONE"
	Deflate  Compression = "DEFLATE"
	PackBits Compression = "PACKBITS"
	ZSTD     Compression = "ZSTD"
	LZMA     Compression = "LZMA"
)

func (c Compression) tag() (int, error) {
	switch c {
	case "", LZW:
		return codec.LZW, nil
	case None:
		return codec.None, nil
	case Deflate:
		return codec.Deflate, nil
	case PackBits:
		return codec.PackBits, nil
	case ZSTD:
		return codec.ZSTD, nil
	case LZMA:
		return codec.LZMA, nil
	}
	return 0, fmt.Errorf("cog: unknown compression %q", string(c))
}

// Predictor selects a predictor, as GDAL's PREDICTOR option does. The zero value is
// none, GDAL's default.
type Predictor string

// The predictors. AutoPredictor is GDAL's YES: FloatingPoint for floats, and
// Horizontal otherwise.
const (
	NoPredictor   Predictor = "NO"
	Horizontal    Predictor = "STANDARD"
	FloatingPoint Predictor = "FLOATING_POINT"
	AutoPredictor Predictor = "YES"
)

// Interleave selects how bands share tiles, as GDAL's INTERLEAVE option does. The
// zero value is Pixel, GDAL's default.
type Interleave string

// The interleaves. Band puts each band's tiles together, which GDAL's COG driver can
// write since 3.11.
const (
	Pixel Interleave = "PIXEL"
	Band  Interleave = "BAND"
)

// Choice is a yes, no or automatic setting. The zero value is Auto.
type Choice int

// The choices.
const (
	Auto Choice = iota
	Yes
	No
)

// Resampling is an overview resampling method.
type Resampling = overview.Method

// The resampling methods.
const (
	Nearest = overview.Nearest
	Average = overview.Average
	Mode    = overview.Mode
)

// Size is the size of an image in pixels.
type Size struct {
	Width, Height int
}

// OverviewMode says where overviews come from, as GDAL's OVERVIEWS option does.
type OverviewMode string

// The overview modes. The zero value is OverviewsAuto.
const (
	// OverviewsAuto uses the levels the source supplies, and builds them if it
	// supplies none.
	OverviewsAuto OverviewMode = "AUTO"
	// OverviewsIgnoreExisting builds overviews whatever the source supplies.
	OverviewsIgnoreExisting OverviewMode = "IGNORE_EXISTING"
	// OverviewsForceExisting uses the source's levels, and writes none if it has
	// none.
	OverviewsForceExisting OverviewMode = "FORCE_USE_EXISTING"
	// OverviewsNone writes no overviews.
	OverviewsNone OverviewMode = "NONE"
)

// Overviews configures a COG's overviews.
type Overviews struct {
	Mode OverviewMode
	// Resampling is the method used to build overviews, which has to be given
	// when they are built: GDAL's default is CUBIC, which this package does not
	// have, and nothing should silently differ from it. When the source supplies
	// levels, it is recorded in the file's metadata if set, as GDAL records how
	// it built its own.
	Resampling Resampling
	// Count limits how many overviews are built; 0 builds them until the
	// smallest fits in one tile.
	Count int
	// Complete builds the levels below the smallest one the source supplies,
	// from that level, until the smallest fits in one tile or Count are built.
	// GDAL's COG driver writes supplied levels as they are, and so does Write
	// without Complete. It applies where the source's levels are used and it
	// has some.
	Complete bool
	// Temp holds the encoded overview tiles while they wait for their place in
	// the file, about a third of the output's size. The default is memory. Writes
	// can share a store, and a prefix in it: each names its objects apart.
	Temp zarr.WritableStore
	// TempPrefix is put before the temporary keys; the default is
	// "geotiff-cog-tmp". They are deleted at the end, and a write that is killed
	// leaves its own behind.
	TempPrefix string
	// TempSegment is how much a temporary object holds; the default is 2 MiB. Each
	// level holds up to this much in memory. With Interleave Band it holds as much for
	// each band if all bands are read together, because the source is no BandSource or
	// an alpha band masks the others.
	TempSegment int
	// FusedArithmetic says whether float64, int64 and uint64 averages fuse their
	// multiply-adds, which decides their last bits; see overview.Params. nil follows
	// the processor: fused on arm64, which reproduces GDAL's arm64 wheels bit for
	// bit, and not elsewhere.
	FusedArithmetic *bool
}

// BandInfo is what a band's metadata holds.
type BandInfo struct {
	Description string
	Unit        string
	// ColorInterp names a band's colour interpretation when the Photometric tag
	// doesn't imply it, as GDAL does: "Gray", "Red", "Undefined" and so on.
	ColorInterp string
	// Scale and Offset are written together if either is set, as GDAL writes
	// them, with nil meaning 1 and 0. GDAL writes them only if they differ from
	// those values. For one band with a vertical CRS they are the Z values of
	// ModelPixelScale and ModelTiepoint, also as in GDAL.
	Scale, Offset *float64
	Metadata      map[string]string
}

// Spec describes a COG. A zero field takes GDAL's default where it has one.
type Spec struct {
	Width, Height, Bands int
	// DataType is a type as zarr-go names it: "int8" to "int64", "uint8" to
	// "uint64", "float32" or "float64".
	DataType string

	BlockSize  int // the default is 512
	Compress   Compression
	Level      int // the codec's level; 0 is its default
	Predictor  Predictor
	Interleave Interleave
	Overviews  Overviews

	// NoData is the nodata value for all bands: nil, or a float64, int or int64,
	// or a uint64. Integers keep their exact value in the tag.
	NoData any

	// EPSG is the CRS. GeoKeys, if set, is written instead, for a CRS without a
	// code.
	EPSG    int
	GeoKeys *geokeys.Directory
	// GeoTIFFVersion is "1.0", the default, or "1.1".
	GeoTIFFVersion string
	// Transform is the geotransform in GDAL's order; the zero value and the
	// identity mean none, as they do to GDAL.
	Transform [6]float64
	// PixelIsPoint records that pixel coordinates are centres (AREA_OR_POINT=Point).
	// It decides GTRasterTypeGeoKey, whatever GeoKeys holds for it, and without
	// a CRS that key is the only one written.
	PixelIsPoint bool

	// Metadata holds dataset items for the GDAL_METADATA tag. TIFFTAG_ items
	// become their baseline tags, as in GDAL.
	Metadata map[string]string
	// MetadataDomains holds dataset items of other domains, by domain.
	MetadataDomains map[string]map[string]string
	// BandInfo has one entry per band, or is empty.
	BandInfo []BandInfo

	// Photometric is the PhotometricInterpretation tag, or 0 for GDAL's default: RGB
	// for 3 or 4 bands of uint8, otherwise MinIsBlack. Set ForcePhotometric to write
	// the value 0, which is MinIsWhite.
	Photometric      int
	ForcePhotometric bool
	// ExtraSamples is the ExtraSamples tag, or nil for GDAL's default: an
	// unassociated alpha for the fourth band of RGB, and unspecified otherwise.
	ExtraSamples []uint16

	// BigTIFF forces BigTIFF or classic TIFF. The default is BigTIFF when the worst
	// case, with tiles that don't compress, exceeds 4 GiB. Such tiles grow, by up to
	// 41% under LZW and 20% under PackBits.
	BigTIFF Choice

	// Mask adds an internal mask: the source must implement MaskSource.
	Mask bool

	// Concurrency limits the tiles encoded at once; the default is GOMAXPROCS,
	// which is 1 in a Worker. With ZSTD each takes an encoder of 13 MB, or of
	// 45 MB from level 10 on.
	Concurrency int
	// ReadTiles limits one Source.Read to about this many tiles' worth of pixels. The
	// default, 0, reads a whole row of tiles at once, which suits most sources. Set
	// it for an image too wide for a row of tiles to fit in memory; it costs more
	// reads. It limits the reads and not what building overviews holds: at least
	// 64 rows of the level they are built from, and a row of tiles of each level
	// it builds.
	ReadTiles int

	overviewLevels int // set by Write, for the metadata
}

// Source gives the writer pixels. Level 0 is full resolution, and level i the i-th
// of Levels. Read returns an array shaped (band, y, x) in the Spec's data type,
// little-endian, as geotiff.Image.Read does. Reads come in the order of the file.
type Source interface {
	// Levels returns the overview sizes the source can supply, largest first, or
	// nil to have the writer build them with Spec.Overviews.Resampling.
	Levels() []Size
	Read(ctx context.Context, level int, w geotiff.Window) (*zarr.NDArray, error)
}

// BandSource is a Source that can read one band at a time. Writing with
// Interleave Band, or building overviews with it, then holds one band in memory
// instead of all of them.
type BandSource interface {
	Source
	ReadBand(ctx context.Context, level, band int, w geotiff.Window) (*zarr.NDArray, error)
}

// MaskSource is a Source with a mask, shaped (1, y, x) or (y, x), as uint8: 0 where
// a pixel is invalid and 255 where it is valid, as Image.Mask reads.
type MaskSource interface {
	Source
	ReadMask(ctx context.Context, level int, w geotiff.Window) (*zarr.NDArray, error)
}

// Output receives the file: forward writes, plus one patch of the reserved header
// region at the end. An R2 multipart upload implements it by holding part 1 back.
type Output interface {
	io.Writer
	PatchStart(offset int, b []byte) error
}

// ErrSpec wraps the errors for a Spec that can't be written.
var ErrSpec = errors.New("cog: invalid spec")

func specError(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrSpec, fmt.Sprintf(format, args...))
}

// noDataText returns the GDAL_NODATA tag's text. GDAL prints a double with %.17g
// and "nan", and 64-bit integers exactly.
func noDataText(v any) (string, error) {
	switch n := v.(type) {
	case nil:
		return "", nil
	case float64:
		return formatNoData(n), nil
	case float32:
		return formatNoData(float64(n)), nil
	case int:
		return strconv.FormatInt(int64(n), 10), nil
	case int64:
		return strconv.FormatInt(n, 10), nil
	case uint64:
		return strconv.FormatUint(n, 10), nil
	}
	return "", specError("NoData of type %T", v)
}

func formatNoData(v float64) string {
	switch {
	case v != v:
		return "nan"
	case math.IsInf(v, 1):
		return "inf"
	case math.IsInf(v, -1):
		return "-inf"
	}
	return strconv.FormatFloat(v, 'g', 17, 64)
}

// overviewNoData returns the nodata value in the form the overview package takes.
func overviewNoData(v any) any {
	switch n := v.(type) {
	case float32:
		return float64(n)
	case int:
		return int64(n)
	}
	return v
}

// escapeXML is CPLEscapeString for XML: control characters XML can't represent are
// dropped, and a byte-order mark is written as a reference.
func escapeXML(s string, quotes bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '<':
			b.WriteString("&lt;")
		case c == '>':
			b.WriteString("&gt;")
		case c == '&':
			b.WriteString("&amp;")
		case c == '"' && quotes:
			b.WriteString("&quot;")
		case c == 0xEF && i+2 < len(s) && s[i+1] == 0xBB && s[i+2] == 0xBF:
			b.WriteString("&#xFEFF;")
			i += 2
		case c < 0x20 && c != '\t' && c != '\n' && c != '\r':
			// Dropped.
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}
