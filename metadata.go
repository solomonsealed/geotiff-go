package geotiff

import (
	"cmp"
	"encoding/xml"
	"fmt"
	"iter"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/solomonsealed/geotiff-go/geokeys"
)

// MetadataItem is one Item in the GDAL_METADATA tag.
type MetadataItem struct {
	Name  string
	Value string
	// Sample is the 0-based band the item belongs to, or -1 for the dataset.
	Sample int
	Role   string
	Domain string
}

type gdalMetadata struct {
	items  []MetadataItem // in file order
	byBand []int32        // the indices of items, sorted by band and then in file order
}

// of returns the items of a band, or of the dataset (-1), in file order. An image can
// have 65,535 bands, and nothing but Limits.MaxTagBytes limits the items, so looking for
// each band's among all of them takes too long.
func (m *gdalMetadata) of(band int) iter.Seq[*MetadataItem] {
	return func(yield func(*MetadataItem) bool) {
		i := sort.Search(len(m.byBand), func(i int) bool { return m.items[m.byBand[i]].Sample >= band })
		for _, k := range m.byBand[i:] {
			if it := &m.items[k]; it.Sample != band || !yield(it) {
				return
			}
		}
	}
}

// parseGDALMetadata reads the XML of the GDAL_METADATA tag the way GDAL does.
// Values are unescaped twice: GDAL escapes them twice when it writes them. Bad
// XML gives no items, and an item without a name or text is skipped.
func parseGDALMetadata(text string) []MetadataItem {
	d := xml.NewDecoder(strings.NewReader(text))
	d.Strict = false
	var (
		items  []MetadataItem
		cur    *MetadataItem
		depth  int
		inRoot bool
		value  strings.Builder
		hasVal bool
	)
	for {
		tok, err := d.RawToken()
		if err != nil {
			// What was complete before the error stands.
			if inRoot || depth > 0 {
				return nil
			}
			return items
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			switch {
			case depth == 1:
				inRoot = strings.EqualFold(t.Name.Local, "GDALMetadata")
				if !inRoot {
					return nil
				}
			case depth == 2 && strings.EqualFold(t.Name.Local, "Item"):
				cur = &MetadataItem{Sample: -1}
				hasName := false
				for _, a := range t.Attr {
					switch strings.ToLower(a.Name.Local) {
					case "name":
						cur.Name = a.Value
						hasName = true
					case "sample":
						n, err := strconv.Atoi(strings.TrimSpace(a.Value))
						if err != nil {
							n = 0
						}
						cur.Sample = n
					case "role":
						cur.Role = a.Value
					case "domain":
						cur.Domain = a.Value
					}
				}
				if !hasName {
					cur = nil
				}
				value.Reset()
				hasVal = false
			}
		case xml.CharData:
			if cur != nil && depth == 2 {
				value.Write(t)
				hasVal = true
			}
		case xml.EndElement:
			if depth == 2 && cur != nil {
				if hasVal && cur.Sample >= -1 && cur.Sample <= 65534 {
					cur.Value = unescapeXML(value.String())
					items = append(items, *cur)
				}
				cur = nil
			}
			depth--
			if depth <= 0 {
				return items
			}
		}
	}
}

// unescapeXML undoes the second level of escaping GDAL gives metadata values:
// the five named entities and numeric character references, whose code points it
// writes as UTF-8, as GDAL does.
func unescapeXML(s string) string {
	if !strings.Contains(s, "&") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] != '&' {
			b.WriteByte(s[i])
			i++
			continue
		}
		rest := s[i:]
		switch {
		case strings.HasPrefix(rest, "&lt;"):
			b.WriteByte('<')
			i += 4
		case strings.HasPrefix(rest, "&gt;"):
			b.WriteByte('>')
			i += 4
		case strings.HasPrefix(rest, "&amp;"):
			b.WriteByte('&')
			i += 5
		case strings.HasPrefix(rest, "&apos;"):
			b.WriteByte('\'')
			i += 6
		case strings.HasPrefix(rest, "&quot;"):
			b.WriteByte('"')
			i += 6
		case strings.HasPrefix(rest, "&#x") || strings.HasPrefix(rest, "&#X"):
			j := i + 3
			var v int64
			for j < len(s) && j < i+11 && isHex(s[j]) {
				v = 16*v + int64(hexVal(s[j]))
				j++
			}
			if j < len(s) && s[j] == ';' {
				j++
			}
			writeCodePoint(&b, v)
			i = j
		case strings.HasPrefix(rest, "&#"):
			j := i + 2
			var v int64
			for j < len(s) && j < i+12 && s[j] >= '0' && s[j] <= '9' {
				v = 10*v + int64(s[j]-'0')
				j++
			}
			if j < len(s) && s[j] == ';' {
				j++
			}
			writeCodePoint(&b, v)
			i = j
		default:
			// GDAL copies an unknown entity's '&' through.
			b.WriteByte('&')
			i++
		}
	}
	return b.String()
}

