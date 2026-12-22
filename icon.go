package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
)

// makeIcon draws the PWA icon (same as web/icon.svg): a light envelope with
// its flap cut in, on a rust rounded square. Its edges sit on whole pixels at
// 16 and 32 px, so that it stays crisp as a tab icon.
func makeIcon(size int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	bg := color.RGBA{0xb2, 0x4f, 0x2e, 0xff}
	fg := color.RGBA{0xfb, 0xf7, 0xf4, 0xff}
	s := float64(size) / 64 // design grid is 64x64
	r := 14 * s
	f := float64(size)
	inRounded := func(x, y float64) bool {
		cx := min(max(x, r), f-r)
		cy := min(max(y, r), f-r)
		return (x-cx)*(x-cx)+(y-cy)*(y-cy) <= r*r
	}
	// distance from p to segment a-b
	seg := func(px, py, ax, ay, bx, by float64) float64 {
		dx, dy := bx-ax, by-ay
		t := max(0, min(1, ((px-ax)*dx+(py-ay)*dy)/(dx*dx+dy*dy)))
		return math.Hypot(px-ax-t*dx, py-ay-t*dy)
	}
	inRect := func(px, py, x0, y0, w, h, rr float64) bool { // rounded rect
		cx := min(max(px, x0+rr), x0+w-rr)
		cy := min(max(py, y0+rr), y0+h-rr)
		return px >= x0 && px <= x0+w && py >= y0 && py <= y0+h && (px-cx)*(px-cx)+(py-cy)*(py-cy) <= rr*rr
	}
	mix := func(a, b color.RGBA, t float64) color.RGBA {
		t = max(0, min(1, t))
		return color.RGBA{uint8(float64(a.R)*(1-t) + float64(b.R)*t), uint8(float64(a.G)*(1-t) + float64(b.G)*t), uint8(float64(a.B)*(1-t) + float64(b.B)*t), 0xff}
	}
	half := 2.25 * s // flap stroke width 4.5 on the grid
	const ss = 4     // supersampling for smooth edges
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			if !inRounded(float64(x)+0.5, float64(y)+0.5) {
				continue
			}
			light := 0.0
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					px, py := float64(x)+(float64(sx)+0.5)/ss, float64(y)+(float64(sy)+0.5)/ss
					if inRect(px, py, 12*s, 16*s, 40*s, 32*s, 4*s) &&
						min(seg(px, py, 15.5*s, 19.5*s, 32*s, 32.5*s), seg(px, py, 32*s, 32.5*s, 48.5*s, 19.5*s)) > half {
						light++
					}
				}
			}
			img.Set(x, y, mix(bg, fg, light/(ss*ss)))
		}
	}
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}
