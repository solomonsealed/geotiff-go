// Package geotiff reads classic TIFF and BigTIFF files in both byte orders from
// any zarr-go Store: local files, HTTP, S3, R2 and the Workers bindings. It reads
// tiled and stripped images, every image in a file (overviews and masks), the
// data types GDAL writes for rasters, chunky and planar layouts, the codecs in
// the codec package, predictors 2 and 3, GeoKeys, and GDAL's nodata and metadata
// tags.
//
// A reader makes few requests. Open fetches one prefix of the file, which holds
// every IFD of a file with GDAL's COG layout. A window read fetches only the
// tiles it touches, and only the window's rows of uncompressed ones, merging
// nearby ones into one request. A malformed file gives an error, never a panic or
// an allocation past the limits in Limits.
//
// Writing is in the cog package.
package geotiff

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"runtime"
	"strings"

	"github.com/solomonsealed/geotiff-go/codec"
	zarr "github.com/solomonsealed/zarr-go"
)

var (
	// ErrNotTIFF is returned by Open for data that is not a TIFF file.
	ErrNotTIFF = errors.New("geotiff: not a TIFF file")
	// ErrUnsupported is returned for valid TIFF features this package cannot
	// read or write, such as JPEG compression. It is the same error as
	// codec.ErrUnsupported.
	ErrUnsupported = codec.ErrUnsupported
	// ErrCorrupt is returned for data that breaks the format. It is the same
	// error as codec.ErrCorrupt.
	ErrCorrupt = codec.ErrCorrupt
	// ErrLimit is returned when a file or a read goes past a limit in Limits.
	ErrLimit = errors.New("geotiff: limit exceeded")
)

// Options configures Open. The zero value, or a nil pointer, gives the defaults.
type Options struct {
	// PrefixSize is how many bytes Open fetches first. The default is 16 KiB.
	PrefixSize int
	// Concurrency is the default limit on tiles fetched and decoded at once
	// by a read. The default is GOMAXPROCS, which is 1 in a Worker.
	Concurrency int
	// MaxGap and MaxSpan control how a read merges tiles into one request:
	// two tiles share a request if at most MaxGap bytes lie between them and
	// the request stays within MaxSpan bytes, or holds only one tile. The
	// defaults are 1 MiB and 16 MiB, as in zarr-go's sharding codec.
	MaxGap, MaxSpan int64
	// Limits bounds what a file can make a reader do.
	Limits Limits
}

// Limits bounds what a file can make a reader do, since a Worker may read URLs
// its users give it. A zero field takes its default. An allocation Go can't satisfy
// in WebAssembly kills the runtime rather than returning an error, so the defaults
// there fit a Worker's 128 MB.
type Limits struct {
	// MaxIFDs is the most images a file may have. The default is 1024.
	MaxIFDs int
	// MaxTags is the most tags one IFD may have. The default is 4096.
	MaxTags int
	// MaxTagBytes is the most bytes of tag values a file may hold, leaving
	// out the block offset and byte count arrays. The default is 64 MiB, or
	// 4 MiB in WebAssembly. The bytes Open reads between two values to fetch
	// them in one request count too.
	MaxTagBytes int64
	// MaxRequests is the most requests Open may make of the store. The
	// default is 4096. A file with GDAL's COG layout takes one.
	MaxRequests int
	// MaxBlockArrayBytes is the most memory the block offsets and byte counts
	// of one image may take, at 16 bytes per block. The default is 256 MiB,
	// which is 16 million tiles, or 16 MiB in WebAssembly, which is a million.
	MaxBlockArrayBytes int64
	// MaxBlockBytes is the largest decoded tile or strip. Of an uncompressed
	// one, only the rows of the window are read and count. The tiles of one
	// request are decoded at once only as far as they fit in it together. The
	// default is 1 GiB, or 32 MiB in WebAssembly.
	MaxBlockBytes int64
	// MaxDecodedBytes is the largest result of one read. The default is
	// 4 GiB, or 64 MiB in WebAssembly.
	MaxDecodedBytes int64
}

func (l Limits) withDefaults() Limits {
	wasm := runtime.GOARCH == "wasm"
	pick := func(native, small int64) int64 {
		if wasm {
			return small
		}
		return native
	}
	if l.MaxIFDs <= 0 {
		l.MaxIFDs = 1024
	}
	if l.MaxTags <= 0 {
		l.MaxTags = 4096
	}
	if l.MaxTagBytes <= 0 {
		l.MaxTagBytes = pick(64<<20, 4<<20)
	}
	if l.MaxRequests <= 0 {
		l.MaxRequests = 4096
	}
	if l.MaxBlockArrayBytes <= 0 {
		l.MaxBlockArrayBytes = pick(256<<20, 16<<20)
	}
	if l.MaxBlockBytes <= 0 {
		l.MaxBlockBytes = pick(1<<30, 32<<20)
	}
	if l.MaxDecodedBytes <= 0 {
		l.MaxDecodedBytes = pick(4<<30, 64<<20)
	}
	return l
}

