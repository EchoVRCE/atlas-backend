package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// Echo VR textures from a PNG, in the two forms EVR-Runtime's AtlasCDN client serves (runtime/src/cdn,
// runtime/src/friends/friends_package.h in EVR-Runtime, and the EchoVR Texture Editor agree on these layouts):
//
//	PC:    descriptor (resource type 4a4c32c49300b8a0), 256 bytes: 192 bytes of 0xff, then u32s
//	         1, width, height, 1, mip count, 0, DXGI format, 0, 0, 0, width, height, 1, payload bytes, row pitch, 0
//	       payload (beac1969cb7b8861): a DDS file, DX10 header, one 2D B8G8R8A8_UNORM_SRGB (91) image, or _UNORM (87)
//	       for pattern art (stock patterns are BC1_UNORM; icons, decals, tags and posters are _SRGB formats).
//	Quest: descriptor (e2efe7289d5985b8), 248 bytes: the same fields without the row pitch (format kept at 87);
//	       payload (489bb35d53ca50e9): raw ASTC 8x8 blocks, no header.
//
// One mip, as the runtime's own textures (FRIENDS pictures, the magenta content test) that are proven in game.
// ASTC: astcenc (EVR_ASTCENC = path to astcenc(-avx2).exe, run with -cs like the Texture Editor) when configured,
// else a built-in encoder of one solid colour per 8x8 block (valid ASTC, coarse: fine for a preview, not for art).

const (
	texTypePCDescriptor    = "4a4c32c49300b8a0"
	texTypePCPayload       = "beac1969cb7b8861"
	texTypeQuestDescriptor = "e2efe7289d5985b8"
	texTypeQuestPayload    = "489bb35d53ca50e9"
	texDXGIB8G8R8A8        = 87
	texDXGIB8G8R8A8SRGB    = 91 // the stock icons, decals, tags and posters are sRGB formats (BC7/BC3/BC1 _SRGB)
	texASTCBlock           = 8
	texMaxSide             = 4096
	texMaxPNGBytes         = 32 << 20
	astcencEnv             = "EVR_ASTCENC"
)

// texFit says how a picture becomes the texture's size.
type texFit struct {
	W, H  int  // target size; 0 = keep the picture's (scaled down to MaxSide)
	Cover bool // crop to the target aspect instead of letterboxing
	Max   int  // largest side when W/H are 0
}

// EncodedTexture is one platform's two files.
type EncodedTexture struct {
	Platform   string // pc | quest
	Descriptor []byte
	Payload    []byte
	Width      int
	Height     int
	Encoder    string // b8g8r8a8 | astcenc | astc-solid
}

// decodePNG reads a PNG of at most texMaxPNGBytes and texMaxSide x texMaxSide.
func decodePNG(b []byte) (*image.NRGBA, error) {
	if len(b) > texMaxPNGBytes {
		return nil, fmt.Errorf("the PNG is larger than %d MiB", texMaxPNGBytes>>20)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		return nil, errors.New("not a PNG")
	}
	if cfg.Width < 1 || cfg.Height < 1 || cfg.Width > texMaxSide || cfg.Height > texMaxSide {
		return nil, fmt.Errorf("the PNG must be 1-%d pixels on each side", texMaxSide)
	}
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, errors.New("the PNG could not be decoded")
	}
	out := image.NewNRGBA(img.Bounds())
	draw.Draw(out, out.Bounds(), img, img.Bounds().Min, draw.Src)
	return out, nil
}

