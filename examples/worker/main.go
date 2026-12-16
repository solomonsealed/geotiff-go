//go:build js && wasm

// A Cloudflare Worker that reads a COG from an R2 bucket with ranged gets, using
// geotiff-go through a small zarr.Store on the R2 binding. It is the smallest proof
// that the reader works in a Worker. Try it without an account:
//
//	./build.sh
//	npx wrangler r2 object put cogs/dem.tif --file=dem.tif --local
//	npx wrangler dev --local
//	curl 'localhost:8787/info?key=dem.tif'
//	curl 'localhost:8787/read?key=dem.tif&window=0,0,256,256'
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"syscall/js"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/icechunk-go/cfworker"
	zarr "github.com/solomonsealed/zarr-go"
)

// r2Store is a zarr.Store on an R2 bucket binding.
type r2Store struct {
	bucket js.Value
	gets   int
}

func (s *r2Store) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	s.gets++
	opts := map[string]any{}
	switch {
	case r.IsFull():
	case r.Offset < 0:
		opts["range"] = map[string]any{"suffix": -r.Offset}
	case r.Length == 0:
		opts["range"] = map[string]any{"offset": r.Offset}
	default:
		opts["range"] = map[string]any{"offset": r.Offset, "length": r.Length}
	}
	obj, err := cfworker.Await(ctx, s.bucket.Call("get", key, js.ValueOf(opts)))
	if err != nil {
		return nil, false, err
	}
	if obj.IsNull() || obj.IsUndefined() {
		return nil, false, nil
	}
	buf, err := cfworker.Await(ctx, obj.Call("arrayBuffer"))
	if err != nil {
		return nil, true, err
	}
	u8 := js.Global().Get("Uint8Array").New(buf)
	out := make([]byte, u8.Length())
	js.CopyBytesToGo(out, u8)
	return out, true, nil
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
		n, err := strconv.Atoi(p)
		if err != nil {
			return geotiff.Window{}, err
		}
		v[i] = n
	}
	return geotiff.Window{Col: v[0], Row: v[1], Width: v[2], Height: v[3]}, nil
}

func handle(ctx context.Context, r *cfworker.Request) (*cfworker.Response, error) {
	u := r.URL
	key := u.Query().Get("key")
	st := &r2Store{bucket: r.Env.Binding("COGS")}
	f, err := geotiff.Open(ctx, st, key, nil)
	if err != nil {
		return nil, err
	}
	img := f.Main()
	out := map[string]any{
		"width": img.Width(), "height": img.Height(), "bands": img.Bands(), "data_type": img.DataType(),
		"overviews": len(img.Overviews()), "open_gets": st.gets, "structural": f.Structural(),
	}
	if code, ok := img.EPSG(); ok {
		out["epsg"] = code
	}
	if u.Path == "/read" {
		win, err := parseWindow(u.Query().Get("window"))
		if err != nil {
			return nil, err
		}
		nd, err := img.Read(ctx, win, nil)
		if err != nil {
			return nil, err
		}
		out["shape"] = nd.Shape
		out["bytes"] = len(nd.Data)
		out["checksum"] = fnv(nd.Data)
		out["gets"] = st.gets
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		out["go_sys_mib"] = m.Sys >> 20
	}
	body, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return &cfworker.Response{Status: 200, Header: map[string]string{"content-type": "application/json"}, Body: body}, nil
}

// fnv is a small checksum, so that a test can compare pixels without moving them.
func fnv(b []byte) string {
	h := uint64(14695981039346656037)
	for _, c := range b {
		h = (h ^ uint64(c)) * 1099511628211
	}
	return strconv.FormatUint(h, 16)
}

func main() {
	cfworker.Serve(func(ctx context.Context, r *cfworker.Request) (*cfworker.Response, error) {
		resp, err := handle(ctx, r)
		if err != nil {
			return &cfworker.Response{Status: 500, Body: []byte(err.Error())}, nil
		}
		return resp, nil
	})
}
