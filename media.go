package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"os"

	_ "golang.org/x/image/bmp"
	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

// readJPEGExifOrientation returns the EXIF orientation tag (1..8) for a JPEG,
// or 1 if not present or not a JPEG.
func readJPEGExifOrientation(data []byte) int {
	if len(data) < 12 || data[0] != 0xFF || data[1] != 0xD8 {
		return 1
	}
	pos := 2
	for pos+4 <= len(data) {
		if data[pos] != 0xFF {
			return 1
		}
		for pos < len(data) && data[pos] == 0xFF {
			pos++
		}
		if pos >= len(data) {
			return 1
		}
		marker := data[pos]
		pos++
		if marker == 0xDA || marker == 0xD9 {
			return 1
		}
		if pos+2 > len(data) {
			return 1
		}
		segLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		if segLen < 2 || pos+segLen > len(data) {
			return 1
		}
		if marker == 0xE1 && segLen >= 16 && string(data[pos+2:pos+8]) == "Exif\x00\x00" {
			tiff := data[pos+8 : pos+segLen]
			return parseTIFFOrientation(tiff)
		}
		pos += segLen
	}
	return 1
}

func parseTIFFOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var bo binary.ByteOrder
	switch string(tiff[0:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 1
	}
	if bo.Uint16(tiff[2:4]) != 0x002A {
		return 1
	}
	ifdOff := int(bo.Uint32(tiff[4:8]))
	if ifdOff < 8 || ifdOff+2 > len(tiff) {
		return 1
	}
	count := int(bo.Uint16(tiff[ifdOff : ifdOff+2]))
	for i := 0; i < count; i++ {
		off := ifdOff + 2 + i*12
		if off+12 > len(tiff) {
			break
		}
		tag := bo.Uint16(tiff[off : off+2])
		if tag == 0x0112 {
			val := int(bo.Uint16(tiff[off+8 : off+10]))
			if val >= 1 && val <= 8 {
				return val
			}
		}
	}
	return 1
}

// flattenToWhite composites any image (including transparent PNGs) onto solid white.
func flattenToWhite(src image.Image) *image.RGBA {
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), &image.Uniform{color.White}, image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Over)
	return dst
}

// applyOrientation applies EXIF orientation (1..8) to an RGBA image.
func applyOrientation(src *image.RGBA, orient int) *image.RGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	switch orient {
	case 2: // flip horizontal
		dst := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.SetRGBA(w-1-x, y, src.RGBAAt(x, y))
			}
		}
		return dst
	case 3: // rotate 180
		return rotateRGBA(src, 180)
	case 4: // flip vertical
		dst := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.SetRGBA(x, h-1-y, src.RGBAAt(x, y))
			}
		}
		return dst
	case 5: // transpose
		dst := image.NewRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.SetRGBA(y, x, src.RGBAAt(x, y))
			}
		}
		return dst
	case 6: // rotate 90 CW
		return rotateRGBA(src, 90)
	case 7: // transverse
		dst := image.NewRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.SetRGBA(h-1-y, w-1-x, src.RGBAAt(x, y))
			}
		}
		return dst
	case 8: // rotate 90 CCW
		return rotateRGBA(src, -90)
	default:
		return src
	}
}

// rotateRGBA rotates an image clockwise by 90, -90/270, or 180 degrees.
func rotateRGBA(src *image.RGBA, degrees int) *image.RGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	switch degrees {
	case 90:
		dst := image.NewRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.SetRGBA(h-1-y, x, src.RGBAAt(x, y))
			}
		}
		return dst
	case -90, 270:
		dst := image.NewRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.SetRGBA(y, w-1-x, src.RGBAAt(x, y))
			}
		}
		return dst
	case 180:
		dst := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.SetRGBA(w-1-x, h-1-y, src.RGBAAt(x, y))
			}
		}
		return dst
	default:
		return src
	}
}

