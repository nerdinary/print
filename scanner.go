package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"io"
	"math"
	"net"
	"time"
)

// Native pure-Go client for the Samsung/Xerox MFP TCP scanning protocol (port 9400).
// Directly reads exact response lengths (32 bytes for control commands, 70 for INQUIRY,
// exact blocklen for READ_IMAGE) avoiding SANE xerox_mfp-tcp's 1-second-per-band timeout bug.

const (
	mfpReqCodeA = 0x1b
	mfpReqCodeB = 0xa8
	mfpResCode  = 0xa8

	mfpCmdAbort          = 0x06
	mfpCmdInquiry        = 0x12
	mfpCmdReserveUnit    = 0x16
	mfpCmdReleaseUnit    = 0x17
	mfpCmdSetWindow      = 0x24
	mfpCmdRead           = 0x28
	mfpCmdReadImage      = 0x29
	mfpCmdObjectPosition = 0x31

	mfpStatusGood   = 0x00
	mfpStatusCheck  = 0x02
	mfpStatusCancel = 0x04
	mfpStatusBusy   = 0x08

	mfpMsgProductInfo   = 0x10
	mfpMsgScanningParam = 0x30
	mfpMsgEndBlock      = 0x81

	mfpModeLineart = 0x00
	mfpModeGray8   = 0x03
	mfpModeRGB24   = 0x05

	mfpDocFlatbed = 0x40
)

var mfpDPICodes = map[int]byte{
	75:   0,
	150:  2,
	300:  5,
	600:  7,
	1200: 8,
	200:  9,
	100:  10,
}

func mfpStateError(bits uint16) error {
	switch {
	case bits&0x040 != 0:
		return errors.New("scanner cover is open")
	case bits&0x020 != 0:
		return errors.New("document jam reported by scanner")
	case bits&0x010 != 0:
		return errors.New("no document detected")
	case bits&0x080 != 0:
		return errors.New("scanner is warming up, try again in a moment")
	case bits&0x100 != 0:
		return errors.New("scanner carriage is locked")
	case bits&0x400 != 0:
		return errors.New("scanner is busy with another job")
	case bits&0x200 != 0:
		return errors.New("invalid scan area")
	default:
		return fmt.Errorf("scanner error (state 0x%04x)", bits)
	}
}

type mfpClient struct {
	conn net.Conn
}

func (c *mfpClient) command(cmd []byte, expectLen int, timeout time.Duration) ([]byte, byte, error) {
	if err := c.conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return nil, 0, err
	}
	if _, err := c.conn.Write(cmd); err != nil {
		return nil, 0, fmt.Errorf("write command 0x%02x: %w", cmd[2], err)
	}
	if expectLen == 0 {
		return nil, mfpStatusGood, nil
	}
	buf := make([]byte, expectLen)
	if _, err := io.ReadFull(c.conn, buf); err != nil {
		return nil, 0, fmt.Errorf("read response for 0x%02x: %w", cmd[2], err)
	}
	if buf[0] != mfpResCode {
		return nil, 0, fmt.Errorf("unexpected response header 0x%02x", buf[0])
	}
	return buf, buf[1], nil
}

func (c *mfpClient) shortCmd(code byte) ([]byte, byte, error) {
	expect := 32
	if code == mfpCmdInquiry {
		expect = 70
	}
	if code == mfpCmdReadImage {
		expect = 0
	}
	return c.command([]byte{mfpReqCodeA, mfpReqCodeB, code, 0x00}, expect, 15*time.Second)
}

