"""Generates geokeys/epsg.txt.gz: the GeoKeys GDAL writes for each EPSG code.

For every code PROJ knows as a CRS that GDAL can write, this asks GDAL for a
one-pixel GeoTIFF under GeoTIFF 1.0 and 1.1 and keeps the three tags as written.
One line per code, ascending, tab-separated:

    code, directory, doubles, ascii, then the same three for GeoTIFF 1.1

The 1.1 fields are empty when they follow from the 1.0 directory by keeping only
GTModelType, GTRasterType and the CRS key. Run it with:

    .venv/bin/python consistency/gen_epsg.py
"""

import gzip
import io
import logging
import os
import struct
import sys
import warnings

warnings.simplefilter("ignore")
logging.disable(logging.CRITICAL)

import numpy as np  # noqa: E402
import rasterio  # noqa: E402
from rasterio.crs import CRS  # noqa: E402
from rasterio.io import MemoryFile  # noqa: E402
from rasterio.transform import Affine  # noqa: E402


def geo_tags(b):
    e = "<" if b[:2] == b"II" else ">"
    off = struct.unpack(e + "I", b[4:8])[0]
    n = struct.unpack(e + "H", b[off : off + 2])[0]
    tags = {}
    for i in range(n):
        ent = b[off + 2 + 12 * i : off + 2 + 12 * i + 12]
        tag, typ, c = struct.unpack(e + "HHI", ent[:8])
        size = {1: 1, 2: 1, 3: 2, 4: 4, 12: 8}.get(typ, 1)
        if size * c <= 4:
            raw = ent[8 : 8 + size * c]
        else:
            o = struct.unpack(e + "I", ent[8:12])[0]
            raw = b[o : o + size * c]
        tags[tag] = (typ, c, raw)
    if 34735 not in tags:
        return None
    d = struct.unpack(e + "H" * tags[34735][1], tags[34735][2])
    dbl = struct.unpack(e + "d" * tags[34736][1], tags[34736][2]) if 34736 in tags else ()
    asc = tags[34737][2].rstrip(b"\0").decode("utf-8", "surrogateescape") if 34737 in tags else ""
    return d, dbl, asc


def keys_for(crs, version):
    opts = {"GEOTIFF_VERSION": version}
    with MemoryFile() as m:
        with m.open(driver="GTiff", width=1, height=1, count=1, dtype="uint8", crs=crs, transform=Affine(1, 0, 0, 0, -1, 0), **opts) as w:
            w.write(np.zeros((1, 1, 1), "uint8"))
        return geo_tags(m.read())


def derived_11(d10):
    """What GDAL writes under 1.1 for most codes: the model, raster type and CRS key."""
    keep = []
    for i in range(4, len(d10), 4):
        k, loc, cnt, val = d10[i : i + 4]
        if k in (1024, 1025, 2048, 3072):
            if loc != 0:
                return None
            keep += [k, loc, cnt, val]
    return (1, 1, 1, len(keep) // 4) + tuple(keep)


def main():
    here = os.path.dirname(os.path.abspath(__file__))
    lines = []
    for code in range(1000, 33000):
        try:
            crs = CRS.from_epsg(code)
        except Exception:
            continue
        try:
            k10 = keys_for(crs, "1.0")
            k11 = keys_for(crs, "1.1")
        except Exception:
            continue
        if not k10 or not k11:
            continue
        d10 = ",".join(map(str, k10[0]))
        f10 = ",".join(repr(v) for v in k10[1])
        if k11[0] == derived_11(k10[0]) and not k11[1] and not k11[2]:
            rest = ["", "", ""]
        else:
            rest = [",".join(map(str, k11[0])), ",".join(repr(v) for v in k11[1]), k11[2]]
        lines.append("\t".join([str(code), d10, f10, k10[2], *rest]))
    data = ("\n".join(lines) + "\n").encode("utf-8", "surrogateescape")
    buf = io.BytesIO()
    with gzip.GzipFile(fileobj=buf, mode="wb", compresslevel=9, mtime=0) as z:
        z.write(data)
    out = os.path.join(here, "..", "geokeys", "epsg.txt.gz")
    with open(out, "wb") as f:
        f.write(buf.getvalue())
    print("%d codes, %d bytes, %d gzipped, from PROJ with GDAL %s" % (len(lines), len(data), len(buf.getvalue()), rasterio.__gdal_version__), file=sys.stderr)


if __name__ == "__main__":
    main()
