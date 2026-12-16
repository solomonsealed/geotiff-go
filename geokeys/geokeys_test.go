package geokeys

import (
	"errors"
	"slices"
	"testing"
)

func TestForEPSG(t *testing.T) {
	d, err := ForEPSG(32610, V10)
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := d.EPSG(); !ok || c != 32610 {
		t.Errorf("EPSG = %d, %v", c, ok)
	}
	if s, _ := d.ASCII(GTCitation); s != "WGS 84 / UTM zone 10N" {
		t.Errorf("citation %q", s)
	}
	if s, _ := d.ASCII(GeogCitation); s != "WGS 84" {
		t.Errorf("geographic citation %q", s)
	}
	dir, doubles, ascii := d.Encode()
	want := []uint16{1, 1, 0, 7, 1024, 0, 1, 1, 1025, 0, 1, 1, 1026, 34737, 22, 0, 2049, 34737, 7, 22, 2054, 0, 1, 9102, 3072, 0, 1, 32610, 3076, 0, 1, 9001}
	if !slices.Equal(dir, want) || doubles != nil || ascii != "WGS 84 / UTM zone 10N|WGS 84|" {
		t.Errorf("Encode = %v %v %q", dir, doubles, ascii)
	}

	d, err = ForEPSG(4326, V10)
	if err != nil {
		t.Fatal(err)
	}
	_, doubles, _ = d.Encode()
	// GDAL's order: the inverse flattening first.
	if !slices.Equal(doubles, []float64{298.257223563, 6378137}) {
		t.Errorf("doubles %v", doubles)
	}
	if v, _ := d.Double(EllipsoidSemiMajorAxis); v != 6378137 {
		t.Errorf("semi-major %v", v)
	}

	d, err = ForEPSG(32610, V11)
	if err != nil {
		t.Fatal(err)
	}
	if d.Minor != 1 || len(d.Keys) != 3 {
		t.Errorf("1.1 keys: %+v", d)
	}
	if _, err := ForEPSG(1, V10); !errors.Is(err, ErrUnknownEPSG) {
		t.Errorf("got %v", err)
	}
}

func TestEPSGCodes(t *testing.T) {
	codes, err := EPSGCodes()
	if err != nil {
		t.Fatal(err)
	}
	if len(codes) < 7000 || !slices.IsSorted(codes) {
		t.Errorf("%d codes", len(codes))
	}
}

func TestParseRefusesBadDirectories(t *testing.T) {
	for _, dir := range [][]uint16{
		{},
		{1, 1, 0},
		{1, 1, 0, 2, 1024, 0, 1, 1},
		{1, 1, 0, 1, 1024, TagASCII, 5, 0},
		{1, 1, 0, 1, 1024, TagDoubles, 1, 0},
		{1, 1, 0, 1, 1024, TagDirectory, 100, 0},
		{1, 1, 0, 1, 1024, 999, 1, 0},
	} {
		if _, err := Parse(dir, nil, ""); err == nil {
			t.Errorf("no error for %v", dir)
		}
	}
}

func TestRoundTrip(t *testing.T) {
	d := &Directory{Version: 1, Revision: 1, Keys: []Key{
		{ID: ProjectedCRS, Short: []uint16{UserDefined}},
		{ID: GTCitation, ASCII: "my crs", IsASCII: true},
		{ID: ProjFalseEasting, Doubles: []float64{500000}},
		{ID: GTModelType, Short: []uint16{ModelProjected}},
		{ID: 5000, Short: []uint16{1, 2, 3}},
	}}
	dir, doubles, ascii := d.Encode()
	got, err := Parse(dir, doubles, ascii)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := got.Short(GTModelType); !ok || v != ModelProjected {
		t.Errorf("model %v", v)
	}
	if s, _ := got.ASCII(GTCitation); s != "my crs" {
		t.Errorf("citation %q", s)
	}
	if v, _ := got.Double(ProjFalseEasting); v != 500000 {
		t.Errorf("false easting %v", v)
	}
	if k, _ := got.Get(5000); !slices.Equal(k.Short, []uint16{1, 2, 3}) {
		t.Errorf("short array %v", k.Short)
	}
	if _, ok := got.EPSG(); ok {
		t.Error("a user-defined CRS has an EPSG code")
	}
	c := got.CRS()
	if c.Model != ModelProjected || c.ProjectedCRS != UserDefined || c.Citation != "my crs" || c.Parameters[ProjFalseEasting] != 500000 {
		t.Errorf("CRS %+v", c)
	}
}

func TestNames(t *testing.T) {
	for _, c := range []struct {
		id       uint16
		v11, v10 string
	}{
		{GeodeticCRS, "GeodeticCRSGeoKey", "GeographicTypeGeoKey"},
		{ProjectedCRS, "ProjectedCRSGeoKey", "ProjectedCSTypeGeoKey"},
		{GTModelType, "GTModelTypeGeoKey", "GTModelTypeGeoKey"},
		{ProjMethod, "ProjMethodGeoKey", "ProjCoordTransGeoKey"},
		{9999, "GeoKey9999", "GeoKey9999"},
	} {
		if Name(c.id) != c.v11 || Name10(c.id) != c.v10 {
			t.Errorf("%d: %s, %s", c.id, Name(c.id), Name10(c.id))
		}
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte{1, 0, 1, 0, 0, 0, 1, 0, 0, 4, 0, 0, 1, 0, 1, 0}, []byte{0, 0, 0, 0, 0, 0, 0, 0}, "a|b|")
	f.Fuzz(func(t *testing.T, dirBytes, doubleBytes []byte, ascii string) {
		dir := make([]uint16, len(dirBytes)/2)
		for i := range dir {
			dir[i] = uint16(dirBytes[2*i]) | uint16(dirBytes[2*i+1])<<8
		}
		doubles := make([]float64, len(doubleBytes)/8)
		d, err := Parse(dir, doubles, ascii)
		if err != nil {
			return
		}
		d.EPSG()
		d.CRS()
		d.PixelIsPoint()
		d.Encode()
	})
}