func (c *mfpClient) shortCmdWait(ctx context.Context, code byte) ([]byte, error) {
	sleep := 20 * time.Millisecond
	busyUntil := time.Now().Add(15 * time.Second)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, st, err := c.shortCmd(code)
		if err != nil {
			return nil, err
		}
		switch st {
		case mfpStatusGood:
			return res, nil
		case mfpStatusBusy:
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(sleep):
			}
			if sleep < 250*time.Millisecond {
				sleep *= 2
				if sleep > 250*time.Millisecond {
					sleep = 250 * time.Millisecond
				}
			}
		case mfpStatusCancel:
			return nil, errors.New("scan was canceled at the printer")
		case mfpStatusCheck:
			var bits uint16
			if code == mfpCmdRead {
				bits = binary.BigEndian.Uint16(res[12:14])
			} else {
				bits = binary.BigEndian.Uint16(res[4:6])
			}
			// Warming up (0x080) or carriage still returning home / resource busy (0x400)
			if (bits&0x080 != 0 || bits&0x400 != 0) && time.Now().Before(busyUntil) {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(300 * time.Millisecond):
				}
				continue
			}
			return nil, mfpStateError(bits)
		default:
			return nil, fmt.Errorf("unexpected scanner status 0x%02x for cmd 0x%02x", st, code)
		}
	}
}

