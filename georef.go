package geotiff

import (
	"math"

	"github.com/solomonsealed/geotiff-go/geokeys"
)

// GeoKeys returns the image's parsed GeoKey directory, or nil if it has none or
// the directory is broken. An overview or a mask gets the keys of its base image.
func (img *Image) GeoKeys() *geokeys.Directory {
	base := img.Base()
	base.geoOnce.Do(func() {
		t, ok := base.tag(TagGeoKeyDirectory)
		if !ok {
			return
		}
		var dir []uint16
		for _, v := range t.Uints() {
			dir = append(dir, uint16(v))
		}
		var doubles []float64
		if d, ok := base.tag(TagGeoDoubleParams); ok {
			doubles = d.Floats()
		}
		ascii := ""
		if a, ok := base.tag(TagGeoAsciiParams); ok {
			ascii = string(a.data)
		}
		base.geoDir, base.geoErr = geokeys.Parse(dir, doubles, ascii)
	})
	return base.geoDir
}

// EPSG returns the EPSG code of the image's horizontal CRS: ProjectedCRSGeoKey or
// GeodeticCRSGeoKey (ProjectedCSTypeGeoKey and GeographicTypeGeoKey in GeoTIFF
// 1.0). ok is false for a user-defined CRS, or if the file has none. For a 3-D or
// compound CRS, whose code isn't in the file, GeoKeys has the vertical key too.
func (img *Image) EPSG() (code int, ok bool) { return img.GeoKeys().EPSG() }

// PixelIsPoint reports whether GTRasterTypeGeoKey says the file's coordinates
// refer to pixel centres. Transform accounts for it.
func (img *Image) PixelIsPoint() bool { return img.GeoKeys().PixelIsPoint() }

// Transform returns the image's geotransform in GDAL's order: a pixel's corner
// (col, row) is at (gt[0] + col*gt[1] + row*gt[2], gt[3] + col*gt[4] + row*gt[5]).
// ok is false if the file has none. An overview's transform covers the same area
// as its base image's.
func (img *Image) Transform() (gt [6]float64, ok bool) {
	base := img.Base()
	gt, ok = base.baseTransform()
	if !ok || img == base {
		return gt, ok
	}
	xr := float64(base.width) / float64(img.width)
	yr := float64(base.height) / float64(img.height)
	gt[1] *= xr
	gt[4] *= xr
	gt[2] *= yr
	gt[5] *= yr
	return gt, true
}

// baseTransform follows GDAL: ModelPixelScale and one ModelTiepoint, or else
// ModelTransformation. PixelIsPoint moves the origin from a pixel's centre to
// its corner. Tiepoints beyond the first are ground control points, and then
// there is no transform.
func (img *Image) baseTransform() (gt [6]float64, ok bool) {
	pointShift := func() {
		if img.PixelIsPoint() {
			gt[0] -= gt[1]*0.5 + gt[2]*0.5
			gt[3] -= gt[4]*0.5 + gt[5]*0.5
		}
	}
	gt = [6]float64{0, 1, 0, 0, 0, 1}
	if t, has := img.tag(TagModelPixelScale); has {
		scale := t.Floats()
		if len(scale) >= 2 && scale[0] != 0 && scale[1] != 0 {
			gt[1] = scale[0]
			// GDAL takes a negative ScaleY to mean a north-up file.
			if scale[1] < 0 {
				gt[5] = scale[1]
			} else {
				gt[5] = -scale[1]
			}
			if tp, has := img.tag(TagModelTiepoint); has {
				p := tp.Floats()
				if len(p) >= 6 {
					gt[0] = p[3] - p[0]*gt[1]
					gt[3] = p[4] - p[1]*gt[5]
					pointShift()
					return gt, true
				}
			}
			return [6]float64{0, 1, 0, 0, 0, 1}, false
		}
	}
	if t, has := img.tag(TagModelTransformation); has {
		m := t.Floats()
		if len(m) == 16 {
			gt = [6]float64{m[3], m[0], m[1], m[7], m[4], m[5]}
			pointShift()
			return gt, true
		}
	}
	return [6]float64{0, 1, 0, 0, 0, 1}, false
}

// verticalScale returns the scale and offset in the Z values of ModelPixelScale and
// ModelTiepoint, where GDAL writes them for one band with a vertical CRS, and reads
// them before those in GDAL_METADATA. ok is false for a scale that is 0 or not
// finite, which would leave nothing of the pixels.
func (img *Image) verticalScale() (scale, offset float64, ok bool) {
	base := img.Base()
	if base.bands != 1 || !base.GeoKeys().HasVertical() {
		return 0, 0, false
	}
	ps, _ := base.tag(TagModelPixelScale)
	tp, _ := base.tag(TagModelTiepoint)
	s, p := ps.Floats(), tp.Floats()
	if len(s) < 3 || s[0] == 0 || s[1] == 0 || len(p) < 6 {
		return 0, 0, false // not the tags that give the transform
	}
	// A height is (value - p[2])*scale + p[5].
	scale, offset = s[2], p[5]-float64(p[2]*s[2])
	finite := scale-scale == 0 && offset-offset == 0
	return scale, offset, finite && scale != 0
}

// NoDataText returns the text of the GDAL_NODATA tag. An overview without the
// tag gets its base image's.
func (img *Image) NoDataText() (string, bool) {
	if t, ok := img.tag(TagGDALNoData); ok {
		return t.Text(), true
	}
	if base := img.Base(); base != img {
		if t, ok := base.tag(TagGDALNoData); ok {
			return t.Text(), true
		}
	}
	return "", false
}

// NoData returns the GDAL_NODATA tag's value, which applies to all bands. As in
// GDAL, an empty tag is no value, and a float32 image's value is rounded to float32,
// so that it equals the image's nodata pixels. An int64 or uint64 value that a
// float64 can't hold exactly is rounded too; NoDataText has the exact text.
func (img *Image) NoData() (float64, bool) {
	s, ok := img.NoDataText()
	if !ok || s == "" {
		return 0, false
	}
	v := parseFloatPrefix(s)
	if img.dataType == "float32" {
		v = float64(float32(v))
	}
	return v, true
}

// fillElement returns the bytes a block that was never written reads as: the
// nodata value in the image's type, or 0, little-endian.
func (img *Image) fillElement(size int) []byte {
	out := make([]byte, size)
	if img.isMask {
		return out
	}
	s, ok := img.NoDataText()
	if !ok {
		return out
	}
	var bits uint64
	switch img.dataType {
	case "int64":
		bits = uint64(parseInt64Prefix(s))
	case "uint64":
		bits = parseUint64Prefix(s)
	case "float32":
		bits = uint64(math.Float32bits(float32(parseFloatPrefix(s))))
	case "float64":
		bits = math.Float64bits(parseFloatPrefix(s))
	default:
		v := parseFloatPrefix(s)
		lo, hi := intRange(img.dataType)
		switch {
		case v != v: // NaN
			v = 0
		case v < lo:
			v = lo
		case v > hi:
			v = hi
		}
		bits = uint64(int64(math.Round(v)))
	}
	for i := range out {
		out[i] = byte(bits >> (8 * i))
	}
	return out
}

func intRange(dt string) (lo, hi float64) {
	switch dt {
	case "int8":
		return math.MinInt8, math.MaxInt8
	case "uint8":
		return 0, math.MaxUint8
	case "int16":
		return math.MinInt16, math.MaxInt16
	case "uint16":
		return 0, math.MaxUint16
	case "int32":
		return math.MinInt32, math.MaxInt32
	case "uint32":
		return 0, math.MaxUint32
	}
	return math.Inf(-1), math.Inf(1)
}
