package draw

import (
	"image"
	"math"
)

const lanczosRadius = 3.0

func sinc(x float64) float64 {
	if x == 0 {
		return 1
	}
	px := math.Pi * x
	return math.Sin(px) / px
}

func lanczos3(x float64) float64 {
	ax := math.Abs(x)
	if ax >= lanczosRadius {
		return 0
	}
	return sinc(ax) * sinc(ax/lanczosRadius)
}

type weightTap struct {
	idx int
	w   float64
}

func buildAxisTaps(srcLen, dstLen int) [][]weightTap {
	scale := float64(srcLen) / float64(dstLen)
	support := lanczosRadius
	filterScale := 1.0
	if scale > 1.0 {
		support = lanczosRadius * scale
		filterScale = scale
	}
	taps := make([][]weightTap, dstLen)
	for i := 0; i < dstLen; i++ {
		center := (float64(i)+0.5)*scale - 0.5
		left := int(math.Ceil(center - support))
		right := int(math.Floor(center + support))
		if left < 0 {
			left = 0
		}
		if right >= srcLen {
			right = srcLen - 1
		}
		row := make([]weightTap, 0, right-left+1)
		sum := 0.0
		for j := left; j <= right; j++ {
			w := lanczos3((float64(j) - center) / filterScale)
			if w != 0 {
				row = append(row, weightTap{idx: j, w: w})
				sum += w
			}
		}
		if sum != 0 {
			inv := 1.0 / sum
			for k := range row {
				row[k].w *= inv
			}
		} else if left >= 0 && left < srcLen {
			row = append(row, weightTap{idx: left, w: 1})
		}
		taps[i] = row
	}
	return taps
}

// lanczos3Scale resamples src to dstW x dstH using separable Lanczos-3 filtering
// (matches sharp/libvips default kernel, pure Go).
func lanczos3Scale(src *image.NRGBA, dstW, dstH int) *image.NRGBA {
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if dstW <= 0 || dstH <= 0 || srcW <= 0 || srcH <= 0 {
		return image.NewNRGBA(image.Rect(0, 0, max(0, dstW), max(0, dstH)))
	}
	if srcW == dstW && srcH == dstH {
		cp := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
		for y := 0; y < dstH; y++ {
			off := src.PixOffset(b.Min.X, b.Min.Y+y)
			copy(cp.Pix[y*cp.Stride:y*cp.Stride+dstW*4], src.Pix[off:off+srcW*4])
		}
		return cp
	}

	xTaps := buildAxisTaps(srcW, dstW)
	yTaps := buildAxisTaps(srcH, dstH)

	// Horizontal pass into premultiplied float64 buffer (avoids dark halos at alpha edges).
	tmp := make([]float64, srcH*dstW*4)
	for y := 0; y < srcH; y++ {
		srcRow := src.PixOffset(b.Min.X, b.Min.Y+y)
		tmpRow := y * dstW * 4
		for x := 0; x < dstW; x++ {
			var r, g, bl, a float64
			for _, tap := range xTaps[x] {
				off := srcRow + tap.idx*4
				sa := float64(src.Pix[off+3]) / 255.0
				wa := tap.w * sa
				r += float64(src.Pix[off]) * wa
				g += float64(src.Pix[off+1]) * wa
				bl += float64(src.Pix[off+2]) * wa
				a += sa * tap.w
			}
			dOff := tmpRow + x*4
			tmp[dOff] = r
			tmp[dOff+1] = g
			tmp[dOff+2] = bl
			tmp[dOff+3] = a
		}
	}

	// Vertical pass and unpremultiply back to NRGBA.
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	for y := 0; y < dstH; y++ {
		dstRow := y * dst.Stride
		for x := 0; x < dstW; x++ {
			var r, g, bl, a float64
			for _, tap := range yTaps[y] {
				off := (tap.idx*dstW + x) * 4
				r += tmp[off] * tap.w
				g += tmp[off+1] * tap.w
				bl += tmp[off+2] * tap.w
				a += tmp[off+3] * tap.w
			}
			dOff := dstRow + x*4
			if a <= 0 {
				continue
			}
			if a > 1 {
				a = 1
			}
			dst.Pix[dOff] = clampByte(r / a)
			dst.Pix[dOff+1] = clampByte(g / a)
			dst.Pix[dOff+2] = clampByte(bl / a)
			dst.Pix[dOff+3] = clampByte(a * 255.0)
		}
	}
	return dst
}