// fitImage scales (bilinear; box-averaged when shrinking a lot) the picture to the fit.
func fitImage(src *image.NRGBA, fit texFit) *image.NRGBA {
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	tw, th := fit.W, fit.H
	if tw == 0 || th == 0 {
		max := fit.Max
		if max == 0 {
			max = 2048
		}
		tw, th = sw, sh
		if tw > max || th > max {
			if tw >= th {
				th = max * th / tw
				tw = max
			} else {
				tw = max * tw / th
				th = max
			}
		}
		if tw < 1 {
			tw = 1
		}
		if th < 1 {
			th = 1
		}
		if tw == sw && th == sh {
			return src
		}
		return resample(src, src.Bounds(), tw, th)
	}
	// A fixed size: crop to its aspect (cover) or letterbox on transparent (contain).
	if fit.Cover {
		crop := src.Bounds()
		if sw*th > sh*tw { // too wide
			w := sh * tw / th
			crop.Min.X += (sw - w) / 2
			crop.Max.X = crop.Min.X + w
		} else {
			h := sw * th / tw
			crop.Min.Y += (sh - h) / 2
			crop.Max.Y = crop.Min.Y + h
		}
		return resample(src, crop, tw, th)
	}
	w, h := tw, th
	if sw*th > sh*tw {
		h = tw * sh / sw
	} else {
		w = th * sw / sh
	}
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	scaled := resample(src, src.Bounds(), w, h)
	out := image.NewNRGBA(image.Rect(0, 0, tw, th))
	draw.Draw(out, image.Rect((tw-w)/2, (th-h)/2, (tw-w)/2+w, (th-h)/2+h), scaled, image.Point{}, draw.Src)
	return out
}

// resample averages the source pixels that fall in each target pixel (area filter), with alpha-weighted colour.
func resample(src *image.NRGBA, r image.Rectangle, tw, th int) *image.NRGBA {
	out := image.NewNRGBA(image.Rect(0, 0, tw, th))
	rw, rh := r.Dx(), r.Dy()
	for y := 0; y < th; y++ {
		y0 := r.Min.Y + y*rh/th
		y1 := r.Min.Y + (y+1)*rh/th
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for x := 0; x < tw; x++ {
			x0 := r.Min.X + x*rw/tw
			x1 := r.Min.X + (x+1)*rw/tw
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var sr, sg, sb, sa, n uint64
			for yy := y0; yy < y1; yy++ {
				i := src.PixOffset(x0, yy)
				for xx := x0; xx < x1; xx++ {
					a := uint64(src.Pix[i+3])
					sr += uint64(src.Pix[i]) * a
					sg += uint64(src.Pix[i+1]) * a
					sb += uint64(src.Pix[i+2]) * a
					sa += a
					n++
					i += 4
				}
			}
			o := out.PixOffset(x, y)
			if sa > 0 {
				out.Pix[o] = uint8(sr / sa)
				out.Pix[o+1] = uint8(sg / sa)
				out.Pix[o+2] = uint8(sb / sa)
			}
			out.Pix[o+3] = uint8(sa / n)
		}
	}
	return out
}

// pcDDS is a DDS file of one 2D B8G8R8A8 image with a DX10 header.
func pcDDS(img *image.NRGBA, format uint32) []byte {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	b := make([]byte, 148, 148+w*h*4)
	copy(b, "DDS ")
	le := binary.LittleEndian
	le.PutUint32(b[4:], 124)
	le.PutUint32(b[8:], 0x0002100F) // caps, height, width, pitch, pixel format, mip count
	le.PutUint32(b[12:], uint32(h))
	le.PutUint32(b[16:], uint32(w))
	le.PutUint32(b[20:], uint32(w*4))
	le.PutUint32(b[24:], 1)
	le.PutUint32(b[28:], 1)
	le.PutUint32(b[76:], 32)
	le.PutUint32(b[80:], 4) // FOURCC
	copy(b[84:], "DX10")
	le.PutUint32(b[108:], 0x1000)
	le.PutUint32(b[128:], format)
	le.PutUint32(b[132:], 3) // 2D
	le.PutUint32(b[140:], 1) // array size
	for y := 0; y < h; y++ {
		row := img.Pix[img.PixOffset(0, y) : img.PixOffset(0, y)+w*4]
		for x := 0; x < w*4; x += 4 {
			b = append(b, row[x+2], row[x+1], row[x], row[x+3])
		}
	}
	return b
}

