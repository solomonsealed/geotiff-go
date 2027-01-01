// Package geokeys reads and writes GeoTIFF key directories: the contents of the
// GeoKeyDirectory, GeoDoubleParams and GeoAsciiParams tags, under the key names
// of both GeoTIFF 1.0 and GeoTIFF 1.1 (OGC 19-008r4).
package geokeys

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// The tags that hold a directory.
const (
	TagDirectory = 34735
	TagDoubles   = 34736
	TagASCII     = 34737
)

// The GeoKeys. Where GeoTIFF 1.1 renamed a key, both names are defined.
const (
	GTModelType  = 1024
	GTRasterType = 1025
	GTCitation   = 1026

	GeographicType         = 2048
	GeodeticCRS            = 2048
	GeogCitation           = 2049
	GeodeticCitation       = 2049
	GeogGeodeticDatum      = 2050
	GeodeticDatum          = 2050
	GeogPrimeMeridian      = 2051
	PrimeMeridian          = 2051
	GeogLinearUnits        = 2052
	GeogLinearUnitSize     = 2053
	GeogAngularUnits       = 2054
	GeogAngularUnitSize    = 2055
	GeogEllipsoid          = 2056
	Ellipsoid              = 2056
	GeogSemiMajorAxis      = 2057
	EllipsoidSemiMajorAxis = 2057
	GeogSemiMinorAxis      = 2058
	EllipsoidSemiMinorAxis = 2058
	GeogInvFlattening      = 2059
	EllipsoidInvFlattening = 2059
	GeogAzimuthUnits       = 2060
	GeogPrimeMeridianLong  = 2061
	PrimeMeridianLongitude = 2061
	GeogTOWGS84            = 2062

	ProjectedCSType          = 3072
	ProjectedCRS             = 3072
	PCSCitation              = 3073
	ProjectedCitation        = 3073
	Projection               = 3074
	ProjCoordTrans           = 3075
	ProjMethod               = 3075
	ProjLinearUnits          = 3076
	ProjLinearUnitSize       = 3077
	ProjStdParallel1         = 3078
	ProjStdParallel2         = 3079
	ProjNatOriginLong        = 3080
	ProjNatOriginLat         = 3081
	ProjFalseEasting         = 3082
	ProjFalseNorthing        = 3083
	ProjFalseOriginLong      = 3084
	ProjFalseOriginLat       = 3085
	ProjFalseOriginEasting   = 3086
	ProjFalseOriginNorthing  = 3087
	ProjCenterLong           = 3088
	ProjCenterLat            = 3089
	ProjCenterEasting        = 3090
	ProjCenterNorthing       = 3091
	ProjScaleAtNatOrigin     = 3092
	ProjScaleAtCenter        = 3093
	ProjAzimuthAngle         = 3094
	ProjStraightVertPoleLong = 3095
	ProjRectifiedGridAngle   = 3096

	VerticalCSType   = 4096
	VerticalCRS      = 4096
	VerticalCitation = 4097
	VerticalDatum    = 4098
	VerticalUnits    = 4099
)

// The values of GTModelType and GTRasterType, and the code that means a value
// is defined by other keys rather than by EPSG.
const (
	ModelProjected  = 1
	ModelGeographic = 2
	ModelGeocentric = 3

	RasterPixelIsArea  = 1
	RasterPixelIsPoint = 2

	UserDefined = 32767
)