func (o *Options) withDefaults() Options {
	var out Options
	if o != nil {
		out = *o
	}
	if out.PrefixSize <= 0 {
		out.PrefixSize = 16 << 10
	}
	if out.Concurrency <= 0 {
		out.Concurrency = runtime.GOMAXPROCS(0)
	}
	if out.MaxGap <= 0 {
		out.MaxGap = 1 << 20
	}
	if out.MaxSpan <= 0 {
		out.MaxSpan = 16 << 20
	}
	out.Limits = out.Limits.withDefaults()
	return out
}

// File is an open TIFF file. It holds no system resources, so it needs no
// closing, and it is safe for concurrent use.
type File struct {
	store zarr.Store
	key   string
	opts  Options

	order   binary.ByteOrder
	big     bool
	first   int64
	ghost   map[string]string
	ghostOK bool

	images   []*Image
	warnings []string

	// segments holds the bytes already fetched by Open.
	segments []segment
	tagBytes int64
}

type segment struct {
	off  int64
	data []byte
}

// bytes returns the n bytes at off of the file, if the segment has them.
func (s segment) bytes(off, n int64) ([]byte, bool) {
	if off < s.off || off+n > s.off+int64(len(s.data)) {
		return nil, false
	}
	return s.data[off-s.off:][:n], true
}

// Open reads the structure of the TIFF file at key in st: its header and every
// IFD, but not the block offset arrays or any tile. A nil opts takes the
// defaults.
//
// Open guesses how much to read, and its guess can run past the end of the
// file. The store has to refuse that with a *zarr.RangeError, as zarr-go's
// stores do, or return the bytes there are. Any other error from the store is
// returned.
//
// As in GDAL, only the first IFD has to be valid. A later IFD that is broken,
// lies past the end of the file or repeats an earlier one ends the chain, and
// Warnings says so. A read that fails is an error wherever it is, and so is
// needing more requests than Limits.MaxRequests.
func Open(ctx context.Context, st zarr.Store, key string, opts *Options) (*File, error) {
	f := &File{key: key, opts: opts.withDefaults()}
	b := &budget{Store: st, limit: f.opts.Limits.MaxRequests}
	f.store = b
	prefix, err := f.fetchUpTo(ctx, 0, int64(f.opts.PrefixSize), 8)
	if err != nil {
		return nil, err
	}
	f.segments = append(f.segments, segment{0, prefix})
	if err := f.parseHeader(prefix); err != nil {
		return nil, err
	}
	f.parseGhost(prefix)
	err = f.readChain(ctx)
	// A refused request fails Open even where it only ended the chain.
	if b.err != nil {
		return nil, b.err
	}
	if err != nil {
		return nil, err
	}
	// Reads are not counted. Only the prefix stays: it may also hold the
	// block arrays.
	f.store = st
	f.segments = f.segments[:1]
	return f, nil
}

// budget is the store Open reads through: it refuses requests past
// Limits.MaxRequests with ErrLimit.
type budget struct {
	zarr.Store
	limit, made int
	err         error
}

func (b *budget) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	if b.made >= b.limit {
		if b.err == nil {
			b.err = fmt.Errorf("%w: opening %q takes more than %d requests", ErrLimit, key, b.limit)
		}
		return nil, false, b.err
	}
	b.made++
	return b.Store.Get(ctx, key, r)
}

// Key returns the key the file was opened from.
func (f *File) Key() string { return f.key }

// BigTIFF reports whether the file is a BigTIFF.
func (f *File) BigTIFF() bool { return f.big }

// ByteOrder returns the file's byte order.
func (f *File) ByteOrder() binary.ByteOrder { return f.order }

// FirstIFDOffset returns the offset of the first IFD.
func (f *File) FirstIFDOffset() int64 { return f.first }

// Structural returns the items of GDAL's ghost area, which follows the header
// in a file with GDAL's COG layout (LAYOUT, BLOCK_ORDER and so on), or nil if
// the file has none. The map is the file's own, and callers must not change it.
func (f *File) Structural() map[string]string { return f.ghost }

// Warnings lists what Open tolerated in the file.
func (f *File) Warnings() []string { return f.warnings }

// Images returns the first image in the chain and every later one that is
// neither an overview nor a mask: normally one. An overview or mask that belongs
// to no image is only in AllImages.
func (f *File) Images() []*Image {
	var out []*Image
	for _, img := range f.images {
		if img.standalone() {
			out = append(out, img)
		}
	}
	return out
}

// AllImages returns every IFD in the chain, in file order, including overviews
// and masks.
func (f *File) AllImages() []*Image { return f.images }

// Main returns the first image in the chain, which is the full-resolution image
// of a GeoTIFF.
func (f *File) Main() *Image { return f.images[0] }

