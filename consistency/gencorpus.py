"""Generates the corpus the consistency tests read: consistency/testdata/corpus.zip.

Every file comes from GDAL (through rasterio), from rio-cogeo, or is a GDAL file
with some bytes changed by this script, and manifest.json records how each was
made. The pixels are deterministic but the files depend on GDAL's version, so
the zip is committed, and regenerating it means re-recording the answers:

    .venv/bin/python consistency/gencorpus.py
    GEOTIFF_PYTHON=.venv/bin/python go test ./consistency -geotiff.record
"""

import hashlib
import json
import logging
import os
import shutil
import struct
import sys
import tempfile
import warnings
import zipfile
import zlib

warnings.simplefilter("ignore")
logging.disable(logging.CRITICAL)

import numpy as np  # noqa: E402
import rasterio  # noqa: E402
from rasterio.control import GroundControlPoint  # noqa: E402
from rasterio.enums import ColorInterp, Resampling  # noqa: E402
from rasterio.shutil import copy as gdal_copy  # noqa: E402
from rasterio.transform import Affine, from_origin  # noqa: E402

DTYPES = ["int8", "uint8", "int16", "uint16", "int32", "uint32", "int64", "uint64", "float32", "float64"]
W, H = 37, 23
BLOCK = 16
# GDAL gives overviews 128-pixel tiles when BLOCKSIZE is below 64, so small COGs
# use 64: a 37 x 23 COG is one tile with no overviews.
COG_BLOCK = 64
UTM = from_origin(500000, 4000000, 10, 10)


def seed_of(*parts):
    return int.from_bytes(hashlib.sha256(repr(parts).encode()).digest()[:8], "little")


