#!/usr/bin/env python3
"""Make the clips that display/h264 and the web viewer's page check decoders with.

Writes two 64x48 pictures as Annex B access units: a key picture of four
colour quarters, and one predicted from it in which the quarters have
rotated. Each comes in the Baseline and the High profile. The colours follow the full-range matrix of MS-RDPEGFX, so a
decoder's output can be compared with plain RGB values. page.h264 is a key
picture of 320x240 pixels for the page, since graphics cards refuse small ones:
an AMD one took 128x128 but not 64x48. Copy its Base64 form, which the script
prints, into display/web/index.html. Needs ffmpeg with libx264. Run it from the
repository root:

    python3 -B scripts/h264-testclip.py
"""
import base64
import pathlib
import subprocess

WIDTH, HEIGHT = 64, 48
PAGE_WIDTH, PAGE_HEIGHT = 320, 240
QUARTERS = [(255, 0, 0), (0, 255, 0), (0, 0, 255), (192, 192, 192)]
OUT = pathlib.Path("display/h264/testclip")


def yuv(r, g, b):
    """Convert as the server does (MS-RDPEGFX 3.3.8.3.1)."""
    values = ((54 * r + 183 * g + 18 * b) >> 8,
              ((-29 * r - 99 * g + 128 * b) >> 8) + 128,
              ((128 * r - 116 * g - 12 * b) >> 8) + 128)
    return [min(max(v, 0), 255) for v in values]


def picture(colours, width=WIDTH, height=HEIGHT):
    """Return a planar 4:2:0 picture of four quarters, row by row."""
    planes = []
    for plane, (w, h) in enumerate([(width, height)] + [(width // 2, height // 2)] * 2):
        values = [yuv(*c)[plane] for c in colours]
        top = bytes([values[0]] * (w // 2) + [values[1]] * (w // 2))
        bottom = bytes([values[2]] * (w // 2) + [values[3]] * (w // 2))
        planes.append(top * (h // 2) + bottom * (h // 2))
    return b"".join(planes)


def encode(profile, width=WIDTH, height=HEIGHT):
    """Return the two pictures as access units of an H.264 profile."""
    raw = picture(QUARTERS, width, height) + picture(QUARTERS[1:] + QUARTERS[:1], width, height)
    stream = subprocess.run(
        ["ffmpeg", "-loglevel", "error", "-f", "rawvideo", "-pix_fmt", "yuv420p", "-s", f"{width}x{height}",
         "-r", "30", "-i", "-", "-c:v", "libx264", "-profile:v", profile, "-bf", "0", "-qp", "8", "-threads", "1",
         "-x264-params", "aud=1:keyint=2:scenecut=0", "-bsf:v", "filter_units=remove_types=6",
         "-f", "h264", "-"], input=raw, stdout=subprocess.PIPE, check=True).stdout
    delimiter = b"\0\0\0\1\x09"  # an access unit delimiter starts each picture
    units = [delimiter + unit for unit in stream.split(delimiter)[1:]]
    if len(units) != 2:
        raise SystemExit(f"ffmpeg made {len(units)} pictures, want 2")
    return units


def main():
    OUT.mkdir(parents=True, exist_ok=True)
    for profile, prefix in (("baseline", ""), ("high", "high-")):
        for name, unit in zip(("key.h264", "next.h264"), encode(profile)):
            path = OUT / (prefix + name)
            path.write_bytes(unit)
            print(f"{path}: {len(unit)} bytes")
    key = encode("baseline", PAGE_WIDTH, PAGE_HEIGHT)[0]
    (OUT / "page.h264").write_bytes(key)
    print(f"{OUT / 'page.h264'}: {len(key)} bytes\n{base64.b64encode(key).decode()}")


if __name__ == "__main__":
    main()
