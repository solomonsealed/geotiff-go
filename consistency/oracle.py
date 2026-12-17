"""GDAL oracle for the Go consistency tests.

Reads JSON requests, one per line, from stdin and answers each with one JSON
line on stdout: {"ok": ...result...} or {"error": "...", "type": "..."}.

It drives rasterio with its bundled GDAL and rio-cogeo. GDAL's own
validate_cloud_optimized_geotiff.py needs GDAL's Python bindings, which do not
come with rasterio and must not share a process with its copy of GDAL, so it
runs in a subprocess under GEOTIFF_GDAL_PYTHON.

Run by the Go tests (GEOTIFF_PYTHON=.venv/bin/python go test ./consistency); it
can also be driven by hand:

    echo '{"op": "versions"}' | .venv/bin/python consistency/oracle.py
"""

import hashlib
import json
import logging
import os
import struct
import subprocess
import sys
import traceback
import warnings

warnings.simplefilter("ignore")
logging.disable(logging.CRITICAL)

import numpy as np  # noqa: E402
import rasterio  # noqa: E402
from rasterio.enums import MaskFlags  # noqa: E402
from rasterio.windows import Window  # noqa: E402

MAX_IFDS = 128


def fhex(x):
    """A float as text that keeps its exact value, including nan and inf."""
    if x is None:
        return None
    return float(x).hex()


def digest(arr):
    a = np.ascontiguousarray(arr)
    if a.dtype.kind in "iuf" and a.dtype.itemsize > 1:
        a = a.astype(a.dtype.newbyteorder("<"), copy=False)
    return hashlib.sha256(a.tobytes()).hexdigest()


def path_of(req):
    return os.path.join(req["root"], req["file"])


def blocks_of(src, band):
    """Offsets and sizes of a band's blocks from GDAL's TIFF metadata domain."""
    blockh, blockw = src.block_shapes[band - 1]
    across = (src.width + blockw - 1) // blockw
    down = (src.height + blockh - 1) // blockh
    offsets, sizes = [], []
    for y in range(down):
        for x in range(across):
            o = src.get_tag_item("BLOCK_OFFSET_%d_%d" % (x, y), "TIFF", bidx=band)
            s = src.get_tag_item("BLOCK_SIZE_%d_%d" % (x, y), "TIFF", bidx=band)
            offsets.append(int(o) if o is not None else 0)
            sizes.append(int(s) if s is not None else 0)
    return offsets, sizes


def digests(arr):
    """The hash of an image, and of what a 1-bit mask reads as through its own
    directory, where GDAL gives 0 and 1 and the Go reader 0 and 255."""
    d = {"sha256": digest(arr)}
    if arr.dtype == np.uint8 and arr.shape[0] == 1 and arr.max(initial=0) <= 1:
        d["mask_sha256"] = digest(arr * 255)
    return d


def op_versions(_):
    v = {"rasterio": rasterio.__version__, "gdal": rasterio.__gdal_version__, "numpy": np.__version__}
    try:
        import rio_cogeo

        v["rio_cogeo"] = rio_cogeo.__version__
    except ImportError:
        pass
    return v


def describe_dataset(src):
    d = {
        "width": src.width,
        "height": src.height,
        "count": src.count,
        "dtypes": list(src.dtypes),
        "blocks": [list(s) for s in src.block_shapes],
        "transform": [fhex(x) for x in src.get_transform()],
        "nodata": [fhex(x) for x in src.nodatavals],
        "tags": src.tags(),
        "band_tags": [src.tags(i + 1) for i in range(src.count)],
        "scales": [fhex(x) for x in src.scales],
        "offsets": [fhex(x) for x in src.offsets],
        "units": [u or "" for u in src.units],
        "descriptions": [s or "" for s in src.descriptions],
        "structure": src.tags(ns="IMAGE_STRUCTURE"),
        "mask_flags": [sorted(f.name for f in fl) for fl in src.mask_flag_enums],
    }
    crs = src.crs
    if not crs and src.gcps[0]:
        crs = src.gcps[1]  # ground control points carry the file's CRS
    d["epsg"] = crs.to_epsg() if crs else None
    d["authority"] = list(crs.to_authority()) if crs and crs.to_authority() else None
    return d