def bands_of_ramps(dtype, h, w):
    """Low-entropy pixels, for files that only need a large structure."""
    yy, xx = np.mgrid[0:h, 0:w]
    return ((xx // 8 + yy // 8) % 200).astype(dtype)[None]


def pixels(dtype, bands, h=H, w=W, seed=0):
    """Deterministic pixels with smooth areas, runs, noise and extreme values."""
    rng = np.random.default_rng(seed)
    yy, xx = np.mgrid[0:h, 0:w]
    out = []
    for b in range(bands):
        smooth = (np.sin(xx / 7.0 + b) + np.cos(yy / 5.0 - b)) * 20 + xx * 0.5 + yy * 0.25
        runs = (xx // 6 + yy // 4 * 3 + b) % 7 * 9
        v = smooth + runs + rng.integers(0, 4, (h, w))
        dt = np.dtype(dtype)
        if dt.kind == "f":
            a = (v * 37.125).astype(dtype)
            a[h // 2, :: max(w // 7, 1)] = np.nan
            a[0, 0] = np.inf
            a[0, 1 % w] = -np.inf
            a[h - 1, 0] = -0.0
            a[h - 1, w - 1] = np.finfo(dtype).max
            # A NaN with a payload, and the smallest denormal.
            if dt.itemsize == 4:
                a.reshape(-1)[3 % a.size] = np.frombuffer(struct.pack("<I", 0x7fc12345), "<f4")[0]
            else:
                a.reshape(-1)[3 % a.size] = np.frombuffer(struct.pack("<Q", 0x7ff8123456789abc), "<f8")[0]
            a.reshape(-1)[4 % a.size] = np.nextafter(np.zeros(1, dtype), np.ones(1, dtype))[0]
        else:
            info = np.iinfo(dtype)
            span = min(int(info.max) - int(info.min), 1 << 20)
            a = (np.mod(v.astype("int64") * (span // 200 + 1), span + 1) + int(info.min)).astype(dtype)
            a[0, 0] = info.min
            a[h - 1, w - 1] = info.max
        out.append(a)
    return np.stack(out)


class Corpus:
    def __init__(self, root):
        self.root = root
        self.manifest = {}

    def path(self, name):
        return os.path.join(self.root, name)

    def add(self, name, kind, **options):
        self.manifest[name] = {"kind": kind, **options}
        return self.path(name)


def gtiff_profile(dtype, bands, comp, pred, layout, interleave, order, big, h=H, w=W):
    p = {"driver": "GTiff", "width": w, "height": h, "count": bands, "dtype": dtype, "compress": comp, "crs": "EPSG:32610", "transform": UTM}
    if pred != 1:
        p["predictor"] = pred
    if bands > 1:
        p["interleave"] = interleave
    if layout == "tile":
        p.update(tiled=True, blockxsize=BLOCK, blockysize=BLOCK)
    else:
        p.update(tiled=False, blockysize=7)
    if order == "be":
        p["ENDIANNESS"] = "BIG"
    else:
        p["ENDIANNESS"] = "LITTLE"
    p["BIGTIFF"] = "YES" if big else "NO"
    return p


COG_PREDICTOR = {1: "NO", 2: "STANDARD", 3: "FLOATING_POINT"}


def gen_matrix(c):
    """Data types x compression x predictor x interleave x layout, with the byte
    order and BigTIFF rotating so that every pair of those appears."""
    n = 0
    for dtype in DTYPES:
        fp = dtype.startswith("float")
        combos = [("NONE", 1), ("PACKBITS", 1), ("LZMA", 1), ("DEFLATE", 1), ("LZW", 1), ("ZSTD", 1)]
        combos += [(k, 3 if fp else 2) for k in ("DEFLATE", "LZW", "ZSTD")]
        for comp, pred in combos:
            for layout in ("strip", "tile", "cog"):
                for bands, interleave in ((1, "PIXEL"), (3, "PIXEL"), (3, "BAND")):
                    n += 1
                    order = "be" if n % 2 else "le"
                    big = n % 4 >= 2
                    if layout == "cog":
                        order = "le"
                    name = "m_%s_%s_%s_p%d_%d%s_%s_%s.tif" % (
                        layout, dtype, comp.lower(), pred, bands, interleave[0].lower(), order, "big" if big else "classic",
                    )
                    data = pixels(dtype, bands, seed=seed_of(dtype, bands))
                    if layout == "cog":
                        with tempfile.TemporaryDirectory() as td:
                            src = os.path.join(td, "s.tif")
                            with rasterio.open(src, "w", driver="GTiff", width=W, height=H, count=bands, dtype=dtype, crs="EPSG:32610", transform=UTM) as d:
                                d.write(data)
                            opts = dict(
                                driver="COG", compress=comp, predictor=COG_PREDICTOR[pred], blocksize=COG_BLOCK, overview_resampling="NEAREST",
                                BIGTIFF="YES" if big else "NO",
                            )
                            if bands > 1:
                                opts["interleave"] = interleave
                            out = c.add(name, "cog", dtype=dtype, bands=bands, compress=comp, predictor=pred, interleave=interleave, bigtiff=big, blocksize=COG_BLOCK, resampling="NEAREST", epsg=32610, transform=list(UTM.to_gdal()))
                            gdal_copy(src, out, **opts)
                    else:
                        out = c.add(name, "gtiff", dtype=dtype, bands=bands, compress=comp, predictor=pred, layout=layout, interleave=interleave, order=order, bigtiff=big)
                        with rasterio.open(out, "w", **gtiff_profile(dtype, bands, comp, pred, layout, interleave, order, big)) as d:
                            d.write(data)
                            # Some files get internal overviews too. Their tiles
                            # are 128 pixels, so not in the uncompressed files.
                            if n % 5 == 0 and comp != "NONE":
                                d.build_overviews([2, 4], Resampling.nearest)


def gen_cog_overviews(c):
    """COGs with one overview, for every data type, compression and predictor,
    and in both interleaves for several bands."""
    w, h = 97, 67
    for dtype in DTYPES:
        fp = dtype.startswith("float")
        combos = [("NONE", 1), ("PACKBITS", 1), ("LZMA", 1), ("DEFLATE", 1), ("LZW", 1), ("ZSTD", 1)]
        combos += [(k, 3 if fp else 2) for k in ("DEFLATE", "LZW", "ZSTD")]
        for comp, pred in combos:
            data = pixels(dtype, 1, h, w, seed=seed_of("cogov", dtype))
            name = "cogov_%s_%s_p%d.tif" % (dtype, comp.lower(), pred)
            with tempfile.TemporaryDirectory() as td:
                src = os.path.join(td, "s.tif")
                with rasterio.open(src, "w", driver="GTiff", width=w, height=h, count=1, dtype=dtype, crs="EPSG:32610", transform=UTM) as d:
                    d.write(data)
                out = c.add(name, "cog", dtype=dtype, bands=1, compress=comp, predictor=pred, blocksize=COG_BLOCK, resampling="NEAREST", epsg=32610, transform=list(UTM.to_gdal()))
                gdal_copy(src, out, driver="COG", compress=comp, predictor=COG_PREDICTOR[pred], blocksize=COG_BLOCK, overview_resampling="NEAREST")
    for interleave in ("PIXEL", "BAND"):
        for comp in ("NONE", "LZW", "PACKBITS", "DEFLATE"):
            for big in (False, True):
                data = pixels("uint16", 3, h, w, seed=seed_of("cogovmb"))
                name = "cogov_3%s_%s_%s.tif" % (interleave[0].lower(), comp.lower(), "big" if big else "classic")
                with tempfile.TemporaryDirectory() as td:
                    src = os.path.join(td, "s.tif")
                    with rasterio.open(src, "w", driver="GTiff", width=w, height=h, count=3, dtype="uint16", crs="EPSG:32610", transform=UTM, nodata=7) as d:
                        d.write(data)
                    out = c.add(name, "cog", dtype="uint16", bands=3, compress=comp, predictor=1, interleave=interleave, bigtiff=big, blocksize=COG_BLOCK, resampling="NEAREST", nodata="7", epsg=32610, transform=list(UTM.to_gdal()))
                    gdal_copy(src, out, driver="COG", compress=comp, blocksize=COG_BLOCK, overview_resampling="NEAREST", interleave=interleave, BIGTIFF="YES" if big else "NO")


def gen_cog_options(c):
    """COGs with the options and georeferencing a Spec can ask for."""
    w, h = 97, 67

    def make(name, profile=None, tags=None, band_setup=None, data=None, build=None, cog_opts=None, **manifest):
        src_profile = dict(driver="GTiff", width=w, height=h, count=1, dtype="uint8")
        src_profile.update(profile or {})
        pixels_data = data
        if pixels_data is None:
            pixels_data = pixels(src_profile["dtype"], src_profile["count"], src_profile["height"], src_profile["width"], seed=seed_of("opts", name))
        opts = dict(driver="COG", compress="LZW", blocksize=COG_BLOCK, overview_resampling="NEAREST")
        opts.update(cog_opts or {})
        with tempfile.TemporaryDirectory() as td:
            src = os.path.join(td, "s.tif")
            with rasterio.open(src, "w", **src_profile) as d:
                d.write(pixels_data)
                if tags:
                    d.update_tags(**tags)
                if band_setup:
                    band_setup(d)
                if build:
                    d.build_overviews(build, Resampling.nearest)
            m = dict(dtype=src_profile["dtype"], bands=src_profile["count"], compress=opts["compress"], predictor=1, blocksize=opts["blocksize"], resampling=opts.get("overview_resampling"))
            m.update(manifest)
            out = c.add(name, "cog", **m)
            gdal_copy(src, out, **opts)

    for code in (4326, 32610, 32733, 3857, 2227, 27700, 25832):
        make("cogcrs_%d.tif" % code, dict(crs="EPSG:%d" % code, transform=from_origin(100, 200, 2, 2)), epsg=code)
    # GDAL rounds a GRS80 inverse flattening differently when it reads a CRS from a
    # GeoTIFF on the way to a COG, so this one's keys come from the file.
    make("cogcrs_4269.tif", dict(crs="EPSG:4269", transform=from_origin(100, 200, 2, 2)))
    for code in (32610, 4326, 5545):
        make("cogcrs_v11_%d.tif" % code, dict(crs="EPSG:%d" % code, transform=from_origin(100, 200, 2, 2)), epsg=code, geotiff_version="1.1", cog_opts=dict(GEOTIFF_VERSION="1.1"))
    make("coggeo_none.tif")
    make("coggeo_transform_only.tif", dict(transform=from_origin(5, 6, 0.25, 0.5)))
    make("coggeo_rotated.tif", dict(crs="EPSG:32610", transform=Affine(10, 3, 500000, -2, -10, 4000000)), epsg=32610)
    make("coggeo_southup.tif", dict(crs="EPSG:32610", transform=Affine(10, 0, 500000, 0, 10, 4000000)), epsg=32610)
    make("coggeo_point.tif", dict(crs="EPSG:32610", transform=UTM), tags=dict(AREA_OR_POINT="Point"), epsg=32610)
    # Pixel-is-point without a CRS: the raster type is the only GeoKey. These are
    # written from memory, because GDAL reads those keys back from a GeoTIFF as a
    # local CRS, and a copy of one has that CRS's keys too.
    for name, transform in (("coggeo_point_nocrs.tif", UTM), ("coggeo_point_nocrs_rotated.tif", Affine(10, 3, 500000, -2, -10, 4000000))):
        out = c.add(name, "cog", dtype="uint8", bands=1, compress="LZW", predictor=1, blocksize=COG_BLOCK, resampling="NEAREST", no_crs=True)
        with rasterio.open(out, "w", driver="COG", width=w, height=h, count=1, dtype="uint8", transform=transform, compress="LZW", blocksize=COG_BLOCK, overview_resampling="NEAREST") as d:
            d.write(pixels("uint8", 1, h, w, seed=seed_of("opts", name)))
            d.update_tags(AREA_OR_POINT="Point")
    # With a vertical CRS, GDAL keeps the scale and offset of one band in the location
    # tags, and 1 and 0 if it has none. A band without a unit has the CRS's in GDAL.
    for name, bands, scales, offsets in (("cogcrs_vertical.tif", 1, (1.0,), (0.0,)), ("cogcrs_vertical_scale.tif", 1, (0.1,), (-5.0,)), ("cogcrs_vertical_bands.tif", 2, (0.1, 1.0), (-5.0, 7.0))):
        out = c.add(name, "cog", dtype="int16", bands=bands, compress="LZW", predictor=1, blocksize=COG_BLOCK, resampling="NEAREST")
        with rasterio.open(out, "w", driver="COG", width=w, height=h, count=bands, dtype="int16", crs="EPSG:5555", transform=UTM, compress="LZW", blocksize=COG_BLOCK, overview_resampling="NEAREST") as d:
            d.write(pixels("int16", bands, h, w, seed=seed_of("opts", name)))
            d.scales, d.offsets, d.units = scales, offsets, ("m",) * bands
    make(
        "coggeo_userdefined.tif",
        dict(crs="+proj=lcc +lat_1=30 +lat_2=60 +lat_0=45 +lon_0=-100 +x_0=10 +y_0=20 +datum=WGS84 +units=m", transform=from_origin(1000, 2000, 30, 30)),
    )

    def rich(d):
        d.update_tags(1, BAND_ITEM="one & two")
        d.update_tags(2, BAND_ITEM="other")
        d.update_tags(ns="MYDOMAIN", DOMAIN_ITEM="in a domain")
        d.scales = (0.5, 0.25)
        d.offsets = (10.0, -3.5)
        d.units = ("m", "Mg/ha")
        d.descriptions = ("elevation", "biomass & more")

    make(
        "cogmeta_rich.tif",
        dict(count=2, dtype="int16", crs="EPSG:4326", transform=from_origin(0, 0, 1, 1), nodata=-1),
        tags=dict(SOURCE="a & b <c> \"q\" 'r'", UNICODE="Köln — 東京", LOWER_lower="x", TIFFTAG_SOFTWARE="my software", TIFFTAG_DATETIME="2026:10:30 12:00:00", TIFFTAG_ARTIST="someone", TIFFTAG_COPYRIGHT="cc", TIFFTAG_DOCUMENTNAME="doc", TIFFTAG_IMAGEDESCRIPTION="desc", TIFFTAG_HOSTCOMPUTER="host", TIFFTAG_XRESOLUTION="300", TIFFTAG_YRESOLUTION="150.5", TIFFTAG_RESOLUTIONUNIT="2"),
        band_setup=rich,
        epsg=4326,
    )
    make("cogmeta_scale_only.tif", dict(dtype="int16"), band_setup=lambda d: setattr(d, "scales", (0.1,)))

    for name, profile in (
        ("rgb", dict(count=3, photometric="RGB")),
        ("rgba", dict(count=4, photometric="RGB", ALPHA="YES")),
        ("2bands", dict(count=2)),
        ("4bands_int16", dict(count=4, dtype="int16")),
        ("minisblack3", dict(count=3, photometric="MINISBLACK")),
    ):
        make("cogbands_%s.tif" % name, profile)

    for nd in (-9999.5, 0.1, 1e300, float("inf"), 0.0):
        make("cognd_%s.tif" % str(nd).replace("-", "m").replace(".", "_").replace("+", ""), dict(dtype="float64", nodata=nd), nodata=str(nd))
    make("cognd_float32_0_1.tif", dict(dtype="float32", nodata=0.1), nodata="0.1")
    make("cognd_int64.tif", dict(dtype="int64", nodata=-9007199254740993 + 1), nodata="x")
    make("cognd_uint8_nan.tif", dict(dtype="uint8", nodata=255), nodata="255")

    make("cogblock_96.tif", cog_opts=dict(blocksize=96))
    make("cogblock_32.tif", cog_opts=dict(blocksize=32))
    make("cogblock_128.tif", cog_opts=dict(blocksize=128))
    make("coglevel_deflate1.tif", cog_opts=dict(compress="DEFLATE", level=1), level=1)
    make("coglevel_deflate9.tif", cog_opts=dict(compress="DEFLATE", level=9), level=9)
    make("coglevel_zstd3.tif", cog_opts=dict(compress="ZSTD", level=3), level=3)
    make("coglevel_lzma1.tif", cog_opts=dict(compress="LZMA", level=1), level=1)
    make("cogovr_none.tif", cog_opts=dict(overviews="NONE"), overviews="NONE")
    make("cogovr_count1.tif", cog_opts=dict(overview_count=1), overview_count=1)
    make("cogovr_existing.tif", build=[2, 4], cog_opts=dict(overviews="FORCE_USE_EXISTING"), overviews="FORCE_USE_EXISTING")
    make("cogovr_existing_auto.tif", build=[2, 4])
    # A side longer than a SHORT can say.
    wide = np.zeros((1, 16, 70000), "uint8")
    wide[0, :, ::1000] = 9
    make("cog_wide.tif", dict(width=70000, height=16), data=wide, cog_opts=dict(blocksize=512))


def gen_overviews(c):
    """COGs with built overviews, for comparing resampling. Odd sizes, nodata and
    masks, for each method and data type."""
    for dtype in DTYPES:
        for method in ("NEAREST", "AVERAGE", "MODE"):
            for shape in ((67, 97), (48, 64)):
                for nodata in (None, "value"):
                    h, w = shape
                    data = pixels(dtype, 1, h, w, seed=seed_of("ov", dtype, h))
                    nd = None
                    if nodata == "value":
                        if dtype.startswith("float"):
                            nd = float("nan")
                            data[0, 20:40, 30:55] = nd
                        else:
                            nd = int(data[0, 7, 11])
                            data[0, 20:40, 30:55] = nd
                    name = "ov_%s_%s_%dx%d_%s.tif" % (dtype, method.lower(), w, h, "nd" if nodata else "plain")
                    with tempfile.TemporaryDirectory() as td:
                        src = os.path.join(td, "s.tif")
                        kw = {"nodata": nd} if nd is not None else {}
                        with rasterio.open(src, "w", driver="GTiff", width=w, height=h, count=1, dtype=dtype, crs="EPSG:4326", transform=from_origin(-122, 47, 0.001, 0.001), **kw) as d:
                            d.write(data)
                        out = c.add(name, "cog", dtype=dtype, bands=1, compress="LZW", predictor=1, blocksize=32, resampling=method, built=True, nodata=None if nd is None else str(nd), epsg=4326, transform=list(from_origin(-122, 47, 0.001, 0.001).to_gdal()))
                        gdal_copy(src, out, driver="COG", compress="LZW", blocksize=32, overview_resampling=method)
    # A nodata value that is a number, in floats.
    for dtype, nd in (("float32", -9999.5), ("float64", -1e30), ("float32", 0.1)):
        for method in ("NEAREST", "AVERAGE", "MODE"):
            data = pixels(dtype, 1, 67, 97, seed=seed_of("ovnum", dtype))
            data[0, 20:40, 30:55] = nd
            name = "ov_%s_%s_97x67_num%s.tif" % (dtype, method.lower(), str(nd).replace("-", "m").replace(".", "_").replace("+", ""))
            with tempfile.TemporaryDirectory() as td:
                src = os.path.join(td, "s.tif")
                with rasterio.open(src, "w", driver="GTiff", width=97, height=67, count=1, dtype=dtype, nodata=nd) as d:
                    d.write(data)
                out = c.add(name, "cog", dtype=dtype, bands=1, compress="LZW", predictor=1, blocksize=32, resampling=method, built=True, nodata=str(nd))
                gdal_copy(src, out, driver="COG", compress="LZW", blocksize=32, overview_resampling=method)
    # An alpha band is the other bands' mask, for RGBA and for grey with alpha.
    for method in ("NEAREST", "AVERAGE", "MODE"):
        for name, count, dtype, profile in (
            ("rgba", 4, "uint8", dict(photometric="RGB", ALPHA="YES")),
            ("grayalpha", 2, "uint8", dict(ALPHA="YES")),
            ("uint16alpha", 2, "uint16", dict(ALPHA="YES")),
        ):
            data = pixels(dtype, count, 67, 97, seed=seed_of("ovalpha", name))
            data[-1] = 0
            data[-1, 10:60, 15:80] = np.iinfo(dtype).max
            data[-1, ::7, ::5] = 0
            fname = "ov_%s_%s.tif" % (name, method.lower())
            with tempfile.TemporaryDirectory() as td:
                src = os.path.join(td, "s.tif")
                with rasterio.open(src, "w", driver="GTiff", width=97, height=67, count=count, dtype=dtype, **profile) as d:
                    d.write(data)
                out = c.add(fname, "cog", dtype=dtype, bands=count, compress="LZW", predictor=1, blocksize=32, resampling=method, built=True)
                gdal_copy(src, out, driver="COG", compress="LZW", blocksize=32, overview_resampling=method)
        # Band interleave builds the same overviews.
        data = pixels("int16", 3, 67, 97, seed=seed_of("ovband"))
        fname = "ov_band_%s.tif" % method.lower()
        with tempfile.TemporaryDirectory() as td:
            src = os.path.join(td, "s.tif")
            with rasterio.open(src, "w", driver="GTiff", width=97, height=67, count=3, dtype="int16", nodata=-1) as d:
                d.write(data)
            out = c.add(fname, "cog", dtype="int16", bands=3, compress="LZW", predictor=1, interleave="BAND", blocksize=32, resampling=method, built=True)
            gdal_copy(src, out, driver="COG", compress="LZW", blocksize=32, overview_resampling=method, interleave="BAND")
    # A nodata value and a mask go before an alpha band, which is then its own mask. The
    # last of four plain bands is an alpha in ExtraSamples and is not one in COLORINTERP.
    rgba = [ColorInterp.red, ColorInterp.green, ColorInterp.blue, ColorInterp.alpha]
    for method in ("AVERAGE", "MODE"):
        for name, dtype, nd, masked, interp in (
            ("rgba_nodata", "uint8", 9, False, rgba),
            ("uint16alpha_nodata", "uint16", 9, False, [ColorInterp.gray, ColorInterp.alpha]),
            ("floatalpha_nodata", "float32", float("nan"), False, [ColorInterp.gray, ColorInterp.alpha, ColorInterp.undefined]),
            ("rgba_mask", "uint8", None, True, rgba),
            ("fourbands", "uint8", None, False, [ColorInterp.gray] + [ColorInterp.undefined] * 3),
        ):
            count = len(interp)
            data = pixels(dtype, count, 67, 97, seed=seed_of("ovalpha", name))
            if nd is not None:
                data[:, 20:40, 30:55] = nd
                data[:, ::3, ::2] = nd
            if ColorInterp.alpha in interp:
                full = 1 if dtype == "float32" else np.iinfo(dtype).max
                alpha = data[interp.index(ColorInterp.alpha)]
                alpha[:] = 0
                alpha[10:60, 15:80] = full
                alpha[::7, ::5] = 0
                alpha[1::7, ::5] = full * 0.25  # as a byte, 0.25 is 0
                alpha[2::7, ::5] = full * 0.75
            else:
                data[-1, 10:60, 15:80] = 0
            mask = np.full((67, 97), 255, "uint8")
            mask[15:45, 20:70] = 0
            mask[::9, ::13] = 0
            fname = "ov_%s_%s.tif" % (name, method.lower())
            kw = {} if nd is None else {"nodata": nd}
            with rasterio.Env(GDAL_TIFF_INTERNAL_MASK=True), tempfile.TemporaryDirectory() as td:
                src = os.path.join(td, "s.tif")
                with rasterio.open(src, "w", driver="GTiff", width=97, height=67, count=count, dtype=dtype, photometric="RGB" if interp[0] == ColorInterp.red else "MINISBLACK", **kw) as d:
                    d.colorinterp = interp
                    d.write(data)
                    if masked:
                        d.write_mask(mask)
                out = c.add(fname, "cog", dtype=dtype, bands=count, compress="LZW", predictor=1, blocksize=32, resampling=method, built=True, mask=masked, nodata=None if nd is None else str(nd))
                gdal_copy(src, out, driver="COG", compress="LZW", blocksize=32, overview_resampling=method)
    # Several bands, and masks.
    for method in ("NEAREST", "AVERAGE", "MODE"):
        data = pixels("uint8", 3, 67, 97, seed=seed_of("ovmb"))
        name = "ov_multiband_%s.tif" % method.lower()
        with tempfile.TemporaryDirectory() as td:
            src = os.path.join(td, "s.tif")
            with rasterio.open(src, "w", driver="GTiff", width=97, height=67, count=3, dtype="uint8", crs="EPSG:4326", transform=from_origin(-122, 47, 0.001, 0.001)) as d:
                d.write(data)
            out = c.add(name, "cog", dtype="uint8", bands=3, compress="LZW", predictor=1, blocksize=32, resampling=method, built=True, epsg=4326, transform=list(from_origin(-122, 47, 0.001, 0.001).to_gdal()))
            gdal_copy(src, out, driver="COG", compress="LZW", blocksize=32, overview_resampling=method)
        data = pixels("int16", 1, 67, 97, seed=seed_of("ovmask"))
        mask = np.full((67, 97), 255, "uint8")
        mask[15:45, 20:70] = 0
        mask[::9, ::13] = 0
        name = "ov_mask_%s.tif" % method.lower()
        with rasterio.Env(GDAL_TIFF_INTERNAL_MASK=True):
            with tempfile.TemporaryDirectory() as td:
                src = os.path.join(td, "s.tif")
                with rasterio.open(src, "w", driver="GTiff", width=97, height=67, count=1, dtype="int16", tiled=True, blockxsize=32, blockysize=32) as d:
                    d.write(data)
                    d.write_mask(mask)
                out = c.add(name, "cog", dtype="int16", bands=1, compress="LZW", predictor=1, blocksize=32, resampling=method, built=True, mask=True)
                gdal_copy(src, out, driver="COG", compress="LZW", blocksize=32, overview_resampling=method)


def gen_nodata_sparse(c):
    """Sparse files read as nodata, including values a double can't hold."""
    cases = [
        ("uint8", 255), ("int8", -128), ("int16", -9999), ("uint16", 65535), ("int32", -2147483648), ("uint32", 4294967295),
        ("float32", -9999.5), ("float32", float("nan")), ("float64", float("nan")), ("float64", -1e300), ("float32", float("inf")),
        ("int64", -9223372036854775808), ("uint64", 18446744073709551615), ("int64", 9007199254740993),
    ]
    for dtype, nd in cases:
        for comp in ("NONE", "DEFLATE"):
            name = "sparse_%s_%s_%s.tif" % (dtype, str(nd).replace("-", "m").replace(".", "_"), comp.lower())
            out = c.add(name, "sparse", dtype=dtype, nodata=str(nd))
            # Written directly: rasterio's dataset nodata is a double. GDAL's
            # GTiff driver takes the exact text through the band's API only
            # below 64 bits, so 64-bit values go through a patched tag.
            kw = {} if dtype in ("int64", "uint64") else {"nodata": nd}
            with rasterio.open(out, "w", driver="GTiff", width=W, height=H, count=1, dtype=dtype, compress=comp, tiled=True, blockxsize=BLOCK, blockysize=BLOCK, SPARSE_OK="TRUE", **kw) as d:
                part = pixels(dtype, 1, BLOCK, BLOCK, seed=seed_of("sp", dtype))
                d.write(part, window=rasterio.windows.Window(BLOCK, 0, BLOCK, BLOCK))
            if dtype in ("int64", "uint64"):
                add_nodata_tag(out, str(nd))
    # Also a sparse file with no nodata, and with two bands in both layouts.
    for interleave in ("PIXEL", "BAND"):
        name = "sparse_none_2%s.tif" % interleave[0].lower()
        out = c.add(name, "sparse", dtype="uint16", nodata=None)
        with rasterio.open(out, "w", driver="GTiff", width=W, height=H, count=2, dtype="uint16", interleave=interleave, tiled=True, blockxsize=BLOCK, blockysize=BLOCK, SPARSE_OK="TRUE") as d:
            d.write(pixels("uint16", 2, H - BLOCK, BLOCK, seed=1), window=rasterio.windows.Window(0, BLOCK, BLOCK, H - BLOCK))


def add_nodata_tag(path, text):
    """Adds a GDAL_NODATA tag, for 64-bit values rasterio can't pass exactly."""
    gdal_copy_bytes = open(path, "rb").read()
    e = "<" if gdal_copy_bytes[:2] == b"II" else ">"
    assert struct.unpack(e + "H", gdal_copy_bytes[2:4])[0] == 42
    ifd = struct.unpack(e + "I", gdal_copy_bytes[4:8])[0]
    n = struct.unpack(e + "H", gdal_copy_bytes[ifd : ifd + 2])[0]
    entries = gdal_copy_bytes[ifd + 2 : ifd + 2 + 12 * n]
    next_ifd = gdal_copy_bytes[ifd + 2 + 12 * n : ifd + 6 + 12 * n]
    value = text.encode() + b"\0"
    out = bytearray(gdal_copy_bytes)
    if len(out) % 2:
        out += b"\0"
    value_off = len(out)
    out += value + (b"\0" if len(value) % 2 else b"")
    new_ifd = len(out)
    entry = struct.pack(e + "HHII", 42113, 2, len(value), value_off)
    out += struct.pack(e + "H", n + 1) + entries + entry + next_ifd
    out[4:8] = struct.pack(e + "I", new_ifd)
    open(path, "wb").write(bytes(out))


def gen_masks(c):
    data = pixels("uint8", 1, seed=2)
    mask = np.full((H, W), 255, "uint8")
    mask[5:18, 10:30] = 0
    with rasterio.Env(GDAL_TIFF_INTERNAL_MASK=True):
        for layout in ("tile", "strip"):
            for comp in ("NONE", "LZW", "DEFLATE"):
                name = "mask_%s_%s.tif" % (layout, comp.lower())
                out = c.add(name, "mask", layout=layout, compress=comp)
                kw = dict(tiled=True, blockxsize=BLOCK, blockysize=BLOCK) if layout == "tile" else dict(tiled=False, blockysize=7)
                with rasterio.open(out, "w", driver="GTiff", width=W, height=H, count=1, dtype="uint8", compress=comp, **kw) as d:
                    d.write(data)
                    d.write_mask(mask)
                    if comp == "LZW":
                        d.build_overviews([2], Resampling.nearest)
        # COGs with a mask, in both layouts and integer sizes, with a nodata-less file.
        for comp in ("NONE", "LZW", "PACKBITS", "DEFLATE", "ZSTD"):
            with tempfile.TemporaryDirectory() as td:
                src = os.path.join(td, "s.tif")
                with rasterio.open(src, "w", driver="GTiff", width=W, height=H, count=1, dtype="uint8", tiled=True, blockxsize=BLOCK, blockysize=BLOCK) as d:
                    d.write(data)
                    d.write_mask(mask)
                name = "cogmask_%s.tif" % comp.lower()
                out = c.add(name, "cog", dtype="uint8", bands=1, compress=comp, predictor=1, blocksize=BLOCK, resampling="NEAREST", mask=True, built=True)
                gdal_copy(src, out, driver="COG", compress=comp, blocksize=BLOCK, overview_resampling="NEAREST")


def gen_georef(c):
    data = pixels("uint8", 1, seed=3)

    def plain(name, **kw):
        out = c.add(name, "georef", crs=str(kw.get("crs")))
        with rasterio.open(out, "w", driver="GTiff", width=W, height=H, count=1, dtype="uint8", **kw) as d:
            d.write(data)
        return out

    plain("geo_none.tif")
    for code in (4326, 4269, 4258, 32610, 32733, 3857, 2227, 27700, 3031, 25832, 4979):
        plain("geo_epsg%d.tif" % code, crs="EPSG:%d" % code, transform=from_origin(100, 200, 2, 2))
    plain("geo_rotated.tif", crs="EPSG:32610", transform=Affine(10, 3, 500000, -2, -10, 4000000))
    plain("geo_southup.tif", crs="EPSG:32610", transform=Affine(10, 0, 500000, 0, 10, 4000000))
    plain("geo_transform_only.tif", transform=from_origin(5, 6, 0.25, 0.5))
    plain(
        "geo_userdefined.tif",
        crs="+proj=lcc +lat_1=30 +lat_2=60 +lat_0=45 +lon_0=-100 +x_0=10 +y_0=20 +datum=WGS84 +units=m",
        transform=from_origin(1000, 2000, 30, 30),
    )
    plain(
        "geo_usergeog.tif",
        crs="+proj=longlat +a=6371000 +b=6371000 +no_defs",
        transform=from_origin(-10, 10, 0.5, 0.5),
    )
    out = c.add("geo_point.tif", "georef", area_or_point="Point")
    with rasterio.open(out, "w", driver="GTiff", width=W, height=H, count=1, dtype="uint8", crs="EPSG:32610", transform=UTM) as d:
        d.write(data)
        d.update_tags(AREA_OR_POINT="Point")
    out = c.add("geo_point_nocrs.tif", "georef", area_or_point="Point")
    with rasterio.open(out, "w", driver="GTiff", width=W, height=H, count=1, dtype="uint8", transform=UTM) as d:
        d.write(data)
        d.update_tags(AREA_OR_POINT="Point")
    # GDAL writes GTRasterTypeGeoKey with every CRS. Other writers can leave it out,
    # and GDAL then reports no AREA_OR_POINT.
    out = c.add("geo_no_raster_type.tif", "georef", note="GeoKeys without GTRasterTypeGeoKey")
    with rasterio.open(out, "w", driver="GTiff", width=1, height=1, count=1, dtype="uint16", transform=UTM) as d:
        d.write(np.ones((1, 1, 1), "uint16"))
    b = open(out, "rb").read()
    keys = struct.pack("<12H", 1, 1, 0, 2, 1024, 0, 1, 1, 3072, 0, 1, 32610)
    open(out, "wb").write(add_tag(b + keys, 34735, 3, 12, struct.pack("<I", len(b))))
    out = c.add("geo_gcps.tif", "georef", gcps=True)
    gcps = [GroundControlPoint(0, 0, 100, 200), GroundControlPoint(0, W, 150, 200), GroundControlPoint(H, 0, 100, 150), GroundControlPoint(H, W, 150, 150)]
    with rasterio.open(out, "w", driver="GTiff", width=W, height=H, count=1, dtype="uint8", gcps=gcps, crs="EPSG:4326") as d:
        d.write(data)
    out = c.add("geo_v11.tif", "georef", geotiff_version="1.1")
    with rasterio.open(out, "w", driver="GTiff", width=W, height=H, count=1, dtype="uint8", crs="EPSG:32610", transform=UTM, GEOTIFF_VERSION="1.1") as d:
        d.write(data)
    out = c.add("geo_v11_4326.tif", "georef", geotiff_version="1.1")
    with rasterio.open(out, "w", driver="GTiff", width=W, height=H, count=1, dtype="uint8", crs="EPSG:4326", transform=from_origin(0, 0, 1, 1), GEOTIFF_VERSION="1.1") as d:
        d.write(data)


def gen_metadata(c):
    data = pixels("int16", 2, seed=4)
    out = c.add("meta_items.tif", "metadata")
    with rasterio.open(out, "w", driver="GTiff", width=W, height=H, count=2, dtype="int16", crs="EPSG:4326", transform=from_origin(0, 0, 1, 1), nodata=-1) as d:
        d.write(data)
        d.update_tags(SOURCE="a & b <c> \"q\" 'r'", UNICODE="Köln — 東京", EMPTYISH=" ", TIFFTAG_SOFTWARE="my software", TIFFTAG_DATETIME="2026:10:30 12:00:00", TIFFTAG_ARTIST="someone", TIFFTAG_COPYRIGHT="cc", TIFFTAG_DOCUMENTNAME="doc", TIFFTAG_IMAGEDESCRIPTION="desc", TIFFTAG_HOSTCOMPUTER="host", TIFFTAG_XRESOLUTION="300", TIFFTAG_YRESOLUTION="150.5", TIFFTAG_RESOLUTIONUNIT="2")
        d.update_tags(1, BAND_ITEM="one & two")
        d.update_tags(2, BAND_ITEM="other")
        d.update_tags(ns="MYDOMAIN", DOMAIN_ITEM="in a domain")
        d.scales = (0.5, 0.25)
        d.offsets = (10.0, -3.5)
        d.units = ("m", "Mg/ha")
        d.descriptions = ("elevation", "biomass & more")
    out = c.add("meta_rgb.tif", "metadata")
    with rasterio.open(out, "w", driver="GTiff", width=W, height=H, count=3, dtype="uint8", photometric="RGB") as d:
        d.write(pixels("uint8", 3, seed=5))
    out = c.add("meta_rgba.tif", "metadata")
    with rasterio.open(out, "w", driver="GTiff", width=W, height=H, count=4, dtype="uint8", photometric="RGB", ALPHA="YES") as d:
        d.write(pixels("uint8", 4, seed=6))
    out = c.add("meta_minisblack3.tif", "metadata")
    with rasterio.open(out, "w", driver="GTiff", width=W, height=H, count=3, dtype="uint8", photometric="MINISBLACK") as d:
        d.write(pixels("uint8", 3, seed=7))
    out = c.add("meta_palette.tif", "metadata")
    with rasterio.open(out, "w", driver="GTiff", width=W, height=H, count=1, dtype="uint8") as d:
        d.write(pixels("uint8", 1, seed=8))
        d.write_colormap(1, {0: (0, 0, 0, 255), 255: (255, 255, 255, 255)})
    out = c.add("meta_many_bands.tif", "metadata")
    with rasterio.open(out, "w", driver="GTiff", width=20, height=10, count=40, dtype="uint16", interleave="BAND") as d:
        d.write(pixels("uint16", 40, 10, 20, seed=9))


def gen_other_writers(c):
    """Files from writers other than GDAL's own drivers."""
    from rio_cogeo.cogeo import cog_translate
    from rio_cogeo.profiles import cog_profiles

    with tempfile.TemporaryDirectory() as td:
        src = os.path.join(td, "s.tif")
        with rasterio.open(src, "w", driver="GTiff", width=600, height=400, count=1, dtype="uint16", crs="EPSG:32610", transform=UTM, nodata=0) as d:
            d.write(bands_of_ramps("uint16", 400, 600))
        for prof in ("deflate", "lzw", "zstd"):
            out = c.add("riocogeo_%s.tif" % prof, "rio_cogeo", profile=prof)
            cog_translate(src, out, cog_profiles.get(prof), quiet=True, in_memory=True)
    # The Icechunk exporter's current encoder (biomass/geotiff.go in
    # icechunk-go-example): one deflate strip, its IFD after the data.
    out = c.add("exporter_geotiff.tif", "exporter")
    write_exporter_geotiff(out)


def write_exporter_geotiff(path):
    cols, rows = 64, 48
    raw = pixels("int16", 1, rows, cols, seed=11)[0].astype("<i2").tobytes()
    strip = zlib.compress(raw, 6)
    md = (
        '<GDALMetadata><Item name="source">CTrees</Item><Item name="SCALE" sample="0" role="scale">0.1</Item>'
        '<Item name="OFFSET" sample="0" role="offset">0</Item><Item name="UNITTYPE" sample="0" role="unittype">Mg/ha</Item>'
        '<Item name="DESCRIPTION" sample="0" role="description">agb 2020</Item></GDALMetadata>'
    )
    shorts = lambda *v: struct.pack("<%dH" % len(v), *v)  # noqa: E731
    longs = lambda *v: struct.pack("<%dI" % len(v), *v)  # noqa: E731
    doubles = lambda *v: struct.pack("<%dd" % len(v), *v)  # noqa: E731
    nodata = b"-32768\0"
    entries = [
        (256, 4, 1, longs(cols)),
        (257, 4, 1, longs(rows)),
        (258, 3, 1, shorts(16)),
        (259, 3, 1, shorts(8)),
        (262, 3, 1, shorts(1)),
        (273, 4, 1, longs(8)),
        (277, 3, 1, shorts(1)),
        (278, 4, 1, longs(rows)),
        (279, 4, 1, longs(len(strip))),
        (284, 3, 1, shorts(1)),
        (339, 3, 1, shorts(2)),
        (33550, 12, 3, doubles(0.001, 0.001, 0)),
        (33922, 12, 6, doubles(0, 0, 0, -121.7, 39.85, 0)),
        (34735, 3, 16, shorts(1, 1, 0, 3, 1024, 0, 1, 2, 1025, 0, 1, 1, 2048, 0, 1, 4326)),
        (42112, 2, len(md) + 1, md.encode() + b"\0"),
        (42113, 2, len(nodata), nodata),
    ]
    ifd = 8 + len(strip)
    ifd += ifd & 1
    extra = ifd + 2 + 12 * len(entries) + 4
    out = bytearray(b"II" + shorts(42) + longs(ifd) + strip)
    while len(out) < ifd:
        out.append(0)
    out += shorts(len(entries))
    tail = bytearray()
    for tag, typ, count, data in entries:
        out += shorts(tag, typ) + longs(count)
        if len(data) <= 4:
            out += data.ljust(4, b"\0")
        else:
            out += longs(extra + len(tail))
            tail += data
            if len(tail) & 1:
                tail.append(0)
    out += longs(0) + tail
    open(path, "wb").write(bytes(out))


def tiff_entries(b):
    """(entry offset, tag, type, count, value offset) of the first IFD of a
    classic or BigTIFF file."""
    e = "<" if b[:2] == b"II" else ">"
    big = struct.unpack(e + "H", b[2:4])[0] == 43
    ifd = struct.unpack(e + "Q", b[8:16])[0] if big else struct.unpack(e + "I", b[4:8])[0]
    out = []
    if big:
        n = struct.unpack(e + "Q", b[ifd : ifd + 8])[0]
        p, size = ifd + 8, 20
    else:
        n = struct.unpack(e + "H", b[ifd : ifd + 2])[0]
        p, size = ifd + 2, 12
    for i in range(n):
        ent = p + i * size
        tag, typ = struct.unpack(e + "HH", b[ent : ent + 4])
        if big:
            count = struct.unpack(e + "Q", b[ent + 4 : ent + 12])[0]
            val = ent + 12
        else:
            count = struct.unpack(e + "I", b[ent + 4 : ent + 8])[0]
            val = ent + 8
        out.append((ent, tag, typ, count, val))
    return e, big, out, ifd, p + n * size


def patch_short(b, tag, value):
    """Sets a SHORT tag held in its entry."""
    e, _, entries, _, _ = tiff_entries(b)
    b = bytearray(b)
    for _, t, typ, _, val in entries:
        if t == tag:
            assert typ == 3
            b[val : val + 2] = struct.pack(e + "H", value)
            return bytes(b)
    raise KeyError(tag)


def remove_tag(b, tag):
    e, big, entries, ifd, end = tiff_entries(b)
    assert not big
    keep = [bytes(b[ent : ent + 12]) for ent, t, _, _, _ in entries if t != tag]
    b = bytearray(b)
    b[ifd : ifd + 2] = struct.pack(e + "H", len(keep))
    p = ifd + 2
    for k in keep:
        b[p : p + 12] = k
        p += 12
    b[p : p + 4] = b[end : end + 4]
    return bytes(b)


def add_tag(b, tag, typ, count, value, ifd_index=0):
    """Rewrites an IFD of a classic little-endian file at the end, with one more
    entry, sorted. value is what goes in the entry's four bytes."""
    e = "<"
    assert b[:2] == b"II" and struct.unpack("<H", b[2:4])[0] == 42
    ptr = 4
    ifd = struct.unpack("<I", b[4:8])[0]
    for _ in range(ifd_index):
        n = struct.unpack("<H", b[ifd : ifd + 2])[0]
        ptr = ifd + 2 + 12 * n
        ifd = struct.unpack("<I", b[ptr : ptr + 4])[0]
    n = struct.unpack("<H", b[ifd : ifd + 2])[0]
    entries = [b[ifd + 2 + 12 * i : ifd + 14 + 12 * i] for i in range(n)]
    next_ifd = b[ifd + 2 + 12 * n : ifd + 6 + 12 * n]
    entries.append(struct.pack(e + "HHI", tag, typ, count) + value)
    entries.sort(key=lambda x: struct.unpack("<H", x[:2])[0])
    out = bytearray(b)
    if len(out) % 2:
        out += b"\0"
    new = len(out)
    out += struct.pack("<H", len(entries)) + b"".join(entries) + next_ifd
    out[ptr : ptr + 4] = struct.pack("<I", new)
    return bytes(out)


def set_entry(b, tag, typ=None, value=None, new_tag=None, ifd_index=0):
    """Changes an entry of an IFD of a classic little-endian file in place."""
    ifd = struct.unpack("<I", b[4:8])[0]
    for _ in range(ifd_index):
        n = struct.unpack("<H", b[ifd : ifd + 2])[0]
        ifd = struct.unpack("<I", b[ifd + 2 + 12 * n : ifd + 6 + 12 * n])[0]
    n = struct.unpack("<H", b[ifd : ifd + 2])[0]
    out = bytearray(b)
    for i in range(n):
        ent = ifd + 2 + 12 * i
        if struct.unpack("<H", b[ent : ent + 2])[0] == tag:
            if new_tag is not None:
                out[ent : ent + 2] = struct.pack("<H", new_tag)
            if typ is not None:
                out[ent + 2 : ent + 4] = struct.pack("<H", typ)
            if value is not None:
                out[ent + 8 : ent + 12] = value
            return bytes(out)
    raise KeyError(tag)


def old_lzw(data):
    """Encodes bytes with the old bit-reversed LZW codes, by clearing the table so
    often that only literals are needed."""
    bits = 0
    nbits = 0
    out = bytearray()

    def put(code):
        nonlocal bits, nbits
        bits |= code << nbits
        nbits += 9
        while nbits >= 8:
            out.append(bits & 0xff)
            bits >>= 8
            nbits -= 8

    for i, v in enumerate(data):
        if i % 100 == 0:
            put(256)
        put(v)
    put(257)
    if nbits:
        out.append(bits & 0xff)
    return bytes(out)


def set_first_ifd_next(b, next_off):
    e, big, entries, ifd, end = tiff_entries(b)
    b = bytearray(b)
    if big:
        b[end : end + 8] = struct.pack(e + "Q", next_off)
    else:
        b[end : end + 4] = struct.pack(e + "I", next_off)
    return bytes(b)


def gen_edge(c):
    """Files changed by hand, for what GDAL's writers don't produce, and files both
    sides have to refuse."""
    def write(name, data, **kw):
        out = c.add(name, "edge", **kw)
        open(out, "wb").write(data)

    with tempfile.TemporaryDirectory() as td:
        src = os.path.join(td, "s.tif")
        with rasterio.open(src, "w", driver="GTiff", width=W, height=H, count=1, dtype="uint16", compress="DEFLATE", tiled=True, blockxsize=BLOCK, blockysize=BLOCK) as d:
            d.write(pixels("uint16", 1, seed=12))
        base = open(src, "rb").read()
        # The other tag for Deflate.
        write("edge_deflate_32946.tif", patch_short(base, 259, 32946), note="old Deflate tag")

        with rasterio.open(src, "w", driver="GTiff", width=W, height=H, count=1, dtype="uint16", compress="PACKBITS", tiled=True, blockxsize=BLOCK, blockysize=BLOCK) as d:
            d.write(pixels("uint16", 1, seed=13))
        pb = open(src, "rb").read()
        write("edge_truncated.tif", base[: len(base) // 2], note="data cut off", expect="read_error")
        write("edge_tiff_header_only.tif", base[:8], note="only a header")
        write("edge_empty_ifd.tif", base[:4] + struct.pack("<I", 8) + b"\0\0\0\0\0\0", note="no tags")
        write("edge_not_tiff.tif", b"this is not a TIFF file at all, but it is long enough", note="not a TIFF")
        write("edge_short.tif", b"II", note="too short")
        write("edge_bad_magic.tif", b"II\x2a\x01" + base[4:], note="bad version")
        write("edge_no_width.tif", remove_tag(base, 256), note="no ImageWidth")
        write("edge_no_offsets.tif", remove_tag(base, 324), note="no TileOffsets")
        write("edge_no_counts.tif", remove_tag(pb, 325), note="no TileByteCounts, compressed")
        # IFD chains.
        _, _, _, ifd, _ = tiff_entries(base)
        write("edge_ifd_loop.tif", set_first_ifd_next(base, ifd), note="IFD points at itself")
        write("edge_ifd_past_end.tif", set_first_ifd_next(base, len(base) + 1000), note="next IFD past the end")

        # Corrupt tile bytes: a stream both decoders reject.
        with rasterio.open(src, "w", driver="GTiff", width=W, height=H, count=1, dtype="uint8", compress="LZW", tiled=True, blockxsize=BLOCK, blockysize=BLOCK) as d:
            d.write(pixels("uint8", 1, seed=14))
        lzw = bytearray(open(src, "rb").read())
        with rasterio.open(src) as d:
            off = int(d.get_tag_item("BLOCK_OFFSET_1_1", "TIFF", bidx=1))
            size = int(d.get_tag_item("BLOCK_SIZE_1_1", "TIFF", bidx=1))
        lzw[off : off + size] = bytes(size)
        write("edge_lzw_garbage.tif", bytes(lzw), note="a zeroed LZW tile", expect="read_error")

        # Tags GDAL's writers don't produce.
        with rasterio.open(src, "w", driver="GTiff", width=W, height=H, count=1, dtype="uint16", tiled=True, blockxsize=BLOCK, blockysize=BLOCK) as d:
            d.write(pixels("uint16", 1, seed=17))
        none = open(src, "rb").read()
        write("edge_fillorder2.tif", add_tag(none, 266, 3, 1, struct.pack("<HH", 2, 0)), note="FillOrder 2")
        write("edge_no_counts_none.tif", remove_tag(none, 325), note="no TileByteCounts, uncompressed")
        write("edge_predictor_on_none.tif", add_tag(none, 317, 3, 1, struct.pack("<HH", 2, 0)), note="predictor tag without a codec that has one")
        write("edge_predictor_on_packbits.tif", add_tag(pb, 317, 3, 1, struct.pack("<HH", 2, 0)), note="predictor tag on PackBits")
        write("edge_predictor3_on_int.tif", patch_short(add_tag(base, 317, 3, 1, struct.pack("<HH", 1, 0)), 317, 3), note="floating point predictor on integers", expect="read_error")
        write("edge_predictor9.tif", patch_short(add_tag(base, 317, 3, 1, struct.pack("<HH", 1, 0)), 317, 9), note="unknown predictor", expect="read_error")
        write("edge_duplicate_tag.tif", add_tag(none, 339, 3, 1, struct.pack("<HH", 2, 0)), note="SampleFormat twice")
        write("edge_software.tif", add_tag(none, 305, 2, 4, b"abc\0"), note="a short ASCII tag")
        write("edge_width_long.tif", set_entry(set_entry(none, 256, typ=4, value=struct.pack("<I", W)), 257, typ=4, value=struct.pack("<I", H)), note="dimensions as LONG")

        # Overviews marked with the old SubfileType tag.
        with rasterio.open(src, "w", driver="GTiff", width=W, height=H, count=1, dtype="uint8", tiled=True, blockxsize=BLOCK, blockysize=BLOCK) as d:
            d.write(pixels("uint8", 1, seed=18))
            d.build_overviews([2], Resampling.nearest)
        ovr = open(src, "rb").read()
        write("edge_old_subfiletype.tif", set_entry(ovr, 254, typ=3, value=struct.pack("<HH", 2, 0), new_tag=255, ifd_index=1), note="the old SubfileType")

        # One strip of old-style LZW codes.
        strip_rows = pixels("uint8", 1, seed=19).tobytes()
        comp = old_lzw(strip_rows)
        hdr = bytearray(b"II*\0\0\0\0\0")
        hdr += comp
        if len(hdr) % 2:
            hdr += b"\0"
        ifd_off = len(hdr)
        hdr[4:8] = struct.pack("<I", ifd_off)
        ents = [(256, 3, 1, W), (257, 3, 1, H), (258, 3, 1, 8), (259, 3, 1, 5), (262, 3, 1, 1), (273, 4, 1, 8), (277, 3, 1, 1), (278, 3, 1, H), (279, 4, 1, len(comp))]
        hdr += struct.pack("<H", len(ents))
        for t, ty, cnt, v in ents:
            hdr += struct.pack("<HHI", t, ty, cnt) + (struct.pack("<HH", v, 0) if ty == 3 else struct.pack("<I", v))
        hdr += struct.pack("<I", 0)
        write("edge_lzw_old_codes.tif", bytes(hdr), note="old-style LZW")

    # What this reader doesn't do: valid files it refuses clearly.
    #
    # GDAL's LERC encoder leaves the last 4 bytes of its Lerc2 blob unwritten, and
    # the blob's checksum covers them. They hold whatever was in memory, so the two
    # LERC files can differ from one run to the next: unsupported_lerc.tif in
    # those 4 bytes and the checksum, and unsupported_lerc_deflate.tif after
    # compression, in its size too. GDAL reads the same pixels from every copy, and
    # geotiff-go refuses LERC. A request names a file by its hash, though, so a
    # changed copy changes the keys of its recordings.
    for comp in ("JPEG", "LERC", "LERC_DEFLATE", "CCITTFAX4"):
        out = c.add("unsupported_%s.tif" % comp.lower(), "unsupported", compress=comp)
        kw = {"NBITS": 1} if comp.startswith("CCITT") else {}
        with rasterio.open(out, "w", driver="GTiff", width=W, height=H, count=1, dtype="uint8", compress=comp, **kw) as d:
            a = pixels("uint8", 1, seed=15)
            d.write(a if not comp.startswith("CCITT") else (a & 1))
    for bits in (1, 2, 4, 12):
        dtype = "uint8" if bits < 8 else "uint16"
        out = c.add("unsupported_nbits%d.tif" % bits, "unsupported", nbits=bits)
        with rasterio.open(out, "w", driver="GTiff", width=W, height=H, count=1, dtype=dtype, NBITS=bits) as d:
            d.write(pixels(dtype, 1, seed=16) & ((1 << bits) - 1))
    out = c.add("unsupported_float16.tif", "unsupported", nbits=16)
    with rasterio.open(out, "w", driver="GTiff", width=W, height=H, count=1, dtype="float32", NBITS=16) as d:
        d.write(np.ones((1, H, W), "float32"))
    out = c.add("unsupported_complex.tif", "unsupported", dtype="complex64")
    with rasterio.open(out, "w", driver="GTiff", width=W, height=H, count=1, dtype="complex64") as d:
        d.write(np.ones((1, H, W), "complex64"))


def gen_invalid_cogs(c):
    """Files GDAL's COG validator rejects or warns about, each for one reason."""
    # A plain tiled file with overviews and data before IFDs.
    data = bands_of_ramps("uint8", 700, 1000)
    out = c.add("val_big_striped.tif", "validate", note="greater than 512xH, not tiled, no overviews")
    with rasterio.open(out, "w", driver="GTiff", width=1100, height=700, count=1, dtype="uint8", tiled=False, blockysize=700, compress="DEFLATE") as d:
        d.write(np.zeros((1, 700, 1100), "uint8"))
    out = c.add("val_tiled_no_overviews.tif", "validate", note="large and tiled, no overviews")
    with rasterio.open(out, "w", driver="GTiff", width=1000, height=700, count=1, dtype="uint8", tiled=True, blockxsize=256, blockysize=256, compress="DEFLATE") as d:
        d.write(data)
    out = c.add("val_ovr_after_data.tif", "validate", note="overviews appended after the data")
    with rasterio.open(out, "w", driver="GTiff", width=1000, height=700, count=1, dtype="uint8", tiled=True, blockxsize=256, blockysize=256, compress="DEFLATE") as d:
        d.write(data)
        d.build_overviews([2, 4], Resampling.nearest)
    out = c.add("val_small_ok.tif", "validate", note="small tiled file")
    with rasterio.open(out, "w", driver="GTiff", width=100, height=100, count=1, dtype="uint8", tiled=True, blockxsize=64, blockysize=64) as d:
        d.write(pixels("uint8", 1, 100, 100, seed=21))

    with tempfile.TemporaryDirectory() as td:
        src = os.path.join(td, "s.tif")
        with rasterio.open(src, "w", driver="GTiff", width=1000, height=700, count=1, dtype="uint8") as d:
            d.write(data)
        good = os.path.join(td, "g.tif")
        gdal_copy(src, good, driver="COG", compress="LZW", blocksize=256, overview_resampling="NEAREST")
        b = open(good, "rb").read()
        out = c.add("val_good.tif", "validate", note="a good COG")
        open(out, "wb").write(b)

        e, big, entries, ifd, end = tiff_entries(b)
        off_entry = next(x for x in entries if x[1] == 324)
        cnt_entry = next(x for x in entries if x[1] == 325)
        arr = struct.unpack(e + "I", b[off_entry[4] : off_entry[4] + 4])[0]
        first_tile = struct.unpack(e + "I", b[arr : arr + 4])[0]
        cnt_arr = struct.unpack(e + "I", b[cnt_entry[4] : cnt_entry[4] + 4])[0]
        first_size = struct.unpack(e + "I", b[cnt_arr : cnt_arr + 4])[0]

        bad = bytearray(b)
        bad[first_tile - 4 : first_tile] = struct.pack("<I", first_size + 1)
        out = c.add("val_bad_leader.tif", "validate", note="wrong leader")
        open(out, "wb").write(bytes(bad))

        bad = bytearray(b)
        bad[first_tile + first_size] ^= 0xff
        out = c.add("val_bad_trailer.tif", "validate", note="wrong trailer")
        open(out, "wb").write(bytes(bad))

        bad = bytearray(b)
        i = bad.find(b"KNOWN_INCOMPATIBLE_EDITION=NO\n ")
        bad[i : i + len(b"KNOWN_INCOMPATIBLE_EDITION=NO\n ")] = b"KNOWN_INCOMPATIBLE_EDITION=YES\n"
        out = c.add("val_incompatible_edition.tif", "validate", note="edited in place")
        open(out, "wb").write(bytes(bad))

        # Swap the order of the two first overview IFDs' sizes in the chain.
        bad = bytearray(b)
        # Swap the first two tile offsets of the main image: blocks out of order.
        arr_bytes = b[arr : arr + 8]
        bad[arr : arr + 8] = arr_bytes[4:] + arr_bytes[:4]
        cnt_bytes = b[cnt_arr : cnt_arr + 8]
        bad[cnt_arr : cnt_arr + 8] = cnt_bytes[4:] + cnt_bytes[:4]
        out = c.add("val_blocks_out_of_order.tif", "validate", note="tiles out of row-major order")
        open(out, "wb").write(bytes(bad))

    # Layouts GDAL can write with a mask or with BigTIFF.
    with rasterio.Env(GDAL_TIFF_INTERNAL_MASK=True):
        with tempfile.TemporaryDirectory() as td:
            src = os.path.join(td, "s.tif")
            mask = np.full((700, 1000), 255, "uint8")
            mask[10:20, 10:20] = 0
            with rasterio.open(src, "w", driver="GTiff", width=1000, height=700, count=1, dtype="uint8", tiled=True, blockxsize=256, blockysize=256) as d:
                d.write(data)
                d.write_mask(mask)
            out = c.add("val_mask_good.tif", "validate", note="a good COG with a mask")
            gdal_copy(src, out, driver="COG", compress="LZW", blocksize=256, overview_resampling="NEAREST")
            b = open(out, "rb").read()
            bad = bytearray(b)
            # Break the first block of the main image's mask: not after its imagery.
            e, big, entries, ifd, end = tiff_entries(b)
            n_e = struct.unpack(e + "I", b[end : end + 4])[0]
            n = struct.unpack(e + "H", b[n_e : n_e + 2])[0]
            for i in range(n):
                ent = n_e + 2 + 12 * i
                tag = struct.unpack(e + "H", b[ent : ent + 2])[0]
                if tag == 324:
                    arr = struct.unpack(e + "I", b[ent + 8 : ent + 12])[0]
                    v = struct.unpack(e + "I", b[arr : arr + 4])[0]
                    bad[arr : arr + 4] = struct.pack(e + "I", v + 4)
            out = c.add("val_mask_misplaced.tif", "validate", note="mask block not after its imagery")
            open(out, "wb").write(bytes(bad))


def main(argv):
    here = os.path.dirname(os.path.abspath(__file__))
    root = tempfile.mkdtemp(prefix="geotiff-corpus-")
    try:
        c = Corpus(root)
        for gen in (gen_matrix, gen_cog_overviews, gen_cog_options, gen_overviews, gen_nodata_sparse, gen_masks, gen_georef, gen_metadata, gen_other_writers, gen_edge, gen_invalid_cogs):
            gen(c)
            print(gen.__name__, len(c.manifest), file=sys.stderr)
        manifest = {"gdal": rasterio.__gdal_version__, "rasterio": rasterio.__version__, "files": c.manifest}
        out = os.path.join(here, "testdata", "corpus.zip")
        os.makedirs(os.path.dirname(out), exist_ok=True)
        total = 0
        with zipfile.ZipFile(out + ".tmp", "w", zipfile.ZIP_DEFLATED, compresslevel=9) as z:
            z.writestr(zipfile.ZipInfo("manifest.json", (2026, 1, 1, 0, 0, 0)), json.dumps(manifest, indent=0, sort_keys=True), zipfile.ZIP_DEFLATED)
            for name in sorted(c.manifest):
                data = open(c.path(name), "rb").read()
                total += len(data)
                zi = zipfile.ZipInfo(name, (2026, 1, 1, 0, 0, 0))
                z.writestr(zi, data, zipfile.ZIP_DEFLATED, 9)
        os.replace(out + ".tmp", out)
        print("%d files, %d bytes, %d in the zip" % (len(c.manifest), total, os.path.getsize(out)), file=sys.stderr)
    finally:
        shutil.rmtree(root)


if __name__ == "__main__":
    main(sys.argv)
