package main

// A look through the camera for the knob: about once a second the camera
// sends a small JPEG, and knobs that asked for it get it as plain pixels,
// since a knob has neither the memory nor the time to unpack JPEG.

import (
	"bytes"
	"errors"
	"image/jpeg"
	"time"
)

const (
	// The picture a knob gets: a square of this many pixels a side, two
	// bytes a pixel (RGB565, high byte first), sent in pieces of whole rows.
	previewSide = 140
	previewRows = 20
	// The first byte of a piece, which tells it from JSON.
	previewPiece = 1
	// A camera sending faster than this is not passed on.
	previewPause = 400 * time.Millisecond
	// A picture larger than this is not unpacked at all.
	previewMaxPixels = 4 << 20
)

// previewPieces turns a JPEG into the pieces for a knob: the middle square
// of the picture, shrunk. Each piece is the byte 1, its first row, its
// number of rows, and the rows' pixels.
func previewPieces(data []byte) ([][]byte, error) {
	config, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if config.Width < 8 || config.Height < 8 || config.Width*config.Height > previewMaxPixels {
		return nil, errors.New("a picture of that size is not passed on")
	}
	picture, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	bounds := picture.Bounds()
	side := min(bounds.Dx(), bounds.Dy())
	left := bounds.Min.X + (bounds.Dx()-side)/2
	top := bounds.Min.Y + (bounds.Dy()-side)/2

	pixels := make([]byte, 0, previewSide*previewSide*2)
	for y := range previewSide {
		for x := range previewSide {
			// The average of four points spread over the area this pixel
			// stands for: smoother than picking one.
			var r, g, b uint32
			for _, at := range [4][2]int{{1, 1}, {3, 1}, {1, 3}, {3, 3}} {
				sx := left + (x*4+at[0])*side/(previewSide*4)
				sy := top + (y*4+at[1])*side/(previewSide*4)
				pr, pg, pb, _ := picture.At(sx, sy).RGBA()
				r, g, b = r+pr, g+pg, b+pb
			}
			r, g, b = r>>10, g>>10, b>>10 // four 16-bit values to one of 8 bits
			value := uint16(r>>3)<<11 | uint16(g>>2)<<5 | uint16(b>>3)
			pixels = append(pixels, byte(value>>8), byte(value))
		}
	}
	var pieces [][]byte
	for row := 0; row < previewSide; row += previewRows {
		piece := []byte{previewPiece, byte(row), previewRows}
		pieces = append(pieces, append(piece, pixels[row*previewSide*2:(row+previewRows)*previewSide*2]...))
	}
	return pieces, nil
}

// WantsPreview marks a knob as one that shows what the camera sees.
func (h *Hub) WantsPreview(c *client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c.preview = true
}

// Preview passes a camera's small picture on to the knobs that want it.
func (h *Hub) Preview(data []byte) {
	h.mu.Lock()
	wanted := false
	for c := range h.knobs {
		wanted = wanted || c.preview
	}
	tooSoon := time.Since(h.lastPreview) < previewPause
	if wanted && !tooSoon {
		h.lastPreview = time.Now()
	}
	h.mu.Unlock()
	if !wanted || tooSoon {
		return
	}
	pieces, err := previewPieces(data)
	if err != nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.knobs {
		// A whole picture or none; a knob that is behind misses this one
		// rather than being cut off for it.
		if !c.preview || cap(c.out)-len(c.out) < len(pieces)+8 {
			continue
		}
		for _, piece := range pieces {
			c.send(piece)
		}
	}
}
