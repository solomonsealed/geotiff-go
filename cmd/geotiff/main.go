// Command geotiff inspects, validates, reads and writes GeoTIFFs and COGs, on local
// paths, http(s):// URLs and s3:// URLs.
//
//	geotiff info FILE
//	geotiff validate [-full[=BOOL]] [-q] FILE
//	geotiff read [-window col,row,width,height] [-ifd N] [-band N] [-o out.bin] FILE
//	geotiff translate [options] IN OUT
package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/codec"
	"github.com/solomonsealed/geotiff-go/cog"
	"github.com/solomonsealed/geotiff-go/geokeys"
	zarr "github.com/solomonsealed/zarr-go"
	"github.com/solomonsealed/zarr-go/httpstore"
)

const usage = `geotiff inspects, validates, reads and writes GeoTIFFs and COGs.

usage:
  geotiff info [-json] FILE            structure, georeferencing and metadata
  geotiff validate [-full[=BOOL]] [-q] FILE   check a COG
  geotiff read [flags] FILE            write pixels as raw little-endian samples
  geotiff translate [flags] IN OUT     write a COG

FILE is a local path, an http(s):// URL, or an s3://bucket/key URL.
Validation defaults to full checks for local files and structural checks for URLs.
Run a command with -h for its flags.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx := context.Background()
	var err error
	code := 0
	switch os.Args[1] {
	case "info":
		err = runInfo(ctx, os.Args[2:], os.Stdout)
	case "validate":
		code, err = runValidate(ctx, os.Args[2:], os.Stdout)
	case "read":
		err = runRead(ctx, os.Args[2:], os.Stdout)
	case "translate":
		err = runTranslate(ctx, os.Args[2:])
	case "-h", "-help", "--help", "help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "geotiff: unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(2)
		}
		fmt.Fprintln(os.Stderr, "geotiff:", err)
		os.Exit(1)
	}
	os.Exit(code)
}

// inputScheme returns the scheme of a supported URL, or empty for a local path.
func inputScheme(name string) string {
	scheme, _, ok := strings.Cut(name, "://")
	if ok && (scheme == "http" || scheme == "https" || scheme == "s3") {
		return scheme
	}
	return ""
}

// openStore returns a store and key for a local path or a URL.
func openStore(name string) (zarr.Store, string, error) {
	switch inputScheme(name) {
	case "http", "https":
		st, key, err := httpstore.NewObject(name, nil)
		if err != nil {
			return nil, "", err
		}
		u, _ := url.Parse(name) // NewObject validated the URL.
		if u.RawQuery != "" || u.ForceQuery {
			return st, key, nil
		}
		return &httpFileStore{HTTP: st, key: key, url: u}, key, nil
	case "s3":
		u, err := url.Parse(name)
		if err != nil {
			return nil, "", err
		}
		cfg := httpstore.S3Config{
			Bucket:          u.Host,
			Region:          os.Getenv("AWS_REGION"),
			Endpoint:        os.Getenv("AWS_ENDPOINT_URL"),
			AccessKeyID:     os.Getenv("AWS_ACCESS_KEY_ID"),
			SecretAccessKey: os.Getenv("AWS_SECRET_ACCESS_KEY"),
			SessionToken:    os.Getenv("AWS_SESSION_TOKEN"),
		}
		return httpstore.NewS3(cfg, nil), strings.TrimPrefix(u.Path, "/"), nil
	}
	dir, file := filepath.Split(name)
	if dir == "" {
		dir = "."
	}
	return zarr.NewLocalStore(dir), file, nil
}

// httpFileStore also lets validation discover external overviews and masks
// when the input URL has no query tied to that object.
type httpFileStore struct {
	*httpstore.HTTP
	key string
	url *url.URL
}

func (s *httpFileStore) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	suffix, match := strings.CutPrefix(key, s.key)
	if !match || (suffix != ".ovr" && suffix != ".msk") {
		return s.HTTP.Get(ctx, key, r)
	}
	u := *s.url
	u.RawPath = u.EscapedPath() + suffix
	u.Path += suffix
	st, _, err := httpstore.NewObject(u.String(), nil)
	if err != nil {
		return nil, false, err
	}
	return st.Get(ctx, key, r)
}

func open(ctx context.Context, name string) (*geotiff.File, error) {
	st, key, err := openStore(name)
	if err != nil {
		return nil, err
	}
	return geotiff.Open(ctx, st, key, nil)
}

func runInfo(ctx context.Context, args []string, w io.Writer) error {
	fs := flag.NewFlagSet("info", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("info needs one FILE")
	}
	f, err := open(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	info := describe(f)
	if *asJSON {
		e := json.NewEncoder(w)
		e.SetIndent("", "  ")
		return e.Encode(info)
	}
	printInfo(w, info)
	return nil
}

type imageInfo struct {
	Index        int               `json:"index"`
	Role         string            `json:"role"`
	IFDOffset    int64             `json:"ifd_offset"`
	Width        int               `json:"width"`
	Height       int               `json:"height"`
	Bands        int               `json:"bands"`
	DataType     string            `json:"data_type"`
	Bits         int               `json:"bits_per_sample"`
	Layout       string            `json:"layout"`
	BlockWidth   int               `json:"block_width"`
	BlockHeight  int               `json:"block_height"`
	Interleave   string            `json:"interleave"`
	Compression  string            `json:"compression"`
	Predictor    int               `json:"predictor,omitempty"`
	EPSG         int               `json:"epsg,omitempty"`
	Transform    *[6]float64       `json:"transform,omitempty"`
	PixelIsPoint bool              `json:"pixel_is_point,omitempty"`
	NoData       string            `json:"nodata,omitempty"`
	Metadata     map[string]string `json:"metadata,omitempty"`
	GeoKeys      []string          `json:"geokeys,omitempty"`
}

type fileInfo struct {
	BigTIFF    bool              `json:"bigtiff"`
	ByteOrder  string            `json:"byte_order"`
	Structural map[string]string `json:"gdal_structural_metadata,omitempty"`
	Images     []imageInfo       `json:"images"`
	Warnings   []string          `json:"warnings,omitempty"`
}

func describe(f *geotiff.File) fileInfo {
	info := fileInfo{BigTIFF: f.BigTIFF(), ByteOrder: f.ByteOrder().String(), Structural: f.Structural(), Warnings: f.Warnings()}
	for _, img := range f.AllImages() {
		ii := imageInfo{
			Index:       img.Index(),
			Role:        "image",
			IFDOffset:   img.IFDOffset(),
			Width:       img.Width(),
			Height:      img.Height(),
			Bands:       img.Bands(),
			DataType:    img.DataType(),
			Bits:        img.BitsPerSample(),
			Layout:      "strips",
			Interleave:  "pixel",
			Compression: codec.Name(img.Compression()),
			Predictor:   img.Predictor(),
		}
		ii.BlockWidth, ii.BlockHeight = img.TileSize()
		if img.Tiled() {
			ii.Layout = "tiles"
		}
		if img.PlanarConfig() == geotiff.PlanarPlanar {
			ii.Interleave = "band"
		}
		switch {
		case img.IsMask():
			ii.Role = "mask"
		case img.Base() != img:
			ii.Role = "overview"
		}
		if ii.Role == "image" {
			if code, ok := img.EPSG(); ok {
				ii.EPSG = code
			}
			if gt, ok := img.Transform(); ok {
				ii.Transform = &gt
			}
			ii.PixelIsPoint = img.PixelIsPoint()
			if md := img.Metadata(""); len(md) > 0 {
				ii.Metadata = md
			}
			if dir := img.GeoKeys(); dir != nil {
				for _, k := range dir.Keys {
					ii.GeoKeys = append(ii.GeoKeys, formatKey(k))
				}
			}
		}
		if s, ok := img.NoDataText(); ok {
			ii.NoData = s
		}
		info.Images = append(info.Images, ii)
	}
	return info
}

func formatKey(k geokeys.Key) string {
	name := geokeys.Name(k.ID)
	switch {
	case k.IsASCII:
		return fmt.Sprintf("%s = %q", name, k.ASCII)
	case len(k.Doubles) > 0:
		return fmt.Sprintf("%s = %v", name, k.Doubles)
	case len(k.Short) == 1:
		return fmt.Sprintf("%s = %d", name, k.Short[0])
	}
	return fmt.Sprintf("%s = %v", name, k.Short)
}

func printInfo(w io.Writer, info fileInfo) {
	kind := "classic TIFF"
	if info.BigTIFF {
		kind = "BigTIFF"
	}
	fmt.Fprintf(w, "%s, %s\n", kind, info.ByteOrder)
	if len(info.Structural) > 0 {
		fmt.Fprintf(w, "GDAL structural metadata: %v\n", info.Structural)
	}
	for _, ii := range info.Images {
		fmt.Fprintf(w, "IFD %d at %d: %s, %d x %d x %d %s, %s of %d x %d, %s interleave, %s",
			ii.Index, ii.IFDOffset, ii.Role, ii.Width, ii.Height, ii.Bands, typeName(ii), ii.Layout, ii.BlockWidth, ii.BlockHeight, ii.Interleave, ii.Compression)
		if ii.Predictor > 1 {
			fmt.Fprintf(w, ", predictor %d", ii.Predictor)
		}
		if ii.NoData != "" {
			fmt.Fprintf(w, ", nodata %s", ii.NoData)
		}
		fmt.Fprintln(w)
		if ii.EPSG != 0 {
			fmt.Fprintf(w, "  EPSG:%d\n", ii.EPSG)
		}
		if ii.Transform != nil {
			fmt.Fprintf(w, "  transform %v\n", *ii.Transform)
		}
		for _, k := range ii.GeoKeys {
			fmt.Fprintf(w, "  %s\n", k)
		}
		// By name: a map's own order changes from run to run.
		for _, k := range slices.Sorted(maps.Keys(ii.Metadata)) {
			fmt.Fprintf(w, "  %s=%s\n", k, ii.Metadata[k])
		}
	}
	for _, s := range info.Warnings {
		fmt.Fprintf(w, "warning: %s\n", s)
	}
}

func typeName(ii imageInfo) string {
	if ii.DataType != "" {
		return ii.DataType
	}
	return fmt.Sprintf("%d-bit", ii.Bits)
}

func runValidate(ctx context.Context, args []string, w io.Writer) (int, error) {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	full := fs.Bool("full", false, "check each tile's leader and trailer (default for local files, optional for URLs)")
	quiet := fs.Bool("q", false, "print nothing; only the exit status tells")
	if err := fs.Parse(args); err != nil {
		return 0, err
	}
	if fs.NArg() != 1 {
		return 0, errors.New("validate needs one FILE")
	}
	name := fs.Arg(0)
	checkTiles := inputScheme(name) == ""
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "full" {
			checkTiles = *full
		}
	})
	st, key, err := openStore(name)
	if err != nil {
		return 0, err
	}
	r, err := cog.Validate(ctx, st, key, &cog.ValidateOptions{Full: checkTiles})
	if err != nil {
		if !*quiet {
			fmt.Fprintf(w, "%s is NOT a valid cloud optimized GeoTIFF : %v\n", name, err)
		}
		return 1, nil
	}
	if !*quiet {
		if checkTiles {
			fmt.Fprintln(w, "Full validation includes per-tile checks where applicable.")
		} else {
			fmt.Fprintln(w, "Structural checks only. Use -full to enable per-tile checks.")
		}
		if len(r.Warnings) > 0 {
			fmt.Fprintln(w, "The following warnings were found:")
			for _, s := range r.Warnings {
				fmt.Fprintf(w, " - %s\n", s)
			}
			fmt.Fprintln(w)
		}
		if len(r.Errors) > 0 {
			fmt.Fprintf(w, "%s is NOT a valid cloud optimized GeoTIFF.\nThe following errors were found:\n", name)
			for _, s := range r.Errors {
				fmt.Fprintf(w, " - %s\n", s)
			}
			fmt.Fprintln(w)
		} else {
			fmt.Fprintf(w, "%s is a valid cloud optimized GeoTIFF\n", name)
			if len(r.Warnings) == 0 {
				fmt.Fprintf(w, "\nThe size of all IFD headers is %d bytes\n", r.HeadersSize())
			}
		}
	}
	if !r.Valid() {
		return 1, nil
	}
	return 0, nil
}

func parseWindow(s string) (geotiff.Window, error) {
	if s == "" {
		return geotiff.Window{}, nil
	}
	parts := strings.Split(s, ",")
	if len(parts) != 4 {
		return geotiff.Window{}, fmt.Errorf("window %q is not col,row,width,height", s)
	}
	var v [4]int
	for i, p := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			return geotiff.Window{}, fmt.Errorf("window %q: %w", s, err)
		}
		v[i] = n
	}
	return geotiff.Window{Col: v[0], Row: v[1], Width: v[2], Height: v[3]}, nil
}

func runRead(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("read", flag.ContinueOnError)
	windowFlag := fs.String("window", "", "col,row,width,height; the default is the whole image")
	ifd := fs.Int("ifd", 0, "which IFD to read")
	band := fs.Int("band", -1, "one band, 0-based; the default is all, band after band")
	outName := fs.String("o", "", "output file; the default is standard output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("read needs one FILE")
	}
	f, err := open(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	if *ifd < 0 || *ifd >= len(f.AllImages()) {
		return fmt.Errorf("no IFD %d: the file has %d", *ifd, len(f.AllImages()))
	}
	win, err := parseWindow(*windowFlag)
	if err != nil {
		return err
	}
	var opts *geotiff.ReadOptions
	if *band >= 0 {
		opts = &geotiff.ReadOptions{Bands: []int{*band}}
	}
	nd, err := f.AllImages()[*ifd].Read(ctx, win, opts)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "shape %v, %s\n", nd.Shape, nd.DataType.Name)
	if *outName == "" {
		_, err = stdout.Write(nd.Data)
		return err
	}
	out, err := createFile(*outName)
	if err != nil {
		return err
	}
	// A network file system may report only at the close that the disk is full.
	_, err = out.Write(nd.Data)
	return errors.Join(err, out.Close())
}

// createFile makes the file that read -o writes. A test replaces it, to have a file
// whose close fails.
var createFile = func(name string) (io.WriteCloser, error) { return os.Create(name) }

func runTranslate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("translate", flag.ContinueOnError)
	compress := fs.String("compress", "LZW", "NONE, LZW, DEFLATE, PACKBITS, ZSTD or LZMA")
	predictor := fs.String("predictor", "NO", "NO, YES, STANDARD or FLOATING_POINT")
	level := fs.Int("level", 0, "compression level; 0 is the codec's default")
	blockSize := fs.Int("blocksize", 512, "tile size, a multiple of 16")
	interleave := fs.String("interleave", "PIXEL", "PIXEL or BAND")
	resampling := fs.String("resampling", "", "build overviews with NEAREST, AVERAGE or MODE")
	overviewMode := fs.String("overviews", "AUTO", "AUTO, IGNORE_EXISTING, FORCE_USE_EXISTING or NONE")
	bigtiff := fs.String("bigtiff", "AUTO", "AUTO, YES or NO")
	epsg := fs.Int("epsg", 0, "write this EPSG code instead of the file's CRS")
	ignoreWarnings := fs.Bool("ignore-warnings", false, "write OUT even when IN opened with warnings")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return errors.New("translate needs IN and OUT")
	}
	f, err := open(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	for _, s := range f.Warnings() {
		fmt.Fprintln(os.Stderr, "geotiff: warning:", s)
	}
	if len(f.Warnings()) > 0 && !*ignoreWarnings {
		return errors.New("IN opened with warnings, so a copy may lack its overviews or its mask; -ignore-warnings writes it anyway")
	}
	img := f.Main()
	spec, err := cog.SpecFromImage(img)
	if err != nil {
		return err
	}
	spec.Compress = cog.Compression(strings.ToUpper(*compress))
	spec.Predictor = cog.Predictor(strings.ToUpper(*predictor))
	spec.Level = *level
	spec.BlockSize = *blockSize
	spec.Interleave = cog.Interleave(strings.ToUpper(*interleave))
	spec.Overviews.Resampling = cog.Resampling(strings.ToUpper(*resampling))
	spec.Overviews.Mode = cog.OverviewMode(strings.ToUpper(*overviewMode))
	switch strings.ToUpper(*bigtiff) {
	case "AUTO":
	case "YES":
		spec.BigTIFF = cog.Yes
	case "NO":
		spec.BigTIFF = cog.No
	default:
		return fmt.Errorf("bigtiff %q is not AUTO, YES or NO", *bigtiff)
	}
	if *epsg != 0 {
		spec.EPSG = *epsg
		spec.GeoKeys = nil
	}
	return replaceFile(fs.Arg(1), func(out *os.File) error {
		return cog.Write(ctx, cog.NewFileOutput(out), spec, cog.NewImageSource(img))
	})
}

// replaceFile puts what write writes at path, once all of it is written. The file is
// made beside path and renamed over it, so until write has succeeded, and after it
// has failed, whatever was at path is as it was, even when write is reading from it.
// A symbolic link at path is followed. A device is written in place.
func replaceFile(path string, write func(*os.File) error) error {
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
	}
	old, err := os.Stat(path)
	if err == nil && !old.Mode().IsRegular() {
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		return errors.Join(write(f), f.Close())
	}
	f, err := os.OpenFile(path+"."+rand.Text()+".tmp", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return err
	}
	if old != nil {
		err = f.Chmod(old.Mode().Perm())
	}
	if err == nil {
		err = write(f)
	}
	if err = errors.Join(err, f.Close()); err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}