def op_describe(req):
    """Everything about a file that the Go reader should agree on, or the error
    that kept GDAL from opening it."""
    path = path_of(req)
    try:
        src = rasterio.open(path)
    except Exception as e:
        return {"open_error": str(e)}
    with src:
        out = describe_dataset(src)
        out["overview_factors"] = src.overviews(1) if src.count else []
        ovs = []
        for i in range(len(out["overview_factors"])):
            with rasterio.open(path, OVERVIEW_LEVEL=i) as o:
                ov = {"width": o.width, "height": o.height, "transform": [fhex(x) for x in o.get_transform()]}
                try:
                    ov["sha256"] = digest(o.read())
                except Exception as e:
                    ov["read_error"] = str(e)
                flags = o.mask_flag_enums[0]
                if MaskFlags.per_dataset in flags and MaskFlags.alpha not in flags:
                    try:
                        ov["mask_sha256"] = digest(o.dataset_mask())
                    except Exception as e:
                        ov["mask_read_error"] = str(e)
                ovs.append(ov)
        out["overviews"] = ovs
        try:
            out["sha256"] = digest(src.read())
        except Exception as e:
            out["read_error"] = str(e)
        if out.get("mask_flags") and "per_dataset" in out["mask_flags"][0] and "alpha" not in out["mask_flags"][0]:
            try:
                out["mask_sha256"] = digest(src.dataset_mask())
            except Exception as e:
                out["mask_read_error"] = str(e)
    # Every directory on its own, as GDAL sees it.
    ifds = []
    for n in range(1, MAX_IFDS):
        try:
            d = rasterio.open("GTIFF_DIR:%d:%s" % (n, path))
        except Exception:
            break
        with d:
            info = {
                "width": d.width,
                "height": d.height,
                "count": d.count,
                "dtype": d.dtypes[0],
                "ifd_offset": int(d.get_tag_item("IFD_OFFSET", "TIFF", bidx=1)),
                "blocks": [list(d.block_shapes[0])],
            }
            interleave = d.tags(ns="IMAGE_STRUCTURE").get("INTERLEAVE")
            band_blocks = []
            # A chunky file's bands share blocks, and band 1 has them all.
            bands = range(1, d.count + 1) if interleave == "BAND" else [1]
            for b in bands:
                off, siz = blocks_of(d, b)
                band_blocks.append({"offsets": off, "sizes": siz})
            info["band_blocks"] = band_blocks
            try:
                info.update(digests(d.read()))
            except Exception as e:
                info["read_error"] = str(e)
            ifds.append(info)
    out["ifds"] = ifds
    return out


def op_window(req):
    """A window of one IFD (0-based), as a hash and shape."""
    path = "GTIFF_DIR:%d:%s" % (req["ifd"] + 1, path_of(req))
    w = req["window"]
    with rasterio.open(path) as d:
        win = Window(w["col"], w["row"], w["width"], w["height"])
        indexes = [b + 1 for b in req["bands"]] if req.get("bands") else None
        arr = d.read(indexes, window=win)
        return {"shape": list(arr.shape), **digests(arr)}


# A helper that stays running: importing GDAL's bindings takes seconds.
GDAL_VALIDATE = r"""
import json, sys
from osgeo import gdal
gdal.UseExceptions()
gdal.PushErrorHandler("CPLQuietErrorHandler")
from osgeo_utils.samples import validate_cloud_optimized_geotiff as v
print(json.dumps({"gdal": gdal.__version__}), flush=True)
for line in sys.stdin:
    path = line.rstrip("\n")
    try:
        warnings, errors, details = v.validate(path, full_check=True)
        out = {"warnings": warnings, "errors": errors, "details": details}
    except v.ValidateCloudOptimizedGeoTIFFException as e:
        out = {"exception": str(e)}
    except Exception as e:
        out = {"crash": str(e)}
    print(json.dumps(out), flush=True)
"""

gdal_helper = None


def get_gdal_helper():
    global gdal_helper
    if gdal_helper is None:
        py = os.environ.get("GEOTIFF_GDAL_PYTHON", "")
        if not py:
            raise RuntimeError("GEOTIFF_GDAL_PYTHON is not set")
        # Whichever GDAL rasterio brought must not leak into the other's process.
        env = {k: v for k, v in os.environ.items() if k not in ("GDAL_DATA", "PROJ_DATA", "PROJ_LIB", "PYTHONPATH", "PYTHONHOME")}
        gdal_helper = subprocess.Popen([py, "-c", GDAL_VALIDATE], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, env=env)
        first = gdal_helper.stdout.readline()
        if not first:
            raise RuntimeError("the GDAL helper did not start under %s" % py)
    return gdal_helper


