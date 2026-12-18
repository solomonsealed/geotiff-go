package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
	zarr "github.com/solomonsealed/zarr-go"
)

func TestValidateModeDefaultsAndOverrides(t *testing.T) {
	path := makeFile(t)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	leader := firstLeader(t, data)
	data[leader+3] ^= 0xff
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	remote, _ := serveValidationCOG(t, data, leader)
	for _, tc := range []struct {
		name, input, flag string
		full              bool
	}{
		{"local default", path, "", true},
		{"local full", path, "-full", true},
		{"local full true", path, "-full=true", true},
		{"local full false", path, "-full=false", false},
		{"remote default", remote, "", false},
		{"remote full", remote, "-full", true},
		{"remote full true", remote, "-full=true", true},
		{"remote full false", remote, "-full=false", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var args []string
			if tc.flag != "" {
				args = append(args, tc.flag)
			}
			args = append(args, tc.input)
			var out bytes.Buffer
			code, err := runValidate(t.Context(), args, &out)
			if tc.full {
				if code != 1 || err != nil || !strings.Contains(out.String(), "Full validation") || !strings.Contains(out.String(), "size in leader bytes") {
					t.Fatalf("full validation = %d, %v\n%s", code, err, out.String())
				}
			} else if code != 0 || err != nil || !strings.Contains(out.String(), "Structural checks only") || !strings.Contains(out.String(), "Use -full") {
				t.Fatalf("structural validation = %d, %v\n%s", code, err, out.String())
			}
			out.Reset()
			quietCode, err := runValidate(t.Context(), append([]string{"-q"}, args...), &out)
			if quietCode != code || err != nil || out.Len() != 0 {
				t.Fatalf("quiet validation = %d, %v\n%s", quietCode, err, out.String())
			}
		})
	}
}

func TestValidateStructuralFailureInBothModes(t *testing.T) {
	path := makeFile(t)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	leader := firstLeader(t, data)
	const good, bad = "KNOWN_INCOMPATIBLE_EDITION=NO\n", "KNOWN_INCOMPATIBLE_EDITION=YES"
	i := bytes.Index(data, []byte(good))
	if i < 0 {
		t.Fatal("missing structural metadata")
	}
	copy(data[i:], bad)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	remote, _ := serveValidationCOG(t, data, leader)
	for _, input := range []string{path, remote} {
		for _, flag := range []string{"-full", "-full=false"} {
			var out bytes.Buffer
			code, err := runValidate(t.Context(), []string{flag, input}, &out)
			if code != 1 || err != nil || !strings.Contains(out.String(), bad) {
				t.Errorf("%s %s: %d, %v\n%s", flag, input, code, err, out.String())
			}
		}
	}
}

func TestValidateRemoteRequests(t *testing.T) {
	var structural int64
	// Only the number of tiles changes. Both IFDs and block tables still fit
	// in the initial header read.
	for _, width := range []int{1024, 4096} {
		spec := cog.Spec{
			Width: width, Height: 512, Bands: 1, DataType: "uint16", BlockSize: 128,
			Compress: cog.None, Overviews: cog.Overviews{Mode: cog.OverviewsNone},
		}
		var out cog.Buffer
		if err := cog.Write(t.Context(), &out, spec, grid{width, spec.Height}); err != nil {
			t.Fatal(err)
		}
		remote, requests := serveValidationCOG(t, out.Bytes(), firstLeader(t, out.Bytes()))
		code, err := runValidate(t.Context(), []string{remote}, io.Discard)
		got := requests.total.Load()
		if code != 0 || err != nil || got == 0 || requests.perTile.Load() != 0 {
			t.Fatalf("width %d structural check: code %d, %v, %d requests (%d per-tile)", width, code, err, got, requests.perTile.Load())
		}
		if structural == 0 {
			structural = got
		} else if got != structural {
			t.Errorf("width %d: %d structural requests, want %d", width, got, structural)
		}
		code, err = runValidate(t.Context(), []string{"-full", remote}, io.Discard)
		if code != 0 || err != nil || requests.perTile.Load() == 0 {
			t.Fatalf("width %d full check: code %d, %v, %d per-tile requests", width, code, err, requests.perTile.Load())
		}
		t.Logf("%d tiles: %d requests by default, %d with -full", width/128*4, got, requests.total.Load()-got)
	}
}

func firstLeader(t *testing.T, data []byte) int64 {
	t.Helper()
	st := zarr.NewMemoryStore()
	if err := st.Set(t.Context(), "in.tif", data); err != nil {
		t.Fatal(err)
	}
	f, err := geotiff.Open(t.Context(), st, "in.tif", nil)
	if err != nil {
		t.Fatal(err)
	}
	off, _, err := f.Main().BlockInfo(t.Context(), 0, 0, 0)
	if err != nil || off < 4 || off >= int64(len(data)) {
		t.Fatalf("first tile offset %d: %v", off, err)
	}
	return off - 4
}

type validationRequests struct {
	total, perTile atomic.Int64
}

func serveValidationCOG(t *testing.T, data []byte, leader int64) (string, *validationRequests) {
	t.Helper()
	const uri = "/dem/a%2fb%20c.tif?signature=ab%2Bc&versionId=123"
	requests := &validationRequests{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.total.Add(1)
		if r.RequestURI != uri {
			t.Errorf("request URI = %q, want %q", r.RequestURI, uri)
			http.NotFound(w, r)
			return
		}
		begin, _, _ := strings.Cut(strings.TrimPrefix(r.Header.Get("Range"), "bytes="), "-")
		if start, err := strconv.ParseInt(begin, 10, 64); err == nil && start >= leader {
			requests.perTile.Add(1)
		}
		http.ServeContent(w, r, "tile.tif", time.Time{}, bytes.NewReader(data))
	}))
	t.Cleanup(srv.Close)
	return srv.URL + uri, requests
}