// scanFlatbedTCP performs a direct TCP port-9400 flatbed scan on the Samsung SCX-3400
// and returns the decoded image. offXMM/offYMM specify the top-left crop origin in mm.
func scanFlatbedTCP(ctx context.Context, host string, port int, mode string, dpi int, offXMM, offYMM, widthMM, heightMM float64) (image.Image, error) {
	dpiCode, ok := mfpDPICodes[dpi]
	if !ok {
		return nil, fmt.Errorf("unsupported DPI: %d", dpi)
	}
	var comp byte
	switch mode {
	case "Color":
		comp = mfpModeRGB24
	case "Gray":
		comp = mfpModeGray8
	case "Lineart":
		comp = mfpModeLineart
	default:
		return nil, fmt.Errorf("unsupported mode: %s", mode)
	}

	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", fmt.Sprintf("%s:%d", host, port))
	if err != nil {
		return nil, fmt.Errorf("scanner not reachable at %s:%d: %w", host, port, err)
	}
	defer conn.Close()

	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}

	client := &mfpClient{conn: conn}

	// 1. INQUIRY
	inq, _, err := client.shortCmd(mfpCmdInquiry)
	if err != nil {
		return nil, fmt.Errorf("scanner inquiry failed: %w", err)
	}
	if inq[3] != mfpMsgProductInfo {
		return nil, fmt.Errorf("unexpected inquiry message 0x%02x", inq[3])
	}
	maxWinW := int(binary.BigEndian.Uint32(inq[0x28:0x2c]))
	maxLenFB := int(binary.BigEndian.Uint32(inq[0x3c:0x40]))
	if maxLenFB == 0 {
		maxLenFB = int(binary.BigEndian.Uint32(inq[0x2c:0x30]))
	}
	lineOrder := inq[0x31]
	supportsJPEG := (inq[0x32] & (1 << 6)) != 0
	useJPEG := comp == mfpModeRGB24 && supportsJPEG

	// 2. RESERVE_UNIT
	if _, err := client.shortCmdWait(ctx, mfpCmdReserveUnit); err != nil {
		return nil, err
	}
	reserved := true
	defer func() {
		if reserved {
			_, _, _ = client.shortCmd(mfpCmdReleaseUnit)
		}
	}()

	// 3. SET_WINDOW
	const pntPerMM = 1200.0 / 25.4
	if offXMM < 0 {
		offXMM = 0
	}
	if offYMM < 0 {
		offYMM = 0
	}
	maxWMM := 216.0
	if maxWinW > 0 {
		maxWMM = float64(maxWinW) / pntPerMM
	}
	maxHMM := 297.0
	if maxLenFB > 0 {
		maxHMM = float64(maxLenFB) / pntPerMM
	}
	if offXMM >= maxWMM-5 {
		offXMM = maxWMM - 5
	}
	if offYMM >= maxHMM-5 {
		offYMM = maxHMM - 5
	}
	if offXMM+widthMM > maxWMM {
		widthMM = maxWMM - offXMM
	}
	if offYMM+heightMM > maxHMM {
		heightMM = maxHMM - offYMM
	}
	if widthMM < 5 || heightMM < 5 {
		return nil, errors.New("crop area is too small (minimum 5 × 5 mm)")
	}

	winW := int(math.Round(widthMM * pntPerMM))
	winH := int(math.Round(heightMM * pntPerMM))
	if maxWinW > 0 && winW > maxWinW {
		winW = maxWinW
	}
	if maxLenFB > 0 && winH > maxLenFB {
		winH = maxLenFB
	}

	offXCent := int(math.Round(offXMM / 25.4 * 100))
	offYCent := int(math.Round(offYMM / 25.4 * 100))

	var setWin [25]byte
	setWin[0] = mfpReqCodeA
	setWin[1] = mfpReqCodeB
	setWin[2] = mfpCmdSetWindow
	setWin[3] = 0x13
	setWin[4] = mfpMsgScanningParam
	binary.BigEndian.PutUint32(setWin[5:9], uint32(winW))
	binary.BigEndian.PutUint32(setWin[9:13], uint32(winH))
	setWin[0x0d] = dpiCode
	setWin[0x0e] = dpiCode
	setWin[0x0f] = byte(offXCent / 100)
	setWin[0x10] = byte(offXCent % 100)
	setWin[0x11] = byte(offYCent / 100)
	setWin[0x12] = byte(offYCent % 100)
	setWin[0x13] = comp
	if useJPEG {
		setWin[0x14] = 0x06
	}
	setWin[0x16] = 2 // 50% threshold for lineart
	setWin[0x17] = mfpDocFlatbed

	for attempt := 0; attempt < 20; attempt++ {
		res, st, err := client.command(setWin[:], 32, 15*time.Second)
		if err != nil {
			return nil, err
		}
		if st == mfpStatusBusy {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
			continue
		}
		if st == mfpStatusCheck {
			bits := binary.BigEndian.Uint16(res[4:6])
			if (bits&0x080 != 0 || bits&0x400 != 0) && attempt < 19 {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(300 * time.Millisecond):
				}
				continue
			}
			return nil, mfpStateError(bits)
		}
		break
	}

	// 4. OBJECT_POSITION
	if _, err := client.shortCmdWait(ctx, mfpCmdObjectPosition); err != nil {
		return nil, err
	}

	// 5. Read bands until MSG_END_BLOCK
	type band struct {
		img      image.Image
		raw      []byte
		vertical int
		horiz    int
	}
	var bands []band
	totalH := 0
	imgW := 0

	for {
		rdRes, err := client.shortCmdWait(ctx, mfpCmdRead)
		if err != nil {
			return nil, err
		}
		blockLen := int(binary.BigEndian.Uint32(rdRes[4:8]))
		vertical := int(binary.BigEndian.Uint16(rdRes[8:10]))
		horiz := int(binary.BigEndian.Uint16(rdRes[10:12]))
		finalBlock := rdRes[3] == mfpMsgEndBlock

		if _, _, err := client.shortCmd(mfpCmdReadImage); err != nil {
			return nil, err
		}
		if err := conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
			return nil, err
		}
		raw := make([]byte, blockLen)
		if _, err := io.ReadFull(conn, raw); err != nil {
			return nil, fmt.Errorf("read image band (%d bytes): %w", blockLen, err)
		}

		b := band{vertical: vertical, horiz: horiz}
		if useJPEG {
			decoded, err := jpeg.Decode(bytes.NewReader(raw))
			if err != nil {
				return nil, fmt.Errorf("decode JPEG scan band: %w", err)
			}
			b.img = decoded
			if imgW == 0 {
				imgW = decoded.Bounds().Dx()
			}
			totalH += decoded.Bounds().Dy()
		} else {
			b.raw = raw
			bw := horiz
			if comp == mfpModeLineart {
				bw = horiz * 8
			}
			if imgW == 0 {
				imgW = bw
			}
			totalH += vertical
		}
		bands = append(bands, b)

		if finalBlock {
			break
		}
	}

	// Release cleanly now
	_, _, _ = client.shortCmd(mfpCmdReleaseUnit)
	reserved = false

	if imgW == 0 || totalH == 0 {
		return nil, errors.New("scanner returned empty image")
	}

	// Target physical crop height matching requested area at requested DPI
	targetW := int(math.Round(widthMM / 25.4 * float64(dpi)))
	targetH := int(math.Round(heightMM / 25.4 * float64(dpi)))
	outW := imgW
	if targetW > 0 && targetW < outW {
		outW = targetW
	}
	outH := totalH
	if targetH > 0 && targetH < outH {
		outH = targetH
	}

	// Assemble final image
	if comp == mfpModeRGB24 {
		dst := image.NewRGBA(image.Rect(0, 0, outW, outH))
		draw.Draw(dst, dst.Bounds(), &image.Uniform{color.White}, image.Point{}, draw.Src)
		yOff := 0
		for _, b := range bands {
			if yOff >= outH {
				break
			}
			if useJPEG {
				sb := b.img.Bounds()
				h := sb.Dy()
				if yOff+h > outH {
					h = outH - yOff
				}
				w := sb.Dx()
				if w > outW {
					w = outW
				}
				draw.Draw(dst, image.Rect(0, yOff, w, yOff+h), b.img, sb.Min, draw.Src)
				yOff += sb.Dy()
			} else {
				lineBytes := b.horiz * 3
				for y := 0; y < b.vertical && yOff+y < outH; y++ {
					rowOff := y * lineBytes
					if rowOff+lineBytes > len(b.raw) {
						break
					}
					for x := 0; x < b.horiz && x < outW; x++ {
						var r, g, bl byte
						if lineOrder != 0 {
							r = b.raw[rowOff+x]
							g = b.raw[rowOff+b.horiz+x]
							bl = b.raw[rowOff+2*b.horiz+x]
						} else {
							r = b.raw[rowOff+3*x]
							g = b.raw[rowOff+3*x+1]
							bl = b.raw[rowOff+3*x+2]
						}
						dst.SetRGBA(x, yOff+y, color.RGBA{R: r, G: g, B: bl, A: 255})
					}
				}
				yOff += b.vertical
			}
		}
		return dst, nil
	}

	// Gray or Lineart -> crisp 8-bit grayscale image
	dst := image.NewGray(image.Rect(0, 0, outW, outH))
	draw.Draw(dst, dst.Bounds(), &image.Uniform{color.White}, image.Point{}, draw.Src)
	yOff := 0
	for _, b := range bands {
		if yOff >= outH {
			break
		}
		if comp == mfpModeGray8 {
			for y := 0; y < b.vertical && yOff+y < outH; y++ {
				rowOff := y * b.horiz
				if rowOff+b.horiz > len(b.raw) {
					break
				}
				n := min(b.horiz, outW)
				copy(dst.Pix[(yOff+y)*dst.Stride:(yOff+y)*dst.Stride+n], b.raw[rowOff:rowOff+n])
			}
		} else {
			// Lineart: 1 bit per pixel, MSB first, 1 = black, 0 = white
			for y := 0; y < b.vertical && yOff+y < outH; y++ {
				rowOff := y * b.horiz
				if rowOff+b.horiz > len(b.raw) {
					break
				}
				for bx := 0; bx < b.horiz; bx++ {
					octet := b.raw[rowOff+bx]
					for bit := 0; bit < 8; bit++ {
						x := bx*8 + bit
						if x >= outW {
							break
						}
						if (octet>>(7-bit))&1 != 0 {
							dst.SetGray(x, yOff+y, color.Gray{Y: 0})
						} else {
							dst.SetGray(x, yOff+y, color.Gray{Y: 255})
						}
					}
				}
			}
		}
		yOff += b.vertical
	}
	return dst, nil
}
