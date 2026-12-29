package world

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"strings"
)

var (
	magicPNG  = []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}
	magicRIFF = []byte("RIFF")
	exifHead  = []byte("Exif\x00\x00")

	pngKeepParts = map[string]bool{
		"IHDR": true, "PLTE": true, "tRNS": true, "IDAT": true, "IEND": true,
		// colours
		"cHRM": true, "cICP": true, "gAMA": true, "iCCP": true, "sBIT": true, "sRGB": true,
		// animation
		"acTL": true, "fcTL": true, "fdAT": true,
	}
	webpFrameParts = map[string]bool{"ALPH": true, "VP8 ": true, "VP8L": true}
	webpKeepParts  = map[string]bool{"ALPH": true, "VP8 ": true, "VP8L": true, "ANIM": true, "ICCP": true}
)

const (
	webpHasExif = 0x08
	webpHasXMP  = 0x04
)

var errBrokenMedia = errors.New("This file is broken.")

// minimalExif builds a minimal TIFF/Exif block carrying only orientation.
func minimalExif(orientation uint16) []byte {
	tiff := make([]byte, 26)
	copy(tiff[0:4], "II*\x00")
	binary.LittleEndian.PutUint32(tiff[4:8], 8)
	binary.LittleEndian.PutUint16(tiff[8:10], 1)
	binary.LittleEndian.PutUint16(tiff[10:12], 0x0112)
	binary.LittleEndian.PutUint16(tiff[12:14], 3)
	binary.LittleEndian.PutUint32(tiff[14:18], 1)
	binary.LittleEndian.PutUint16(tiff[18:20], orientation)
	return tiff
}

func orientationInExif(data []byte) uint16 {
	tiff := data
	if len(data) >= 6 && bytes.Equal(data[:6], exifHead) {
		tiff = data[6:]
	}
	if len(tiff) < 10 {
		return 1
	}
	var bo binary.ByteOrder = binary.BigEndian
	if string(tiff[:2]) == "II" {
		bo = binary.LittleEndian
	}
	at := int(bo.Uint32(tiff[4:8]))
	if at < 0 || at+2 > len(tiff) {
		return 1
	}
	count := int(bo.Uint16(tiff[at : at+2]))
	for i := 0; i < count; i++ {
		off := at + 2 + i*12
		if off+12 > len(tiff) {
			break
		}
		if bo.Uint16(tiff[off:off+2]) == 0x0112 {
			o := bo.Uint16(tiff[off+8 : off+10])
			if o <= 8 && o >= 1 {
				return o
			}
			return 1
		}
	}
	return 1
}

func buildPNGChunk(name string, data []byte) []byte {
	out := make([]byte, 12+len(data))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(data)))
	copy(out[4:8], name)
	copy(out[8:8+len(data)], data)
	sum := crc32.ChecksumIEEE(out[4 : 8+len(data)])
	binary.BigEndian.PutUint32(out[8+len(data):], sum)
	return out
}

func plainPNG(file []byte) ([]byte, error) {
	var parts [][]byte
	parts = append(parts, magicPNG)
	orientation := uint16(1)
	for at := len(magicPNG); ; {
		if at+12 > len(file) {
			return nil, errBrokenMedia
		}
		size := int(binary.BigEndian.Uint32(file[at : at+4]))
		end := at + 12 + size
		if end > len(file) || size < 0 {
			return nil, errBrokenMedia
		}
		name := string(file[at+4 : at+8])
		if pngKeepParts[name] {
			parts = append(parts, file[at:end])
		}
		if name == "eXIf" {
			orientation = orientationInExif(file[at+8 : end-4])
		}
		if name == "IEND" {
			var out []byte
			for i, p := range parts {
				if i == 2 && orientation > 1 {
					out = append(out, buildPNGChunk("eXIf", minimalExif(orientation))...)
				}
				out = append(out, p...)
			}
			if len(parts) <= 2 && orientation > 1 {
				// insert before IEND
				tail := out[len(out)-len(parts[len(parts)-1]):]
				head := append([]byte(nil), out[:len(out)-len(tail)]...)
				head = append(head, buildPNGChunk("eXIf", minimalExif(orientation))...)
				out = append(head, tail...)
			}
			return out, nil
		}
		at = end
	}
}

func buildRIFFChunk(name string, data []byte) []byte {
	pad := len(data) % 2
	out := make([]byte, 8+len(data)+pad)
	copy(out[0:4], name)
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(data)))
	copy(out[8:8+len(data)], data)
	return out
}

type riffPart struct {
	name string
	data []byte
}

func scanWebPParts(file []byte, at, end int) ([]riffPart, error) {
	var out []riffPart
	for at+8 <= end {
		size := int(binary.LittleEndian.Uint32(file[at+4 : at+8]))
		if size < 0 || at+8+size > end {
			return nil, errBrokenMedia
		}
		out = append(out, riffPart{name: string(file[at : at+4]), data: file[at+8 : at+8+size]})
		at += 8 + size + (size % 2)
	}
	return out, nil
}