// keyNames gives each key's GeoTIFF 1.1 name and its GeoTIFF 1.0 name if that
// differs.
var keyNames = map[uint16][2]string{
	GTModelType:              {"GTModelTypeGeoKey", ""},
	GTRasterType:             {"GTRasterTypeGeoKey", ""},
	GTCitation:               {"GTCitationGeoKey", ""},
	GeodeticCRS:              {"GeodeticCRSGeoKey", "GeographicTypeGeoKey"},
	GeodeticCitation:         {"GeodeticCitationGeoKey", "GeogCitationGeoKey"},
	GeodeticDatum:            {"GeodeticDatumGeoKey", "GeogGeodeticDatumGeoKey"},
	PrimeMeridian:            {"PrimeMeridianGeoKey", "GeogPrimeMeridianGeoKey"},
	GeogLinearUnits:          {"GeogLinearUnitsGeoKey", ""},
	GeogLinearUnitSize:       {"GeogLinearUnitSizeGeoKey", ""},
	GeogAngularUnits:         {"GeogAngularUnitsGeoKey", ""},
	GeogAngularUnitSize:      {"GeogAngularUnitSizeGeoKey", ""},
	Ellipsoid:                {"EllipsoidGeoKey", "GeogEllipsoidGeoKey"},
	EllipsoidSemiMajorAxis:   {"EllipsoidSemiMajorAxisGeoKey", "GeogSemiMajorAxisGeoKey"},
	EllipsoidSemiMinorAxis:   {"EllipsoidSemiMinorAxisGeoKey", "GeogSemiMinorAxisGeoKey"},
	EllipsoidInvFlattening:   {"EllipsoidInvFlatteningGeoKey", "GeogInvFlatteningGeoKey"},
	GeogAzimuthUnits:         {"GeogAzimuthUnitsGeoKey", ""},
	PrimeMeridianLongitude:   {"PrimeMeridianLongitudeGeoKey", "GeogPrimeMeridianLongGeoKey"},
	GeogTOWGS84:              {"GeogTOWGS84GeoKey", ""},
	ProjectedCRS:             {"ProjectedCRSGeoKey", "ProjectedCSTypeGeoKey"},
	ProjectedCitation:        {"ProjectedCitationGeoKey", "PCSCitationGeoKey"},
	Projection:               {"ProjectionGeoKey", ""},
	ProjMethod:               {"ProjMethodGeoKey", "ProjCoordTransGeoKey"},
	ProjLinearUnits:          {"ProjLinearUnitsGeoKey", ""},
	ProjLinearUnitSize:       {"ProjLinearUnitSizeGeoKey", ""},
	ProjStdParallel1:         {"ProjStdParallel1GeoKey", ""},
	ProjStdParallel2:         {"ProjStdParallel2GeoKey", ""},
	ProjNatOriginLong:        {"ProjNatOriginLongGeoKey", ""},
	ProjNatOriginLat:         {"ProjNatOriginLatGeoKey", ""},
	ProjFalseEasting:         {"ProjFalseEastingGeoKey", ""},
	ProjFalseNorthing:        {"ProjFalseNorthingGeoKey", ""},
	ProjFalseOriginLong:      {"ProjFalseOriginLongGeoKey", ""},
	ProjFalseOriginLat:       {"ProjFalseOriginLatGeoKey", ""},
	ProjFalseOriginEasting:   {"ProjFalseOriginEastingGeoKey", ""},
	ProjFalseOriginNorthing:  {"ProjFalseOriginNorthingGeoKey", ""},
	ProjCenterLong:           {"ProjCenterLongGeoKey", ""},
	ProjCenterLat:            {"ProjCenterLatGeoKey", ""},
	ProjCenterEasting:        {"ProjCenterEastingGeoKey", ""},
	ProjCenterNorthing:       {"ProjCenterNorthingGeoKey", ""},
	ProjScaleAtNatOrigin:     {"ProjScaleAtNatOriginGeoKey", ""},
	ProjScaleAtCenter:        {"ProjScaleAtCenterGeoKey", ""},
	ProjAzimuthAngle:         {"ProjAzimuthAngleGeoKey", ""},
	ProjStraightVertPoleLong: {"ProjStraightVertPoleLongGeoKey", ""},
	ProjRectifiedGridAngle:   {"ProjRectifiedGridAngleGeoKey", ""},
	VerticalCRS:              {"VerticalGeoKey", "VerticalCSTypeGeoKey"},
	VerticalCitation:         {"VerticalCitationGeoKey", ""},
	VerticalDatum:            {"VerticalDatumGeoKey", ""},
	VerticalUnits:            {"VerticalUnitsGeoKey", ""},
}

// Name returns a key's GeoTIFF 1.1 name, or a number for an unknown key.
func Name(id uint16) string {
	if n, ok := keyNames[id]; ok {
		return n[0]
	}
	return fmt.Sprintf("GeoKey%d", id)
}

// Name10 returns a key's GeoTIFF 1.0 name, or a number for an unknown key.
func Name10(id uint16) string {
	if n, ok := keyNames[id]; ok {
		if n[1] != "" {
			return n[1]
		}
		return n[0]
	}
	return fmt.Sprintf("GeoKey%d", id)
}