def op_gdal_validate(req):
    """GDAL's validate_cloud_optimized_geotiff.py with its full check."""
    h = get_gdal_helper()
    h.stdin.write(path_of(req) + "\n")
    h.stdin.flush()
    return json.loads(h.stdout.readline())


def op_rio_cogeo_validate(req):
    """rio cogeo validate --strict."""
    from rio_cogeo.cogeo import cog_validate

    valid, errors, warns = cog_validate(path_of(req), strict=True, quiet=True)
    return {"valid": valid, "errors": errors, "warnings": warns}


def op_gdalinfo(req):
    """What gdalinfo reports about a Go-written file."""
    with rasterio.open(path_of(req)) as src:
        d = describe_dataset(src)
        d["sha256"] = digest(src.read())
        return d


def geo_tags(b):
    """The three GeoKey tags of a one-IFD classic file, little-endian or big."""
    e = "<" if b[:2] == b"II" else ">"
    off = struct.unpack(e + "I", b[4:8])[0]
    n = struct.unpack(e + "H", b[off : off + 2])[0]
    tags = {}
    for i in range(n):
        ent = b[off + 2 + 12 * i : off + 14 + 12 * i]
        tag, typ, c = struct.unpack(e + "HHI", ent[:8])
        size = {1: 1, 2: 1, 3: 2, 4: 4, 12: 8}.get(typ, 1)
        if size * c <= 4:
            raw = ent[8 : 8 + size * c]
        else:
            o = struct.unpack(e + "I", ent[8:12])[0]
            raw = b[o : o + size * c]
        tags[tag] = (c, raw)
    d = struct.unpack(e + "H" * tags[34735][0], tags[34735][1]) if 34735 in tags else ()
    dbl = struct.unpack(e + "Q" * tags[34736][0], tags[34736][1]) if 34736 in tags else ()
    asc = tags[34737][1].rstrip(b"\0") if 34737 in tags else b""
    return d, dbl, asc


def epsg_lines(req):
    from rasterio.crs import CRS
    from rasterio.io import MemoryFile
    from rasterio.transform import Affine

    lines = []
    for code in req["codes"]:
        with MemoryFile() as m:
            with m.open(
                driver="GTiff",
                width=1,
                height=1,
                count=1,
                dtype="uint8",
                crs=CRS.from_epsg(code),
                transform=Affine(1, 0, 0, 0, -1, 0),
                GEOTIFF_VERSION=req["version"],
            ) as w:
                w.write(np.zeros((1, 1, 1), "uint8"))
            d, dbl, asc = geo_tags(m.read())
        line = "%d\t%s\t%s\t" % (code, ",".join(map(str, d)), ",".join("%016x" % v for v in dbl))
        lines.append(line.encode() + asc + b"\n")
    return lines


def op_epsg_digest(req):
    """A hash over the GeoKeys GDAL writes for many codes."""
    lines = epsg_lines(req)
    return {"count": len(lines), "sha256": hashlib.sha256(b"".join(lines)).hexdigest()}


def op_epsg_lines(req):
    return {"lines": [ln.decode("utf-8", "replace") for ln in epsg_lines(req)]}


OPS = {k[3:]: v for k, v in list(globals().items()) if k.startswith("op_")}


def without_root(v, root):
    """v with the directory of the files asked about named ROOT. GDAL quotes a
    file's path in some of its errors, and the directory is a new temporary one
    in every run, so an answer would otherwise change with nothing else."""
    if not root:
        return v
    # On macOS the temporary directory is under a symbolic link, and the longer
    # name has to go first.
    roots = sorted({root, os.path.realpath(root)}, key=len, reverse=True)

    def walk(v):
        if isinstance(v, str):
            for r in roots:
                v = v.replace(r, "ROOT")
            return v
        if isinstance(v, list):
            return [walk(x) for x in v]
        if isinstance(v, dict):
            return {k: walk(x) for k, x in v.items()}
        return v

    return walk(v)


def main():
    for line in sys.stdin:
        req = json.loads(line)
        op = req["op"]
        if op == "exit":
            if gdal_helper is not None:
                gdal_helper.stdin.close()
                gdal_helper.wait()
            print(json.dumps({"ok": None}), flush=True)
            return
        try:
            res = {"ok": OPS[op](req)}
        except Exception as e:
            res = {"error": str(e) or type(e).__name__, "type": type(e).__name__, "trace": traceback.format_exc()}
        print(json.dumps(without_root(res, req.get("root"))), flush=True)


if __name__ == "__main__":
    main()
