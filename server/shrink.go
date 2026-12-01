package main

// A smaller copy of a photo for the vision model. What the model is charged
// for grows with the picture's area, and it names a part as well from a
// thousand pixels as from sixteen hundred. The photo that is kept stays as
// it came.

import (
	"bytes"
	"context"
	"image"
	"image/draw"
	"image/jpeg"
)

// defaultModelSide is the longer side, in pixels, of what the model is shown.
const defaultModelSide = 1024

// shrinking shows a recognizer a smaller copy of each photo.
type shrinking struct {
	inner Recognizer
	side  int
}

func (s shrinking) Recognize(ctx context.Context, photo []byte, number int) (Recognition, error) {
	return s.inner.Recognize(ctx, shrink(photo, s.side), number)
}

// shrink gives the photo with its longer side cut down to `side` pixels.
// A photo that is small enough already, or cannot be read, is given back as
// it is.
func shrink(photo []byte, side int) []byte {
	config, err := jpeg.DecodeConfig(bytes.NewReader(photo))
	if err != nil || side < 16 || max(config.Width, config.Height) <= side || config.Width*config.Height > 64<<20 {
		return photo
	}
	decoded, err := jpeg.Decode(bytes.NewReader(photo))
	if err != nil {
		return photo
	}
	bounds := decoded.Bounds()
	full := image.NewRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	draw.Draw(full, full.Bounds(), decoded, bounds.Min, draw.Src)

	w, h := bounds.Dx(), bounds.Dy()
	width, height := side, max(1, h*side/w)
	if h > w {
		width, height = max(1, w*side/h), side
	}
	small := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		// Each new pixel is the average of the block of old ones it covers.
		top, bottom := y*h/height, max((y+1)*h/height, y*h/height+1)
		for x := range width {
			left, right := x*w/width, max((x+1)*w/width, x*w/width+1)
			var r, g, b, n uint32
			for sy := top; sy < bottom; sy++ {
				row := full.Pix[sy*full.Stride+left*4 : sy*full.Stride+right*4]
				for i := 0; i < len(row); i += 4 {
					r, g, b, n = r+uint32(row[i]), g+uint32(row[i+1]), b+uint32(row[i+2]), n+1
				}
			}
			at := y*small.Stride + x*4
			small.Pix[at], small.Pix[at+1], small.Pix[at+2], small.Pix[at+3] = byte(r/n), byte(g/n), byte(b/n), 255
		}
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, small, &jpeg.Options{Quality: 85}); err != nil {
		return photo
	}
	return out.Bytes()
}