// writeCodePoint writes a numeric character reference's code point as UTF-8, as
// GDAL does. GDAL writes nothing for 0 and U+FFFD for a value past U+10FFFF. A
// surrogate, which GDAL writes as three bytes that are not UTF-8, is U+FFFD too.
func writeCodePoint(b *strings.Builder, v int64) {
	switch {
	case v == 0:
	case v > utf8.MaxRune || !utf8.ValidRune(rune(v)):
		b.WriteRune(utf8.RuneError)
	default:
		b.WriteRune(rune(v))
	}
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func hexVal(c byte) int {
	switch {
	case c >= 'a':
		return int(c-'a') + 10
	case c >= 'A':
		return int(c-'A') + 10
	}
	return int(c - '0')
}

func (img *Image) gdalMeta() *gdalMetadata {
	img.metaOnce.Do(func() {
		img.meta = &gdalMetadata{}
		if t, ok := img.tag(TagGDALMetadata); ok {
			m := img.meta
			m.items = parseGDALMetadata(t.Text())
			m.byBand = make([]int32, len(m.items))
			for i := range m.byBand {
				m.byBand[i] = int32(i)
			}
			slices.SortFunc(m.byBand, func(a, b int32) int {
				return cmp.Or(cmp.Compare(m.items[a].Sample, m.items[b].Sample), cmp.Compare(a, b))
			})
		}
	})
	return img.meta
}

// MetadataItems returns the items of the GDAL_METADATA tag in file order. The
// slice is the image's own, and callers must not change it.
func (img *Image) MetadataItems() []MetadataItem { return img.gdalMeta().items }

// baselineTextTags lists the baseline tags GDAL shows as metadata.
var baselineTextTags = []struct {
	id   uint16
	name string
}{
	{269, "TIFFTAG_DOCUMENTNAME"},
	{270, "TIFFTAG_IMAGEDESCRIPTION"},
	{305, "TIFFTAG_SOFTWARE"},
	{306, "TIFFTAG_DATETIME"},
	{315, "TIFFTAG_ARTIST"},
	{316, "TIFFTAG_HOSTCOMPUTER"},
	{33432, "TIFFTAG_COPYRIGHT"},
}

// Metadata returns the dataset metadata GDAL reports for a domain ("" for the
// default one). The default domain also holds AREA_OR_POINT, if the file has
// GTRasterTypeGeoKey, and the baseline tags GDAL shows as items, such as
// TIFFTAG_SOFTWARE.
func (img *Image) Metadata(domain string) map[string]string {
	out := map[string]string{}
	if domain == "" {
		for _, t := range baselineTextTags {
			if tag, ok := img.tag(t.id); ok {
				out[t.name] = tag.Text()
			}
		}
		for _, r := range []struct {
			id   uint16
			name string
		}{{282, "TIFFTAG_XRESOLUTION"}, {283, "TIFFTAG_YRESOLUTION"}} {
			if tag, ok := img.tag(r.id); ok {
				if v := tag.Floats(); len(v) > 0 {
					out[r.name] = formatG(v[0])
				}
			}
		}
		if tag, ok := img.tag(296); ok {
			if v := tag.Uints(); len(v) > 0 {
				name := fmt.Sprint(v[0])
				switch v[0] {
				case 1:
					name = "1 (unitless)"
				case 2:
					name = "2 (pixels/inch)"
				case 3:
					name = "3 (pixels/cm)"
				}
				out["TIFFTAG_RESOLUTIONUNIT"] = name
			}
		}
		// GDAL reports the item only for a file that has the raster type key,
		// and reports Area for every value of it but PixelIsPoint.
		if _, ok := img.GeoKeys().Short(geokeys.GTRasterType); ok && img.Base() == img {
			if img.PixelIsPoint() {
				out["AREA_OR_POINT"] = "Point"
			} else {
				out["AREA_OR_POINT"] = "Area"
			}
		}
	}
	for it := range img.gdalMeta().of(-1) {
		if strings.EqualFold(it.Domain, domain) {
			out[it.Name] = it.Value
		}
	}
	return out
}

// bandRole returns the value of a band's item with a role.
func (img *Image) bandRole(band int, role string) (string, bool) {
	for it := range img.Base().gdalMeta().of(band) {
		if strings.EqualFold(it.Role, role) {
			return it.Value, true
		}
	}
	return "", false
}

// BandMetadata returns the metadata of one band (0-based) for a domain ("" for
// the default one), without the items that have a role.
func (img *Image) BandMetadata(band int, domain string) map[string]string {
	out := map[string]string{}
	for it := range img.Base().gdalMeta().of(band) {
		if strings.EqualFold(it.Domain, domain) {
			switch strings.ToLower(it.Role) {
			case "scale", "offset", "unittype", "description", "colorinterp":
				continue
			}
			out[it.Name] = it.Value
		}
	}
	return out
}

// Scale returns a band's scale: the item with role "scale" in GDAL's metadata, or the
// Z value of ModelPixelScale, where GDAL keeps it for one band with a vertical CRS.
func (img *Image) Scale(band int) (float64, bool) {
	if v, _, ok := img.verticalScale(); ok && band == 0 {
		return v, true
	}
	s, ok := img.bandRole(band, "scale")
	if !ok {
		return 0, false
	}
	return parseFloatPrefix(s), true
}

// Offset returns a band's offset: the item with role "offset" in GDAL's metadata, or
// the Z value of ModelTiepoint if Scale is that of ModelPixelScale.
func (img *Image) Offset(band int) (float64, bool) {
	if _, v, ok := img.verticalScale(); ok && band == 0 {
		return v, true
	}
	s, ok := img.bandRole(band, "offset")
	if !ok {
		return 0, false
	}
	return parseFloatPrefix(s), true
}

// Unit returns a band's unit, the item with role "unittype" in GDAL's metadata.
func (img *Image) Unit(band int) string {
	s, _ := img.bandRole(band, "unittype")
	return s
}

// ColorInterp returns a band's colour interpretation where the file states one, the
// item with role "colorinterp" in GDAL's metadata: "" means the Photometric tag
// implies it.
func (img *Image) ColorInterp(band int) string {
	s, _ := img.bandRole(band, "colorinterp")
	return s
}

// Description returns a band's description, the item with role "description" in
// GDAL's metadata.
func (img *Image) Description(band int) string {
	s, _ := img.bandRole(band, "description")
	return s
}

// formatG formats a value as printf's %.8g does, as GDAL does for the baseline
// resolution tags.
func formatG(v float64) string {
	return strconv.FormatFloat(v, 'g', 8, 64)
}

// parseFloatPrefix parses a number the way GDAL's CPLAtofM does: the longest
// prefix that is one, after leading space, or 0. It knows "nan", "inf" and the
// Windows forms.
func parseFloatPrefix(s string) float64 {
	s = strings.TrimLeft(s, " \t\r\n")
	if s == "" {
		return 0
	}
	lower := strings.ToLower(s)
	neg := false
	body := lower
	if strings.HasPrefix(body, "-") {
		neg = true
		body = body[1:]
	} else if strings.HasPrefix(body, "+") {
		body = body[1:]
	}
	switch {
	case strings.HasPrefix(body, "nan"), strings.HasPrefix(body, "1.#qnan"), strings.HasPrefix(body, "1.#snan"), strings.HasPrefix(body, "1.#ind"):
		// C's quiet NaN, not Go's math.NaN, whose bits differ: a block that
		// was never written reads as these bits.
		if neg {
			return math.Float64frombits(0xfff8000000000000)
		}
		return math.Float64frombits(0x7ff8000000000000)
	case strings.HasPrefix(body, "inf"), strings.HasPrefix(body, "1.#inf"):
		if neg {
			return math.Inf(-1)
		}
		return math.Inf(1)
	}
	// The longest prefix of the form digits[.digits][e[sign]digits]. CPLAtofM
	// also takes a comma as the decimal point.
	end, digits, dot := 0, 0, false
	if lower[0] == '-' || lower[0] == '+' {
		end = 1
	}
	i := end
	for ; i < len(lower); i++ {
		c := lower[i]
		if c >= '0' && c <= '9' {
			digits++
			end = i + 1
		} else if (c == '.' || c == ',') && !dot {
			dot = true
			if digits > 0 {
				end = i + 1
			}
		} else {
			break
		}
	}
	if digits == 0 {
		return 0
	}
	if i < len(lower) && lower[i] == 'e' {
		j := i + 1
		if j < len(lower) && (lower[j] == '-' || lower[j] == '+') {
			j++
		}
		k := j
		for k < len(lower) && lower[k] >= '0' && lower[k] <= '9' {
			k++
		}
		if k > j {
			end = k
		}
	}
	v, err := strconv.ParseFloat(strings.ReplaceAll(lower[:end], ",", "."), 64)
	if err != nil {
		// Out of range gives ±Inf or 0, as strtod does; v already holds it.
		if ne, ok := err.(*strconv.NumError); !ok || ne.Err != strconv.ErrRange {
			return 0
		}
	}
	return v
}

// parseInt64Prefix parses a nodata value for an int64 image, as GDAL does.
func parseInt64Prefix(s string) int64 {
	s = strings.TrimSpace(s)
	if v, err := strconv.ParseInt(s, 10, 64); err == nil {
		return v
	}
	f := parseFloatPrefix(s)
	switch {
	case f != f:
		return 0
	case f >= math.MaxInt64:
		return math.MaxInt64
	case f <= math.MinInt64:
		return math.MinInt64
	}
	return int64(f)
}

// parseUint64Prefix parses a nodata value for a uint64 image, as GDAL does.
func parseUint64Prefix(s string) uint64 {
	s = strings.TrimSpace(s)
	if v, err := strconv.ParseUint(s, 10, 64); err == nil {
		return v
	}
	f := parseFloatPrefix(s)
	switch {
	case f != f || f <= 0:
		return 0
	case f >= math.MaxUint64:
		return math.MaxUint64
	}
	return uint64(f)
}