// Key is one GeoKey. Exactly one of Short, Doubles and ASCII holds its value.
type Key struct {
	ID      uint16
	Short   []uint16
	Doubles []float64
	ASCII   string
	// IsASCII tells an empty ASCII value from a key with no value.
	IsASCII bool

	// doublePos is where the key's doubles were in the GeoDoubleParams tag.
	// GDAL's order there is not the keys' order, and Encode keeps it.
	doublePos int
}

// Directory is a parsed GeoKeyDirectory with the values it refers to.
type Directory struct {
	// Version, Revision and Minor are the directory's header: 1, 1, 0 for
	// GeoTIFF 1.0 and 1, 1, 1 for GeoTIFF 1.1.
	Version, Revision, Minor uint16
	Keys                     []Key
}

// maxKeys limits the keys of a directory, so that a malformed file cannot make
// Parse allocate much. Parse also limits the values the keys hold together.
const maxKeys = 1 << 14

// Parse reads a directory from the values of its three tags. A key that refers
// to values outside the tags is an error, as a truncated directory is. Keys may
// share values, but together they hold at most as many shorts or doubles as the
// tag does, or four times its text, plus one for each key. A directory past that
// is an error too. ascii is taken as stored, with "|" separating strings.
func Parse(dir []uint16, doubles []float64, ascii string) (*Directory, error) {
	if len(dir) < 4 {
		return nil, errors.New("geokeys: directory has fewer than 4 values")
	}
	d := &Directory{Version: dir[0], Revision: dir[1], Minor: dir[2]}
	n := int(dir[3])
	if n > maxKeys || 4+4*n > len(dir) {
		return nil, fmt.Errorf("geokeys: %d keys in a directory of %d values", n, len(dir))
	}
	d.Keys = make([]Key, 0, n)
	// What the keys may still hold. Without it 16384 keys that each refer to
	// the same 65535 doubles make 8.6 GB out of a file of 650 KB. The four
	// citation keys may share one string.
	shorts, floats, chars := len(dir)+n, len(doubles)+n, 4*len(ascii)+n
	for i := range n {
		e := dir[4+4*i : 8+4*i]
		id, loc, count, val := e[0], e[1], int(e[2]), int(e[3])
		k := Key{ID: id}
		switch loc {
		case 0:
			k.Short = []uint16{e[3]}
		case TagDirectory:
			if val+count > len(dir) {
				return nil, fmt.Errorf("geokeys: key %d is outside the directory", id)
			}
			if shorts -= count; shorts < 0 {
				return nil, fmt.Errorf("geokeys: the keys hold more values than the directory's %d", len(dir))
			}
			k.Short = append([]uint16(nil), dir[val:val+count]...)
		case TagDoubles:
			if val+count > len(doubles) {
				return nil, fmt.Errorf("geokeys: key %d is outside the double values", id)
			}
			if floats -= count; floats < 0 {
				return nil, fmt.Errorf("geokeys: the keys hold more values than the %d double values", len(doubles))
			}
			k.Doubles = append([]float64(nil), doubles[val:val+count]...)
			k.doublePos = val
		case TagASCII:
			if val+count > len(ascii) {
				return nil, fmt.Errorf("geokeys: key %d is outside the ASCII values", id)
			}
			// Parse copies no text, but printing or encoding the keys does.
			if chars -= count; chars < 0 {
				return nil, fmt.Errorf("geokeys: the keys hold more than four times the %d ASCII values", len(ascii))
			}
			// One "|" or NUL ends the value; GDAL's own citations can hold more.
			k.ASCII = ascii[val : val+count]
			if n := len(k.ASCII); n > 0 && (k.ASCII[n-1] == '|' || k.ASCII[n-1] == 0) {
				k.ASCII = k.ASCII[:n-1]
			}
			k.IsASCII = true
		default:
			return nil, fmt.Errorf("geokeys: key %d is stored in unknown tag %d", id, loc)
		}
		d.Keys = append(d.Keys, k)
	}
	return d, nil
}