func texDescriptor(size, w, h, payload int, pitch bool, format uint32) []byte {
	b := bytes.Repeat([]byte{0xff}, size)
	fields := []uint32{1, uint32(w), uint32(h), 1, 1, 0, format, 0, 0, 0, uint32(w), uint32(h), 1, uint32(payload)}
	if pitch {
		fields = append(fields, uint32(w*4), 0)
	}
	for i, v := range fields {
		binary.LittleEndian.PutUint32(b[192+4*i:], v)
	}
	return b
}

// EncodePCTexture: the 256-byte descriptor and the DDS payload. srgb: B8G8R8A8_UNORM_SRGB (91), what the stock
// icons, decals, tags and posters are (as BC7/BC3/BC1 _SRGB); else B8G8R8A8_UNORM (87), like stock pattern art (BC1).
func EncodePCTexture(img *image.NRGBA, srgb bool) EncodedTexture {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	format, enc := uint32(texDXGIB8G8R8A8), "b8g8r8a8"
	if srgb {
		format, enc = texDXGIB8G8R8A8SRGB, "b8g8r8a8_srgb"
	}
	payload := pcDDS(img, format)
	return EncodedTexture{Platform: "pc", Descriptor: texDescriptor(256, w, h, len(payload), true, format), Payload: payload, Width: w, Height: h, Encoder: enc}
}

// EncodeQuestTexture: the 248-byte descriptor and raw ASTC 8x8 blocks.
func EncodeQuestTexture(ctx context.Context, img *image.NRGBA, astcenc string) EncodedTexture {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	payload, enc := []byte(nil), "astc-solid"
	if astcenc != "" {
		if p, err := runASTCEnc(ctx, img, astcenc); err == nil {
			payload, enc = p, "astcenc"
		}
	}
	if payload == nil {
		payload = astcSolidBlocks(img)
	}
	return EncodedTexture{Platform: "quest", Descriptor: texDescriptor(248, w, h, len(payload), false, texDXGIB8G8R8A8), Payload: payload, Width: w, Height: h, Encoder: enc}
}

// astcSolidBlocks encodes each 8x8 block as an LDR void-extent block of its average colour.
func astcSolidBlocks(img *image.NRGBA) []byte {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	bw, bh := (w+texASTCBlock-1)/texASTCBlock, (h+texASTCBlock-1)/texASTCBlock
	out := make([]byte, 0, bw*bh*16)
	for by := 0; by < bh; by++ {
		for bx := 0; bx < bw; bx++ {
			var s [4]uint64
			n := uint64(0)
			for y := by * texASTCBlock; y < (by+1)*texASTCBlock && y < h; y++ {
				for x := bx * texASTCBlock; x < (bx+1)*texASTCBlock && x < w; x++ {
					i := img.PixOffset(x, y)
					for c := 0; c < 4; c++ {
						s[c] += uint64(img.Pix[i+c])
					}
					n++
				}
			}
			var blk [16]byte
			binary.LittleEndian.PutUint64(blk[0:], 0xFFFFFFFFFFFFFDFC)
			for c := 0; c < 4; c++ {
				binary.LittleEndian.PutUint16(blk[8+2*c:], uint16(s[c]/n*257))
			}
			out = append(out, blk[:]...)
		}
	}
	return out
}

func runASTCEnc(ctx context.Context, img *image.NRGBA, exe string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "evr-astc-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	in, out := filepath.Join(dir, "in.png"), filepath.Join(dir, "out.astc")
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	if err := os.WriteFile(in, buf.Bytes(), 0o600); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, exe, "-cs", in, out, "8x8", "-medium", "-silent").Run(); err != nil {
		return nil, fmt.Errorf("astcenc: %w", err)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		return nil, err
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	want := ((w + 7) / 8) * ((h + 7) / 8) * 16
	if len(b) == want+16 && bytes.Equal(b[:4], []byte{0x13, 0xAB, 0xA1, 0x5C}) {
		b = b[16:]
	}
	if len(b) != want {
		return nil, fmt.Errorf("astcenc wrote %d bytes, want %d", len(b), want)
	}
	return b, nil
}
