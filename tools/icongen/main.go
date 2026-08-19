// icongen renders the DitherForge app icon: an isometric cube whose three
// visible faces are filled with ordered-dither (Bayer 8x8) two-color
// gradients, outlined in navy, on a transparent background.
//
// Usage: go run ./tools/icongen [-size 1024] [-o build/appicon.png]
package main

import (
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
)

var bayer8 = [8][8]int{
	{0, 32, 8, 40, 2, 34, 10, 42},
	{48, 16, 56, 24, 50, 18, 58, 26},
	{12, 44, 4, 36, 14, 46, 6, 38},
	{60, 28, 52, 20, 62, 30, 54, 22},
	{3, 35, 11, 43, 1, 33, 9, 41},
	{51, 19, 59, 27, 49, 17, 57, 25},
	{15, 47, 7, 39, 13, 45, 5, 37},
	{63, 31, 55, 23, 61, 29, 53, 21},
}

type pt struct{ x, y float64 }

type face struct {
	poly   []pt
	a, b   color.NRGBA // gradient endpoints (a at yMin, b at yMax)
	y0, y1 float64
}

func hex(s string) color.NRGBA {
	var r, g, b uint8
	fmt.Sscanf(s, "#%02x%02x%02x", &r, &g, &b)
	return color.NRGBA{r, g, b, 255}
}

func inPoly(p pt, poly []pt) bool {
	in := false
	for i, j := 0, len(poly)-1; i < len(poly); j, i = i, i+1 {
		if (poly[i].y > p.y) != (poly[j].y > p.y) &&
			p.x < (poly[j].x-poly[i].x)*(p.y-poly[i].y)/(poly[j].y-poly[i].y)+poly[i].x {
			in = !in
		}
	}
	return in
}

func distSeg(p, a, b pt) float64 {
	vx, vy := b.x-a.x, b.y-a.y
	wx, wy := p.x-a.x, p.y-a.y
	t := (wx*vx + wy*vy) / (vx*vx + vy*vy)
	t = math.Max(0, math.Min(1, t))
	dx, dy := wx-t*vx, wy-t*vy
	return math.Hypot(dx, dy)
}

func main() {
	size := flag.Int("size", 1024, "output image size in pixels")
	out := flag.String("o", "build/appicon.png", "output PNG path")
	flag.Parse()

	const ss = 2 // supersampling factor
	S := *size * ss
	fs := float64(S)

	cx, cy := fs/2, fs*0.527
	R := fs * 0.44
	s3 := math.Sqrt(3) / 2

	T := pt{cx, cy - R}
	UL := pt{cx - R*s3, cy - R/2}
	UR := pt{cx + R*s3, cy - R/2}
	M := pt{cx, cy}
	B := pt{cx, cy + R}
	LL := pt{cx - R*s3, cy + R/2}
	LR := pt{cx + R*s3, cy + R/2}

	faces := []face{
		{[]pt{T, UR, M, UL}, hex("#3fe3f2"), hex("#4440e0"), T.y, M.y},
		{[]pt{UL, M, B, LL}, hex("#ffb427"), hex("#e8351e"), UL.y, B.y},
		{[]pt{M, UR, LR, B}, hex("#f04fb4"), hex("#6c22c4"), UR.y, B.y},
	}

	outline := [][2]pt{
		{T, UL}, {UL, LL}, {LL, B}, {B, LR}, {LR, UR}, {UR, T}, // hexagon
		{UL, M}, {UR, M}, {M, B}, // internal cube edges
	}
	hexPoly := []pt{T, UL, LL, B, LR, UR}

	navy := hex("#201a66")
	strokeW := fs * 0.030
	cell := fs / 56 // dither block size

	img := image.NewNRGBA(image.Rect(0, 0, S, S))
	for y := 0; y < S; y++ {
		for x := 0; x < S; x++ {
			p := pt{float64(x) + 0.5, float64(y) + 0.5}
			if !inPoly(p, hexPoly) {
				// Transparent unless within the outline stroke of an edge.
				min := math.Inf(1)
				for _, seg := range outline[:6] {
					if d := distSeg(p, seg[0], seg[1]); d < min {
						min = d
					}
				}
				if min <= strokeW/2 {
					img.SetNRGBA(x, y, navy)
				}
				continue
			}
			var c color.NRGBA
			for _, f := range faces {
				if !inPoly(p, f.poly) {
					continue
				}
				// Quantize position to the dither cell center so blocks are crisp.
				bx, by := int(p.x/cell), int(p.y/cell)
				cyq := (float64(by) + 0.5) * cell
				t := (cyq - f.y0) / (f.y1 - f.y0)
				t = math.Max(0, math.Min(1, t))
				thr := (float64(bayer8[by%8][bx%8]) + 0.5) / 64
				if t > thr {
					c = f.b
				} else {
					c = f.a
				}
				break
			}
			for _, seg := range outline {
				if distSeg(p, seg[0], seg[1]) <= strokeW/2 {
					c = navy
					break
				}
			}
			img.SetNRGBA(x, y, c)
		}
	}

	// Box-downsample ss x ss -> 1.
	final := image.NewNRGBA(image.Rect(0, 0, *size, *size))
	for y := 0; y < *size; y++ {
		for x := 0; x < *size; x++ {
			var r, g, b, a int
			for dy := 0; dy < ss; dy++ {
				for dx := 0; dx < ss; dx++ {
					c := img.NRGBAAt(x*ss+dx, y*ss+dy)
					r += int(c.R) * int(c.A)
					g += int(c.G) * int(c.A)
					b += int(c.B) * int(c.A)
					a += int(c.A)
				}
			}
			if a == 0 {
				continue
			}
			final.SetNRGBA(x, y, color.NRGBA{
				uint8(r / a), uint8(g / a), uint8(b / a), uint8(a / (ss * ss)),
			})
		}
	}

	f, err := os.Create(*out)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	if err := png.Encode(f, final); err != nil {
		panic(err)
	}
	fmt.Println("wrote", *out)
}
