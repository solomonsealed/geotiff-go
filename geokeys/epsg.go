package geokeys

import (
	"bufio"
	"bytes"
	"compress/gzip"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Version is a GeoTIFF version, which sets the keys GDAL writes for a CRS.
type Version int

const (
	// V10 is GeoTIFF 1.0, GDAL's default for a 2-D CRS.
	V10 Version = iota
	// V11 is GeoTIFF 1.1 (OGC 19-008r4).
	V11
)

// ErrUnknownEPSG is returned by ForEPSG for a code that isn't in the table.
var ErrUnknownEPSG = errors.New("geokeys: EPSG code not in the table")

// epsgTable holds, gzipped, the GeoKeys GDAL writes for each EPSG code, generated
// by consistency/gen_epsg.py. It holds the keys only, not CRS definitions: a CRS
// object is geozarr-go's job.
//
//go:embed epsg.txt.gz
var epsgTable []byte

// ForEPSG returns the directory GDAL writes for an EPSG code: the model and raster
// types, the CRS's code, its citations and its units. The table covers every code
// PROJ knows as a CRS that GDAL can write to a GeoTIFF. A code outside it gives
// ErrUnknownEPSG; a caller with a CRS the table doesn't know can build a Directory
// itself.
func ForEPSG(code int, v Version) (*Directory, error) {
	prefix := strconv.Itoa(code) + "\t"
	var found string
	err := scanEPSG(func(line string) bool {
		if strings.HasPrefix(line, prefix) {
			found = line
			return false
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	if found == "" {
		return nil, fmt.Errorf("%w: %d", ErrUnknownEPSG, code)
	}
	return parseEPSGLine(found, v)
}

// EPSGCodes returns the codes in the table, ascending.
func EPSGCodes() ([]int, error) {
	var out []int
	err := scanEPSG(func(line string) bool {
		s, _, _ := strings.Cut(line, "\t")
		n, err := strconv.Atoi(s)
		if err == nil {
			out = append(out, n)
		}
		return true
	})
	return out, err
}

// scanEPSG calls f for each line of the table until f returns false. It holds one
// line in memory, not the table.
func scanEPSG(f func(line string) bool) error {
	z, err := gzip.NewReader(bytes.NewReader(epsgTable))
	if err != nil {
		return err
	}
	r := bufio.NewReaderSize(z, 1<<16)
	for {
		line, err := r.ReadString('\n')
		if err == io.EOF && line == "" {
			return nil
		}
		if err != nil && err != io.EOF {
			return err
		}
		if !f(strings.TrimRight(line, "\n")) {
			return nil
		}
	}
}

func parseEPSGLine(line string, v Version) (*Directory, error) {
	f := strings.Split(line, "\t")
	if len(f) != 7 {
		return nil, fmt.Errorf("geokeys: bad line in the EPSG table: %q", line)
	}
	dirText, doubleText, ascii := f[1], f[2], f[3]
	if v == V11 {
		if f[4] != "" {
			dirText, doubleText, ascii = f[4], f[5], f[6]
		} else {
			dir, err := parseShorts(f[1])
			if err != nil {
				return nil, err
			}
			out := []uint16{1, 1, 1, 0}
			for i := 4; i+4 <= len(dir); i += 4 {
				switch dir[i] {
				case GTModelType, GTRasterType, GeodeticCRS, ProjectedCRS:
					out = append(out, dir[i:i+4]...)
					out[3]++
				}
			}
			return Parse(out, nil, "")
		}
	}
	dir, err := parseShorts(dirText)
	if err != nil {
		return nil, err
	}
	var doubles []float64
	if doubleText != "" {
		for _, s := range strings.Split(doubleText, ",") {
			d, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return nil, err
			}
			doubles = append(doubles, d)
		}
	}
	return Parse(dir, doubles, ascii)
}

func parseShorts(s string) ([]uint16, error) {
	parts := strings.Split(s, ",")
	out := make([]uint16, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, err
		}
		out[i] = uint16(n)
	}
	return out, nil
}