// Get returns a key.
func (d *Directory) Get(id uint16) (Key, bool) {
	if d == nil {
		return Key{}, false
	}
	for _, k := range d.Keys {
		if k.ID == id {
			return k, true
		}
	}
	return Key{}, false
}

// Short returns the value of a key that holds one number.
func (d *Directory) Short(id uint16) (int, bool) {
	k, ok := d.Get(id)
	if !ok || len(k.Short) != 1 {
		return 0, false
	}
	return int(k.Short[0]), true
}

// Double returns the value of a key that holds one double.
func (d *Directory) Double(id uint16) (float64, bool) {
	k, ok := d.Get(id)
	if !ok || len(k.Doubles) != 1 {
		return 0, false
	}
	return k.Doubles[0], true
}

// ASCII returns the value of a key that holds a string.
func (d *Directory) ASCII(id uint16) (string, bool) {
	k, ok := d.Get(id)
	if !ok || !k.IsASCII {
		return "", false
	}
	return k.ASCII, true
}

// EPSG returns the code of the directory's CRS: ProjectedCRS for a projected
// model and GeodeticCRS for a geographic or geocentric one. Without a model, it
// takes whichever is set, projected first. ok is false if the CRS is
// user-defined or absent.
func (d *Directory) EPSG() (int, bool) {
	if d == nil {
		return 0, false
	}
	model, hasModel := d.Short(GTModelType)
	valid := func(id uint16) (int, bool) {
		v, ok := d.Short(id)
		if !ok || v == 0 || v == UserDefined {
			return 0, false
		}
		return v, true
	}
	switch {
	case hasModel && model == ModelProjected:
		return valid(ProjectedCRS)
	case hasModel && (model == ModelGeographic || model == ModelGeocentric):
		return valid(GeodeticCRS)
	case hasModel:
		return 0, false
	}
	if v, ok := valid(ProjectedCRS); ok {
		return v, true
	}
	return valid(GeodeticCRS)
}

// PixelIsPoint reports whether GTRasterType says a pixel's coordinates are those
// of a point rather than of an area's corner.
func (d *Directory) PixelIsPoint() bool {
	v, ok := d.Short(GTRasterType)
	return ok && v == RasterPixelIsPoint
}

// HasVertical reports whether the directory gives a vertical CRS beside a projected
// or geographic one, with VerticalCRS, VerticalDatum or VerticalUnits. As in GDAL,
// those keys don't count in GeoTIFF 1.0. GDAL also wants a code in VerticalCRS to be
// that of a vertical CRS, which HasVertical doesn't check.
func (d *Directory) HasVertical() bool {
	if d == nil || d.Version == 1 && d.Revision == 1 && d.Minor == 0 {
		return false
	}
	if m, _ := d.Short(GTModelType); m != ModelProjected && m != ModelGeographic {
		return false
	}
	found := false
	for _, id := range []uint16{VerticalCRS, VerticalDatum, VerticalUnits} {
		v, _ := d.Short(id)
		if v > UserDefined {
			return false // GDAL ignores all three for one private code.
		}
		found = found || v != 0
	}
	return found
}

// Encode returns the values of the three tags, with keys sorted by ID as the
// specification requires. Strings are joined with "|", each ending in one.
// Doubles keep the order they were parsed in, which for GDAL's files is not the
// keys' order.
func (d *Directory) Encode() (dir []uint16, doubles []float64, ascii string) {
	keys := append([]Key(nil), d.Keys...)
	sort.SliceStable(keys, func(i, j int) bool { return keys[i].ID < keys[j].ID })

	var withDoubles []int
	for i, k := range keys {
		if len(k.Doubles) > 0 {
			withDoubles = append(withDoubles, i)
		}
	}
	sort.SliceStable(withDoubles, func(a, b int) bool {
		return keys[withDoubles[a]].doublePos < keys[withDoubles[b]].doublePos
	})
	doubleAt := map[int]int{}
	for _, i := range withDoubles {
		doubleAt[i] = len(doubles)
		doubles = append(doubles, keys[i].Doubles...)
	}

	dir = append(dir, d.Version, d.Revision, d.Minor, uint16(len(keys)))
	var sb strings.Builder
	for i, k := range keys {
		switch {
		case k.IsASCII:
			dir = append(dir, k.ID, TagASCII, uint16(len(k.ASCII)+1), uint16(sb.Len()))
			sb.WriteString(k.ASCII)
			sb.WriteByte('|')
		case len(k.Doubles) > 0:
			dir = append(dir, k.ID, TagDoubles, uint16(len(k.Doubles)), uint16(doubleAt[i]))
		case len(k.Short) == 1:
			dir = append(dir, k.ID, 0, 1, k.Short[0])
		default:
			// Several shorts follow the keys in the directory itself; they
			// are appended below, once the keys' length is known.
			dir = append(dir, k.ID, TagDirectory, uint16(len(k.Short)), 0)
		}
	}
	for i, k := range keys {
		if !k.IsASCII && len(k.Doubles) == 0 && len(k.Short) != 1 {
			dir[4+4*i+3] = uint16(len(dir))
			dir = append(dir, k.Short...)
		}
	}
	return dir, doubles, sb.String()
}

