#!/usr/bin/env python3
"""Turns the Barlow font into the pictures of letters the knob draws with.

Writes src/fonts.rs (where each letter is and how big) and src/fonts.bin (the
letters themselves, one byte of opacity per pixel). Run it again after
changing sizes or characters:

    python3 tools/make_fonts.py

Needs Pillow, and the font files in tools/fonts/ (Barlow, SIL Open Font
License; see tools/fonts/OFL.txt). They come from
https://github.com/google/fonts/tree/main/ofl/barlow.
"""
from pathlib import Path

from PIL import Image, ImageDraw, ImageFont

HERE = Path(__file__).resolve().parent
FONTS = HERE / "fonts"
OUT = HERE.parent / "src"

TEXT = "".join(chr(c) for c in range(32, 127)) + "ÄÖÜäöüßéèàç·×°–…µ±"
# name, file, pixel size, characters
SETS = [
    ("HUGE", "Barlow-Light.ttf", 150, "0123456789+"),
    ("MID", "Barlow-Regular.ttf", 64, "0123456789+"),
    ("LARGE", "Barlow-Medium.ttf", 36, TEXT),
    ("TEXT", "Barlow-Regular.ttf", 27, TEXT),
    ("SMALL", "Barlow-Regular.ttf", 21, TEXT),
]


def canvas_top(ch, font, size):
    """Row of the topmost ink of a letter drawn with the baseline at size * 2."""
    canvas = Image.new("L", (size * 3, size * 3), 0)
    ImageDraw.Draw(canvas).text((size, size * 2), ch, font=font, fill=255, anchor="ls")
    return canvas.getbbox()[1]


def main():
    blob = bytearray()
    rust = [
        "//! Letters as pictures. Made by tools/make_fonts.py; do not edit.",
        "",
        "pub struct Glyph {",
        "    pub ch: char,",
        "    pub w: u8,",
        "    pub h: u8,",
        "    /// From the pen position to the picture's left edge.",
        "    pub left: i8,",
        "    /// From the baseline up to the picture's top edge.",
        "    pub top: i16,",
        "    /// How far the pen moves on.",
        "    pub advance: u8,",
        "    /// Where the picture starts in the data.",
        "    pub at: u32,",
        "}",
        "",
        "pub struct Font {",
        "    pub glyphs: &'static [Glyph],",
        "    /// Height of a capital letter, for centring text vertically.",
        "    pub cap: i16,",
        "}",
        "",
        'pub static DATA: &[u8] = include_bytes!("fonts.bin");',
        "",
    ]
    for name, file, size, chars in SETS:
        font = ImageFont.truetype(str(FONTS / file), size)
        # What the font draws for a letter it does not have.
        blank = bytes(font.getmask("\uffff"))
        missing = []
        rows = []
        for ch in chars:
            if ch != " " and bytes(font.getmask(ch)) == blank:
                missing.append(ch)
                continue
            # Draw on a roomy canvas with the pen at (ox, oy), then cut out the ink.
            ox, oy = size, size * 2
            canvas = Image.new("L", (size * 3, size * 3), 0)
            ImageDraw.Draw(canvas).text((ox, oy), ch, font=font, fill=255, anchor="ls")
            box = canvas.getbbox()
            at = len(blob)
            if box is None:
                w = h = left = top = 0
            else:
                w, h = box[2] - box[0], box[3] - box[1]
                left, top = box[0] - ox, oy - box[1]
                blob += canvas.crop(box).tobytes()
            advance = round(font.getlength(ch))
            assert w < 256 and h < 256 and advance < 256 and -128 <= left < 128, (name, ch)
            rows.append(
                f"    Glyph {{ ch: '\\u{{{ord(ch):x}}}', w: {w}, h: {h}, left: {left}, top: {top}, advance: {advance}, at: {at} }},"
            )
        cap = size * 2 - canvas_top("H" if "H" in chars else "0", font, size)
        rust.append(f"pub static {name}: Font = Font {{")
        rust.append(f"    cap: {cap},")
        rust.append("    glyphs: &[")
        rust += ["    " + row for row in rows]
        rust.append("    ],")
        rust.append("};")
        rust.append("")
        print(f"{name}: {len(rows)} letters, capital height {cap}" + (f", not in the font: {''.join(missing)}" if missing else ""))
    (OUT / "fonts.bin").write_bytes(blob)
    (OUT / "fonts.rs").write_text("\n".join(rust))
    print(f"{len(blob)} bytes of pictures")


if __name__ == "__main__":
    main()
