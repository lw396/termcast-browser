package term

import (
	"cmp"
	"math"
	"unsafe"
)

type AspectFitInput struct {
	SrcW    int
	SrcH    int
	CanvasW int
	CanvasH int
	PageW   int
	PageH   int
}

type CanvasTransform struct {
	CanvasWidth  int
	CanvasHeight int
	ContentX     int
	ContentY     int
	ContentW     int
	ContentH     int
	PageWidth    int
	PageHeight   int
}

type PagePoint struct {
	X      float64
	Y      float64
	Inside bool
}

type RGBAImage struct {
	Width  int
	Height int
	Data   []byte
}

func ComputeAspectFit(in AspectFitInput) CanvasTransform {
	if in.SrcW <= 0 || in.SrcH <= 0 || in.CanvasW <= 0 || in.CanvasH <= 0 {
		return CanvasTransform{}
	}

	scale := min(float64(in.CanvasW)/float64(in.SrcW), float64(in.CanvasH)/float64(in.SrcH))
	contentW := max(1, min(in.CanvasW, int(math.Round(float64(in.SrcW)*scale))))
	contentH := max(1, min(in.CanvasH, int(math.Round(float64(in.SrcH)*scale))))

	return CanvasTransform{
		CanvasWidth:  in.CanvasW,
		CanvasHeight: in.CanvasH,
		ContentX:     (in.CanvasW - contentW) / 2,
		ContentY:     (in.CanvasH - contentH) / 2,
		ContentW:     contentW,
		ContentH:     contentH,
		PageWidth:    cmp.Or(in.PageW, in.SrcW),
		PageHeight:   cmp.Or(in.PageH, in.SrcH),
	}
}

func (t CanvasTransform) Active() bool {
	return t.ContentW > 0 && t.ContentH > 0 && t.PageWidth > 0 && t.PageHeight > 0
}

func (t CanvasTransform) CanvasToPage(canvasX, canvasY float64) PagePoint {
	if !t.Active() {
		return PagePoint{X: canvasX, Y: canvasY, Inside: true}
	}

	relX := canvasX - float64(t.ContentX)
	relY := canvasY - float64(t.ContentY)
	inside := relX >= 0 && relX <= float64(t.ContentW) && relY >= 0 && relY <= float64(t.ContentH)

	clampedX := max(0, min(relX, float64(t.ContentW)))
	clampedY := max(0, min(relY, float64(t.ContentH)))
	return PagePoint{
		X:      clampedX * float64(t.PageWidth) / float64(t.ContentW),
		Y:      clampedY * float64(t.PageHeight) / float64(t.ContentH),
		Inside: inside,
	}
}

func ScaleAspectFitRGBA(src RGBAImage, tr CanvasTransform) RGBAImage {
	return ScaleAspectFitRGBATo(nil, src, tr)
}

func ScaleAspectFitRGBATo(dstBuf []byte, src RGBAImage, tr CanvasTransform) RGBAImage {
	if !isValidRGBA(src) || tr.CanvasWidth <= 0 || tr.CanvasHeight <= 0 || tr.ContentW <= 0 || tr.ContentH <= 0 {
		return src
	}
	if tr.ContentX == 0 && tr.ContentY == 0 && tr.ContentW == src.Width && tr.ContentH == src.Height &&
		tr.CanvasWidth == src.Width && tr.CanvasHeight == src.Height {
		return src
	}

	needed := tr.CanvasWidth * tr.CanvasHeight * 4
	if cap(dstBuf) < needed || slicesOverlap(dstBuf[:needed], src.Data) {
		dstBuf = make([]byte, needed)
	} else {
		dstBuf = dstBuf[:needed]
		clear(dstBuf)
	}
	fillOpaqueBlack(dstBuf)

	dst := RGBAImage{Width: tr.CanvasWidth, Height: tr.CanvasHeight, Data: dstBuf}
	blitScaledBilinear(src, dst, tr)
	return dst
}

func slicesOverlap(a, b []byte) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	aStart := uintptr(unsafe.Pointer(&a[0]))
	aEnd := uintptr(unsafe.Pointer(&a[len(a)-1]))
	bStart := uintptr(unsafe.Pointer(&b[0]))
	bEnd := uintptr(unsafe.Pointer(&b[len(b)-1]))
	return aStart <= bEnd && bStart <= aEnd
}

func isValidRGBA(img RGBAImage) bool {
	return img.Width > 0 && img.Height > 0 && len(img.Data) == img.Width*img.Height*4
}

func fillOpaqueBlack(rgba []byte) {
	for i := 3; i < len(rgba); i += 4 {
		rgba[i] = 255
	}
}

func blitScaledBilinear(src, dst RGBAImage, tr CanvasTransform) {
	srcMaxX := src.Width - 1
	srcMaxY := src.Height - 1
	scaleX := float64(src.Width) / float64(tr.ContentW)
	scaleY := float64(src.Height) / float64(tr.ContentH)

	for dy := range tr.ContentH {
		sy := max(0, min(float64(srcMaxY), (float64(dy)+0.5)*scaleY-0.5))
		y0 := int(sy)
		y1 := min(y0+1, srcMaxY)
		wy := sy - float64(y0)

		dstRowOff := (tr.ContentY + dy) * dst.Width * 4
		for dx := range tr.ContentW {
			sx := max(0, min(float64(srcMaxX), (float64(dx)+0.5)*scaleX-0.5))
			x0 := int(sx)
			x1 := min(x0+1, srcMaxX)
			wx := sx - float64(x0)

			dstOff := dstRowOff + (tr.ContentX+dx)*4
			sampleBilinear(src, dst.Data[dstOff:dstOff+4], bilinearCoords{
				x0: x0, x1: x1, y0: y0, y1: y1, wx: wx, wy: wy,
			})
		}
	}
}

type bilinearCoords struct {
	x0, x1 int
	y0, y1 int
	wx, wy float64
}

func sampleBilinear(src RGBAImage, out []byte, c bilinearCoords) {
	w00 := (1 - c.wx) * (1 - c.wy)
	w10 := c.wx * (1 - c.wy)
	w01 := (1 - c.wx) * c.wy
	w11 := c.wx * c.wy

	o00 := (c.y0*src.Width + c.x0) * 4
	o10 := (c.y0*src.Width + c.x1) * 4
	o01 := (c.y1*src.Width + c.x0) * 4
	o11 := (c.y1*src.Width + c.x1) * 4

	for ch := range 4 {
		v := float64(src.Data[o00+ch])*w00 +
			float64(src.Data[o10+ch])*w10 +
			float64(src.Data[o01+ch])*w01 +
			float64(src.Data[o11+ch])*w11
		out[ch] = byte(min(255, max(0, int(math.Round(v)))))
	}
}