func resizeFit(src image.Image, maxW, maxH int) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= maxW && h <= maxH {
		return flattenToWhite(src)
	}
	scale := math.Min(float64(maxW)/float64(w), float64(maxH)/float64(h))
	nw := max(1, int(math.Round(float64(w)*scale)))
	nh := max(1, int(math.Round(float64(h)*scale)))
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	draw.Draw(dst, dst.Bounds(), &image.Uniform{color.White}, image.Point{}, draw.Src)
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, b, xdraw.Over, nil)
	return dst
}

func toGrayImage(src image.Image) *image.Gray {
	b := src.Bounds()
	dst := image.NewGray(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Src)
	return dst
}

func savePNG(path string, im image.Image) error {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(f, im); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func saveJPEG(path string, im image.Image, quality int) error {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if err := jpeg.Encode(f, im, &jpeg.Options{Quality: quality}); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func makeScanThumb(pngPath, thumbPath string) (int, int, error) {
	f, err := os.Open(pngPath)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	im, _, err := image.Decode(f)
	if err != nil {
		return 0, 0, err
	}
	b := im.Bounds()
	thumb := resizeFit(im, 480, 680)
	if err := saveJPEG(thumbPath, thumb, 86); err != nil {
		return 0, 0, err
	}
	return b.Dx(), b.Dy(), nil
}

// renderImageToPrintPDF lays out an uploaded image onto an accurately sized
// 300 DPI PDF sheet matching orientation, paper size, and scaling options.
func renderImageToPrintPDF(srcPath, outPDF, paper, orientation, scaling string) error {
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer f.Close()
	raw, _, err := image.Decode(f)
	if err != nil {
		return err
	}
	im := flattenToWhite(raw)
	imW, imH := im.Bounds().Dx(), im.Bounds().Dy()

	wMM, hMM := 210.0, 297.0
	if paper == "Letter" {
		wMM, hMM = 215.9, 279.4
	}
	useLandscape := orientation == "landscape" || (orientation == "auto" && imW > imH)
	sheetWMM, sheetHMM := wMM, hMM
	if useLandscape {
		sheetWMM, sheetHMM = hMM, wMM
	}

	const dpi = 300.0
	sheetW := int(math.Round(sheetWMM / 25.4 * dpi))
	sheetH := int(math.Round(sheetHMM / 25.4 * dpi))
	margin := int(math.Round(6.0 / 25.4 * dpi)) // 6mm hardware margin
	availW := sheetW - 2*margin
	availH := sheetH - 2*margin

	canvas := image.NewRGBA(image.Rect(0, 0, sheetW, sheetH))
	draw.Draw(canvas, canvas.Bounds(), &image.Uniform{color.White}, image.Point{}, draw.Src)

	switch scaling {
	case "fill":
		scale := math.Max(float64(availW)/float64(imW), float64(availH)/float64(imH))
		nw := max(1, int(math.Round(float64(imW)*scale)))
		nh := max(1, int(math.Round(float64(imH)*scale)))
		scaled := image.NewRGBA(image.Rect(0, 0, nw, nh))
		xdraw.CatmullRom.Scale(scaled, scaled.Bounds(), im, im.Bounds(), xdraw.Src, nil)
		cropX := (nw - availW) / 2
		cropY := (nh - availH) / 2
		draw.Draw(canvas, image.Rect(margin, margin, margin+availW, margin+availH), scaled, image.Pt(cropX, cropY), draw.Src)

	case "actual":
		// Treat unscaled screen/photo images at 150 DPI so they print at a natural size
		const refDPI = 150.0
		nw := max(1, int(math.Round(float64(imW)*(dpi/refDPI))))
		nh := max(1, int(math.Round(float64(imH)*(dpi/refDPI))))
		scaled := image.NewRGBA(image.Rect(0, 0, nw, nh))
		xdraw.CatmullRom.Scale(scaled, scaled.Bounds(), im, im.Bounds(), xdraw.Src, nil)
		dx := (sheetW - nw) / 2
		dy := (sheetH - nh) / 2
		dstRect := image.Rect(dx, dy, dx+nw, dy+nh).Intersect(image.Rect(margin, margin, sheetW-margin, sheetH-margin))
		srcPt := image.Pt(dstRect.Min.X-dx, dstRect.Min.Y-dy)
		draw.Draw(canvas, dstRect, scaled, srcPt, draw.Src)

	default: // fit
		scale := math.Min(float64(availW)/float64(imW), float64(availH)/float64(imH))
		nw := max(1, int(math.Round(float64(imW)*scale)))
		nh := max(1, int(math.Round(float64(imH)*scale)))
		dx := (sheetW - nw) / 2
		dy := (sheetH - nh) / 2
		xdraw.CatmullRom.Scale(canvas, image.Rect(dx, dy, dx+nw, dy+nh), im, im.Bounds(), xdraw.Src, nil)
	}

	var jbuf bytes.Buffer
	if err := jpeg.Encode(&jbuf, canvas, &jpeg.Options{Quality: 92}); err != nil {
		return err
	}

	page := pdfImagePage{
		JPEG:     jbuf.Bytes(),
		WidthPx:  sheetW,
		HeightPx: sheetH,
		WidthPt:  sheetWMM * 72.0 / 25.4,
		HeightPt: sheetHMM * 72.0 / 25.4,
	}
	out, err := os.Create(outPDF)
	if err != nil {
		return err
	}
	defer out.Close()
	return writeImagesPDF([]pdfImagePage{page}, out)
}

type pdfImagePage struct {
	JPEG      []byte
	WidthPx   int
	HeightPx  int
	WidthPt   float64
	HeightPt  float64
	Grayscale bool
}

// writeImagesPDF emits a minimal, standards-compliant PDF 1.4 containing one
// JPEG-backed page per entry in pages, with zero external dependencies.
func writeImagesPDF(pages []pdfImagePage, w io.Writer) error {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n%\xE2\xE3\xCF\xD3\n")

	// Object numbering:
	// 1 = Catalog
	// 2 = Pages tree
	// For page i (0-based):
	//   imgObj     = 3 + i*3
	//   contentObj = 4 + i*3
	//   pageObj    = 5 + i*3
	totalObjs := 2 + len(pages)*3
	offsets := make([]int, totalObjs+1)

	writeObj := func(id int, body []byte) {
		offsets[id] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n", id)
		buf.Write(body)
		buf.WriteString("\nendobj\n")
	}

	writeObj(1, []byte("<< /Type /Catalog /Pages 2 0 R >>"))

	var kids bytes.Buffer
	kids.WriteString("[")
	for i := range pages {
		if i > 0 {
			kids.WriteByte(' ')
		}
		fmt.Fprintf(&kids, "%d 0 R", 5+i*3)
	}
	kids.WriteString("]")
	writeObj(2, fmt.Appendf(nil, "<< /Type /Pages /Kids %s /Count %d >>", kids.String(), len(pages)))

	for i, p := range pages {
		imgObj := 3 + i*3
		contentObj := 4 + i*3
		pageObj := 5 + i*3

		colorSpace := "/DeviceRGB"
		if p.Grayscale {
			colorSpace = "/DeviceGray"
		}

		var imgBody bytes.Buffer
		fmt.Fprintf(
			&imgBody,
			"<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace %s /BitsPerComponent 8 /Filter /DCTDecode /Length %d >>\nstream\n",
			p.WidthPx, p.HeightPx, colorSpace, len(p.JPEG),
		)
		imgBody.Write(p.JPEG)
		imgBody.WriteString("\nendstream")
		writeObj(imgObj, imgBody.Bytes())

		stream := fmt.Sprintf("q %.2f 0 0 %.2f 0 0 cm /Im1 Do Q\n", p.WidthPt, p.HeightPt)
		contentBody := fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(stream), stream)
		writeObj(contentObj, []byte(contentBody))

		pageBody := fmt.Sprintf(
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.2f %.2f] /Resources << /XObject << /Im1 %d 0 R >> >> /Contents %d 0 R >>",
			p.WidthPt, p.HeightPt, imgObj, contentObj,
		)
		writeObj(pageObj, []byte(pageBody))
	}

	xrefPos := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", totalObjs+1)
	for id := 1; id <= totalObjs; id++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[id])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", totalObjs+1, xrefPos)

	_, err := w.Write(buf.Bytes())
	return err
}