func plainWebP(file []byte) ([]byte, error) {
	if len(file) < 12 {
		return nil, errBrokenMedia
	}
	end := 8 + int(binary.LittleEndian.Uint32(file[4:8]))
	if end > len(file) {
		return nil, errBrokenMedia
	}
	chunks, err := scanWebPParts(file, 12, end)
	if err != nil {
		return nil, err
	}
	body := append([]byte(nil), []byte("WEBP")...)
	headOffset := -1
	orientation := uint16(1)
	for _, c := range chunks {
		switch {
		case c.name == "EXIF":
			orientation = orientationInExif(c.data)
		case c.name == "VP8X":
			part := buildRIFFChunk(c.name, c.data)
			if len(part) > 8 {
				part[8] &^= (webpHasExif | webpHasXMP)
			}
			headOffset = len(body)
			body = append(body, part...)
		case c.name == "ANMF" && len(c.data) >= 16:
			sub, err := scanWebPParts(c.data, 16, len(c.data))
			if err != nil {
				return nil, err
			}
			frame := append([]byte(nil), c.data[:16]...)
			for _, sp := range sub {
				if webpFrameParts[sp.name] {
					frame = append(frame, buildRIFFChunk(sp.name, sp.data)...)
				}
			}
			body = append(body, buildRIFFChunk(c.name, frame)...)
		case webpKeepParts[c.name]:
			body = append(body, buildRIFFChunk(c.name, c.data)...)
		}
	}
	if headOffset >= 0 && orientation > 1 && headOffset+8 < len(body) {
		body[headOffset+8] |= webpHasExif
		body = append(body, buildRIFFChunk("EXIF", minimalExif(orientation))...)
	}
	return buildRIFFChunk("RIFF", body), nil
}

func buildJPEGSegment(marker byte, data []byte) []byte {
	out := make([]byte, 4+len(data))
	out[0], out[1] = 0xff, marker
	binary.BigEndian.PutUint16(out[2:4], uint16(len(data)+2))
	copy(out[4:], data)
	return out
}

func jpegColours(marker byte, data []byte) []byte {
	switch marker {
	case 0xe0:
		if len(data) >= 14 && string(data[:5]) == "JFIF\x00" {
			cp := append([]byte(nil), data[:12]...)
			return append(cp, 0, 0)
		}
	case 0xe2:
		if bytes.HasPrefix(data, []byte("ICC_PROFILE\x00")) {
			return data
		}
	case 0xee:
		if bytes.HasPrefix(data, []byte("Adobe")) && len(data) >= 12 {
			return data[:12]
		}
	}
	return nil
}

func drawsJPEG(marker byte) bool {
	return (marker >= 0xc0 && marker <= 0xcf) || (marker >= 0xda && marker <= 0xdd)
}

func plainJPEG(file []byte) ([]byte, error) {
	var parts [][]byte
	orientation := uint16(1)
	for at := 2; ; {
		for at+1 < len(file) && file[at] == 0xff && file[at+1] == 0xff {
			at++
		}
		if at+1 >= len(file) || file[at] != 0xff {
			return nil, errBrokenMedia
		}
		marker := file[at+1]
		if marker == 0xd9 {
			out := append([]byte(nil), file[:2]...)
			if orientation > 1 {
				ex := append(append([]byte(nil), exifHead...), minimalExif(orientation)...)
				out = append(out, buildJPEGSegment(0xe1, ex)...)
			}
			for _, p := range parts {
				out = append(out, p...)
			}
			out = append(out, file[at:at+2]...)
			return out, nil
		}
		if at+4 > len(file) {
			return nil, errBrokenMedia
		}
		segLen := int(binary.BigEndian.Uint16(file[at+2 : at+4]))
		end := at + 2 + segLen
		if end > len(file) || segLen < 2 {
			return nil, errBrokenMedia
		}
		if marker == 0xda {
			for end < len(file) {
				if file[end] == 0xff && end+1 < len(file) {
					next := file[end+1]
					if next != 0 && !(next >= 0xd0 && next <= 0xd7) {
						break
					}
				}
				end++
			}
		}
		if drawsJPEG(marker) {
			parts = append(parts, file[at:end])
		} else {
			data := file[at+4 : end]
			if marker == 0xe1 && bytes.HasPrefix(data, exifHead) {
				orientation = orientationInExif(data)
			}
			if col := jpegColours(marker, data); col != nil {
				parts = append(parts, buildJPEGSegment(marker, col))
			}
		}
		at = end
	}
}

// PlainPicture strips non-rendering metadata from PNG, WebP, or JPEG keeping orientation only.
// Mirrors `plainPicture` in kazusa-ref `world/plain-picture.ts`.
func PlainPicture(file []byte) ([]byte, error) {
	if bytes.HasPrefix(file, magicPNG) {
		return plainPNG(file)
	}
	if len(file) >= 2 && file[0] == 0xff && file[1] == 0xd8 {
		return plainJPEG(file)
	}
	if len(file) >= 12 && bytes.Equal(file[:4], magicRIFF) && string(file[8:12]) == "WEBP" {
		return plainWebP(file)
	}
	return nil, errors.New("This isn't a PNG, WebP or JPEG picture.")
}

// PlainRecording strips non-audio chunks from WAV files.
func PlainRecording(file []byte) ([]byte, error) {
	if len(file) < 12 || !bytes.Equal(file[:4], magicRIFF) || string(file[8:12]) != "WAVE" {
		return nil, errors.New("This isn't a WAV recording.")
	}
	body := append([]byte(nil), []byte("WAVE")...)
	for at := 12; at+8 <= len(file); {
		name := string(file[at : at+4])
		size := int(binary.LittleEndian.Uint32(file[at+4 : at+8]))
		if name == "data" && size == 0 {
			return nil, errBrokenMedia
		}
		end := at + 8 + size
		if end > len(file) || end < at+8 {
			end = len(file)
		}
		if name == "fmt " || name == "data" {
			body = append(body, buildRIFFChunk(name, file[at+8:end])...)
		}
		at = end + (end % 2)
	}
	return buildRIFFChunk("RIFF", body), nil
}

// PlainArt mirrors `plainArt` in kazusa-ref `world/plain-picture.ts`.
func PlainArt(name string, raw []byte) ([]byte, error) {
	if strings.HasSuffix(strings.ToLower(name), ".wav") {
		return PlainRecording(raw)
	}
	return PlainPicture(raw)
}