// CRS gathers what a directory says about its CRS, for code that builds a CRS
// object from it, such as geozarr-go's cogsrc. Numbers are 0 and strings empty
// when their key is absent.
type CRS struct {
	Model, Raster int

	// EPSG codes, or UserDefined.
	ProjectedCRS, GeodeticCRS, VerticalCRS int

	Citation, GeodeticCitation, ProjectedCitation, VerticalCitation string

	Datum, Ellipsoid, PrimeMeridian int
	SemiMajor, SemiMinor, InvFlat   float64
	PrimeMeridianLong               float64
	TOWGS84                         []float64

	AngularUnits    int
	AngularUnitSize float64
	LinearUnits     int
	LinearUnitSize  float64
	VerticalDatum   int
	VerticalUnits   int
	Projection      int
	Method          int
	// Parameters holds the projection parameters by key (ProjStdParallel1,
	// ProjFalseEasting and so on), in the units of the keys above.
	Parameters map[uint16]float64
}

// CRS returns what the directory says about its CRS.
func (d *Directory) CRS() CRS {
	var c CRS
	short := func(id uint16) int { v, _ := d.Short(id); return v }
	double := func(id uint16) float64 { v, _ := d.Double(id); return v }
	text := func(id uint16) string { v, _ := d.ASCII(id); return v }
	c.Model = short(GTModelType)
	c.Raster = short(GTRasterType)
	c.ProjectedCRS = short(ProjectedCRS)
	c.GeodeticCRS = short(GeodeticCRS)
	c.VerticalCRS = short(VerticalCRS)
	c.Citation = text(GTCitation)
	c.GeodeticCitation = text(GeodeticCitation)
	c.ProjectedCitation = text(ProjectedCitation)
	c.VerticalCitation = text(VerticalCitation)
	c.Datum = short(GeodeticDatum)
	c.Ellipsoid = short(Ellipsoid)
	c.PrimeMeridian = short(PrimeMeridian)
	c.SemiMajor = double(EllipsoidSemiMajorAxis)
	c.SemiMinor = double(EllipsoidSemiMinorAxis)
	c.InvFlat = double(EllipsoidInvFlattening)
	c.PrimeMeridianLong = double(PrimeMeridianLongitude)
	if k, ok := d.Get(GeogTOWGS84); ok {
		c.TOWGS84 = append([]float64(nil), k.Doubles...)
	}
	c.AngularUnits = short(GeogAngularUnits)
	c.AngularUnitSize = double(GeogAngularUnitSize)
	c.LinearUnits = short(ProjLinearUnits)
	c.LinearUnitSize = double(ProjLinearUnitSize)
	if c.LinearUnits == 0 {
		c.LinearUnits = short(GeogLinearUnits)
		c.LinearUnitSize = double(GeogLinearUnitSize)
	}
	c.VerticalDatum = short(VerticalDatum)
	c.VerticalUnits = short(VerticalUnits)
	c.Projection = short(Projection)
	c.Method = short(ProjMethod)
	if d != nil {
		for _, k := range d.Keys {
			if k.ID >= ProjStdParallel1 && k.ID <= ProjRectifiedGridAngle && len(k.Doubles) == 1 {
				if c.Parameters == nil {
					c.Parameters = map[uint16]float64{}
				}
				c.Parameters[k.ID] = k.Doubles[0]
			}
		}
	}
	return c
}
