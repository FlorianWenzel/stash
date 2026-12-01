#!/bin/sh
# Draws every screen of the knob into one picture, on this computer.
# Usage: tools/preview.sh [out.png]     (needs Python with Pillow)
set -e
cd "$(dirname "$0")/.."
OUT="$(mktemp -d)"
rustc +stable --edition 2024 -O -A dead_code tools/preview.rs -o "$OUT/preview"
"$OUT/preview" "$OUT"
python3 - "$OUT" "${1:-preview.png}" <<'PY'
import glob, sys
from PIL import Image
files = sorted(glob.glob(sys.argv[1] + "/*.ppm"))
cols = 4
rows = -(-len(files) // cols)
sheet = Image.new("RGB", (cols * 360, rows * 360), (40, 40, 40))
for i, f in enumerate(files):
    sheet.paste(Image.open(f), (i % cols * 360, i // cols * 360))
sheet.save(sys.argv[2])
print(sys.argv[2], len(files), "screens")
PY
rm -rf "$OUT"
