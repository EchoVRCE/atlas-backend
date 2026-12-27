package server

// Booth icons for colour items, drawn the way the game's own are (128 x 128, measured from the stock icons):
//
//   - Tint: the second colour fills the tile, the first fills the lower-right corner triangle (x + y > ~182). Stock
//     tint_neutral_b_default: fill = its colours[1], corner = colours[0].
//   - Emissive: a left-to-right gradient. One colour: solid. Two: stops at x = 50 and 92. Three: 48, 76, 106. More:
//     evenly spaced from 44 to 108. Blended in linear light, encoded sRGB (fits the stock gradients to ~5/255).
//   - Emissive, "splat" style (the newer stock emissives, e.g. rwd_emissive_0023): a top-to-bottom gradient, first
//     colour on top, blended in sRGB along splatProfile (median of the stock icons), with a white paint splat in the
//     top-right corner. evr_assets_thumbsplat.png is that splat (and its drop shadow) as a grey + alpha overlay, fitted
//     across the stock splat icons (mean residual 0.3/255).
//
// Pixels are colour x 255 with no gamma step, as in the stock icons (whose textures are sRGB formats).
// evr_assets_thumbmask.png carries the stock shapes: R = the tint's corner blend (anti-aliased diagonal), G = the
// emissive tiles' rounded-corner alpha, A = the tint tiles' rounded-corner alpha.

import (
	"bytes"
	_ "embed"
	"image"
	"image/color"
	"image/png"
	"math"
	"sync"
)

//go:embed evr_assets_thumbmask.png
var thumbMaskPNG []byte

//go:embed evr_assets_thumbsplat.png
var thumbSplatPNG []byte

var (
	thumbMaskOnce sync.Once
	thumbMask     *image.NRGBA
	thumbSplat    *image.NRGBA
)

const thumbSide = 128

func decodeThumbPNG(name string, b []byte) *image.NRGBA {
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		panic(name + ": " + err.Error())
	}
	m := image.NewNRGBA(image.Rect(0, 0, thumbSide, thumbSide))
	for y := 0; y < thumbSide; y++ {
		for x := 0; x < thumbSide; x++ {
			m.Set(x, y, img.At(x, y))
		}
	}
	return m
}

func loadThumbMask() *image.NRGBA {
	thumbMaskOnce.Do(func() {
		thumbMask = decodeThumbPNG("evr_assets_thumbmask.png", thumbMaskPNG)
		thumbSplat = decodeThumbPNG("evr_assets_thumbsplat.png", thumbSplatPNG)
	})
	return thumbMask
}

func unit8(v float64) uint8 {
	return uint8(math.Round(math.Max(0, math.Min(1, v)) * 255))
}

func srgbToLinear(c float64) float64 {
	if c <= 0.04045 {
		return c / 12.92
	}
	return math.Pow((c+0.055)/1.055, 2.4)
}

func linearToSRGB(c float64) float64 {
	if c <= 0.0031308 {
		return c * 12.92
	}
	return 1.055*math.Pow(c, 1/2.4) - 0.055
}

func emissiveStops(n int) []float64 {
	switch n {
	case 1:
		return []float64{0}
	case 2:
		return []float64{50, 92}
	case 3:
		return []float64{48, 76, 106}
	}
	out := make([]float64, n)
	for i := range out {
		out[i] = 44 + 64*float64(i)/float64(n-1)
	}
	return out
}

// emissiveAt: the gradient's colour at pixel column x (centre x + 0.5).
func emissiveAt(colors [][3]float32, stops []float64, x float64) [3]float64 {
	c := func(i int) [3]float64 {
		return [3]float64{float64(colors[i][0]), float64(colors[i][1]), float64(colors[i][2])}
	}
	if len(colors) == 1 || x <= stops[0] {
		return c(0)
	}
	last := len(colors) - 1
	if x >= stops[last] {
		return c(last)
	}
	k := 0
	for k < last-1 && x > stops[k+1] {
		k++
	}
	f := (x - stops[k]) / (stops[k+1] - stops[k])
	a, b := c(k), c(k+1)
	var out [3]float64
	for i := range out {
		out[i] = linearToSRGB(srgbToLinear(a[i])*(1-f) + srgbToLinear(b[i])*f)
	}
	return out
}

// splatProfile[y]: how far down the splat-style gradient row y is (0..255), measured from the stock icons.
var splatProfile = [thumbSide]uint8{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2, 2, 7, 9, 12, 16, 16, 20, 25, 28, 31, 36, 39, 44, 48, 52, 56, 61, 64, 71, 74, 79, 82, 89, 94, 97, 101, 109, 113, 117, 123, 130, 131, 137, 142, 148, 153, 156, 162, 167, 173, 176, 181, 186, 191, 195, 199, 203, 207, 212, 215, 220, 222, 227, 231, 233, 237, 240, 242, 244, 248, 251, 251, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255}

const (
	emissiveStyleSplat   = "splat"
	emissiveStyleClassic = "classic"
)

// emissiveStyle normalises a requested style; the default is the newer splat look.
func emissiveStyle(s string) string {
	if s == emissiveStyleClassic {
		return s
	}
	return emissiveStyleSplat
}

// splatAt: the splat-style gradient's colour at row y (colours spread evenly over the profile, blended in sRGB).
func splatAt(colors [][3]float32, y int) [3]float64 {
	f := float64(splatProfile[y]) / 255 * float64(len(colors)-1)
	k := min(int(f), len(colors)-2)
	if len(colors) == 1 {
		return [3]float64{float64(colors[0][0]), float64(colors[0][1]), float64(colors[0][2])}
	}
	f -= float64(k)
	var out [3]float64
	for i := range out {
		out[i] = float64(colors[k][i])*(1-f) + float64(colors[k+1][i])*f
	}
	return out
}

// colourItemIcon draws a tint's or an emissive's booth icon as a PNG (emissives in the default style).
func colourItemIcon(kind string, colors [][3]float32) []byte {
	return colourItemIconStyle(kind, "", colors)
}

// colourItemIconStyle: style picks the emissive look ("splat" or "classic"); tints ignore it.
func colourItemIconStyle(kind, style string, colors [][3]float32) []byte {
	style = emissiveStyle(style)
	mask := loadThumbMask()
	img := image.NewNRGBA(image.Rect(0, 0, thumbSide, thumbSide))
	stops := emissiveStops(max(1, len(colors)))
	for y := 0; y < thumbSide; y++ {
		for x := 0; x < thumbSide; x++ {
			m := mask.NRGBAAt(x, y)
			var rgb [3]float64
			alpha := m.A
			switch {
			case len(colors) == 0:
			case kind == "tint" && len(colors) >= 2:
				t := float64(m.R) / 255
				for i := range rgb {
					rgb[i] = float64(colors[1][i])*(1-t) + float64(colors[0][i])*t
				}
			case kind == "tint":
				rgb = [3]float64{float64(colors[0][0]), float64(colors[0][1]), float64(colors[0][2])}
			case style == emissiveStyleClassic || len(colors) == 1: // the stock one-colour emissives are plain tiles
				alpha = m.G
				rgb = emissiveAt(colors, stops, float64(x)+0.5)
			default: // emissive, splat style
				alpha = m.G
				rgb = splatAt(colors, y)
				o := thumbSplat.NRGBAAt(x, y)
				a, grey := float64(o.A)/255, float64(o.R)/255
				for i := range rgb {
					rgb[i] = rgb[i]*(1-a) + grey*a
				}
			}
			img.SetNRGBA(x, y, color.NRGBA{unit8(rgb[0]), unit8(rgb[1]), unit8(rgb[2]), alpha})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}
