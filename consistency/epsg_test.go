package consistency

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/solomonsealed/geotiff-go/geokeys"
)

// TestEPSGTable checks the table of GeoKeys against what GDAL writes today for every
// code in it, under both GeoTIFF versions. It compares a hash over all of them: the
// table came from GDAL, so a recording is only as good as the table, and this test
// earns its keep when run live against a new GDAL or PROJ.
func TestEPSGTable(t *testing.T) {
	o := getOracle(t)
	codes, err := geokeys.EPSGCodes()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		v    geokeys.Version
	}{{"1.0", geokeys.V10}, {"1.1", geokeys.V11}} {
		t.Run(c.name, func(t *testing.T) {
			var want struct {
				Count  int    `json:"count"`
				SHA256 string `json:"sha256"`
			}
			if err := o.call("epsg_digest", map[string]any{"version": c.name, "codes": codes}, &want); err != nil {
				t.Fatal(err)
			}
			var lines []string
			for _, code := range codes {
				d, err := geokeys.ForEPSG(code, c.v)
				if err != nil {
					t.Fatal(err)
				}
				lines = append(lines, keysLine(code, d))
			}
			sum := sha256.Sum256([]byte(strings.Join(lines, "")))
			if got := hex.EncodeToString(sum[:]); got != want.SHA256 {
				if live() {
					var gdal struct {
						Lines []string `json:"lines"`
					}
					if err := o.call("epsg_lines", map[string]any{"version": c.name, "codes": codes}, &gdal); err != nil {
						t.Fatal(err)
					}
					shown := 0
					for i := range lines {
						if i < len(gdal.Lines) && lines[i] != gdal.Lines[i] {
							t.Errorf("Go:   %sGDAL: %s", lines[i], gdal.Lines[i])
							if shown++; shown == 5 {
								break
							}
						}
					}
				}
				t.Fatalf("%d codes: the keys differ from GDAL's, which has %d", len(codes), want.Count)
			}
			summary.add(func(s *summaryCounts) { s.epsgKeys += int64(len(codes)) })
		})
	}
}

// keysLine is the form both sides hash.
func keysLine(code int, d *geokeys.Directory) string {
	dir, doubles, ascii := d.Encode()
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d\t", code)
	for i, v := range dir {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, "%d", v)
	}
	sb.WriteByte('\t')
	for i, v := range doubles {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, "%016x", math.Float64bits(v))
	}
	sb.WriteByte('\t')
	sb.WriteString(ascii)
	sb.WriteByte('\n')
	return sb.String()
}