// Overviews returns the overviews of img in the file's order, which in a COG is
// largest first. It is the same as img.Overviews().
func (f *File) Overviews(img *Image) []*Image { return img.overviews }

// fetchUpTo reads up to want bytes at off, and at least atLeast, for reads whose
// length is a guess. A store refuses a range that runs past the end of a file
// with a *zarr.RangeError, which gives the file's size, and this reads again once,
// to the end. A store that doesn't know the size gets the range halved down to
// atLeast. Any other error is returned at once.
func (f *File) fetchUpTo(ctx context.Context, off, want, atLeast int64) ([]byte, error) {
	for n := want; ; {
		data, ok, err := f.store.Get(ctx, f.key, zarr.ByteRange{Offset: off, Length: n})
		if err == nil && !ok {
			return nil, fmt.Errorf("geotiff: %q: %w", f.key, fs.ErrNotExist)
		}
		if err == nil {
			return data, nil
		}
		next := int64(-1)
		var re *zarr.RangeError
		if errors.As(err, &re) {
			next = max(n/2, atLeast)
			if re.Size >= 0 {
				next = re.Size - off
			}
		}
		// A shorter range, and one that still holds what is needed, or the error.
		if next >= n || next < atLeast {
			return nil, fmt.Errorf("geotiff: reading %q: %w", f.key, err)
		}
		n = next
	}
}

// fetch reads exactly n bytes at off.
func (f *File) fetch(ctx context.Context, off, n int64) ([]byte, error) {
	if n == 0 {
		return nil, nil
	}
	if data, ok := f.cached(off, n); ok {
		return data, nil
	}
	data, ok, err := f.store.Get(ctx, f.key, zarr.ByteRange{Offset: off, Length: n})
	if err != nil {
		return nil, fmt.Errorf("geotiff: reading %d bytes at %d of %q: %w", n, off, f.key, err)
	}
	if !ok {
		return nil, fmt.Errorf("geotiff: %q: %w", f.key, fs.ErrNotExist)
	}
	if int64(len(data)) != n {
		return nil, fmt.Errorf("%w: %d bytes at %d of %q, wanted %d", ErrCorrupt, len(data), off, f.key, n)
	}
	return data, nil
}

// cached returns the n bytes at off if Open has fetched them already.
func (f *File) cached(off, n int64) ([]byte, bool) {
	for _, s := range f.segments {
		if data, ok := s.bytes(off, n); ok {
			return data, true
		}
	}
	return nil, false
}

func (f *File) parseHeader(b []byte) error {
	if len(b) < 8 {
		return ErrNotTIFF
	}
	switch {
	case b[0] == 'I' && b[1] == 'I':
		f.order = binary.LittleEndian
	case b[0] == 'M' && b[1] == 'M':
		f.order = binary.BigEndian
	default:
		return ErrNotTIFF
	}
	switch f.order.Uint16(b[2:]) {
	case 42:
		f.first = int64(f.order.Uint32(b[4:]))
	case 43:
		f.big = true
		if len(b) < 16 {
			return ErrNotTIFF
		}
		if f.order.Uint16(b[4:]) != 8 || f.order.Uint16(b[6:]) != 0 {
			return fmt.Errorf("%w: BigTIFF header with offset size %d", ErrCorrupt, f.order.Uint16(b[4:]))
		}
		first := f.order.Uint64(b[8:])
		if first > 1<<62 {
			return fmt.Errorf("%w: first IFD at %d", ErrCorrupt, first)
		}
		f.first = int64(first)
	default:
		return ErrNotTIFF
	}
	if f.first == 0 {
		return fmt.Errorf("%w: no IFD", ErrCorrupt)
	}
	return nil
}

const ghostPrefix = "GDAL_STRUCTURAL_METADATA_SIZE="

// parseGhost reads GDAL's ghost area, if the prefix holds one: a line giving its
// size, then lines of KEY=VALUE.
func (f *File) parseGhost(b []byte) {
	start := 8
	if f.big {
		start = 16
	}
	const lineLen = len(ghostPrefix) + len("000000 bytes\n")
	if len(b) < start+lineLen || string(b[start:start+len(ghostPrefix)]) != ghostPrefix {
		return
	}
	size := 0
	for _, c := range b[start+len(ghostPrefix) : start+len(ghostPrefix)+6] {
		if c < '0' || c > '9' {
			return
		}
		size = 10*size + int(c-'0')
	}
	end := min(start+lineLen+size, len(b))
	f.ghost = map[string]string{}
	for _, line := range strings.Split(string(b[start+lineLen:end]), "\n") {
		// GDAL writes the mask's line after a space that pads the line before.
		line = strings.TrimSpace(line)
		if k, v, ok := strings.Cut(line, "="); ok {
			f.ghost[k] = v
		}
	}
}
