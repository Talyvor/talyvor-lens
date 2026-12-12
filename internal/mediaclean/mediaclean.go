// Package mediaclean — B69.5: what an owner attaches to a message in an agent's thread, checked and cleaned before it
// is kept.
//
// The type is read from the bytes, never from a name or a header the sender wrote: a JPEG, PNG, HEIC or WebP photo, or
// a PDF. Anything else is refused. A photo's metadata is removed before it is kept: EXIF (with its GPS position, the
// camera and the time), XMP, IPTC, comments and anything after the image's own end. A JPEG keeps its orientation, as
// a one-entry EXIF of its own, so a photo taken on its side still shows the right way up. A PDF is kept as it came.
package mediaclean

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // image.DecodeConfig for a JPEG
	_ "image/png"  // and a PNG
)

// The types an attachment may be.
const (
	JPEG = "image/jpeg"
	PNG  = "image/png"
	HEIC = "image/heic"
	WebP = "image/webp"
	PDF  = "application/pdf"
)

var (
	// ErrType is a file that is none of the types an attachment may be.
	ErrType = errors.New("only a photo (JPEG, PNG, HEIC or WebP) or a PDF can be attached")
	// ErrClean is a photo whose metadata could not be removed, so it is not kept.
	ErrClean = errors.New("this photo's details (such as where it was taken) could not be removed, so it was not attached")
)

// Sniff is the type of b, read from its bytes; ErrType when it is none of the types an attachment may be.
func Sniff(b []byte) (string, error) {
	switch {
	case bytes.HasPrefix(b, []byte{0xFF, 0xD8, 0xFF}):
		return JPEG, nil
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return PNG, nil
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return WebP, nil
	case bytes.HasPrefix(b, []byte("%PDF-")):
		return PDF, nil
	case isHEIC(b):
		return HEIC, nil
	}
	return "", ErrType
}

// Clean is b, of type typ (Sniff's), as it is kept: a photo without its metadata, a PDF unchanged.
func Clean(typ string, b []byte) ([]byte, error) {
	var out []byte
	var err error
	switch typ {
	case JPEG:
		out, err = cleanJPEG(b)
	case PNG:
		out, err = cleanPNG(b)
	case WebP:
		out, err = cleanWebP(b)
	case HEIC:
		out, err = cleanHEIC(b)
	case PDF:
		return b, nil
	default:
		return nil, ErrType
	}
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", ErrClean, err.Error())
	}
	if typ == JPEG || typ == PNG {
		if _, _, err := image.DecodeConfig(bytes.NewReader(out)); err != nil {
			return nil, fmt.Errorf("%w (%s)", ErrType, err.Error())
		}
	}
	return out, nil
}

// cleanJPEG keeps a JPEG's image and drops every APPn segment but JFIF, the ICC colour profile and Adobe's colour
// transform, every comment and anything after the image's end, adding back only the EXIF orientation.
func cleanJPEG(b []byte) ([]byte, error) {
	out := []byte{0xFF, 0xD8}
	orientation := uint16(0)
	i := 2
	for {
		for i < len(b) && b[i] == 0xFF && i+1 < len(b) && b[i+1] == 0xFF { // fill bytes
			i++
		}
		if i+2 > len(b) || b[i] != 0xFF {
			return nil, errors.New("a JPEG segment is cut short")
		}
		marker := b[i+1]
		switch {
		case marker == 0xD9: // the image's end: nothing after it is kept
			out = append(out, 0xFF, 0xD9)
			return withOrientation(out, orientation), nil
		case marker >= 0xD0 && marker <= 0xD7, marker == 0x01: // no length
			out = append(out, b[i:i+2]...)
			i += 2
			continue
		}
		if i+4 > len(b) {
			return nil, errors.New("a JPEG segment is cut short")
		}
		n := int(binary.BigEndian.Uint16(b[i+2:]))
		if n < 2 || i+2+n > len(b) {
			return nil, errors.New("a JPEG segment runs past the file")
		}
		seg, payload := b[i:i+2+n], b[i+4:i+2+n]
		i += 2 + n
		switch {
		case marker == 0xE1 && bytes.HasPrefix(payload, []byte("Exif\x00\x00")):
			if o := exifOrientation(payload[6:]); o != 0 {
				orientation = o
			}
			continue
		case marker == 0xE0 && bytes.HasPrefix(payload, []byte("JFIF\x00")),
			marker == 0xE2 && bytes.HasPrefix(payload, []byte("ICC_PROFILE\x00")),
			marker == 0xEE && bytes.HasPrefix(payload, []byte("Adobe")):
		case marker >= 0xE0 && marker <= 0xEF, marker == 0xFE: // any other APPn, and comments
			continue
		}
		out = append(out, seg...)
		if marker == 0xDA { // a scan: its coded data runs to the next marker that is not a stuffed byte or a restart
			j := i
			for ; j+1 < len(b); j++ {
				if b[j] == 0xFF && b[j+1] != 0x00 && !(b[j+1] >= 0xD0 && b[j+1] <= 0xD7) && b[j+1] != 0xFF {
					break
				}
			}
			if j+1 >= len(b) {
				return nil, errors.New("a JPEG scan has no end")
			}
			out = append(out, b[i:j]...)
			i = j
		}
	}
}

// exifOrientation is the Orientation (2 to 8) of a TIFF-structured EXIF block, 0 when it has none or reads 1.
func exifOrientation(tiff []byte) uint16 {
	if len(tiff) < 8 {
		return 0
	}
	var bo binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 0
	}
	off := int(bo.Uint32(tiff[4:]))
	if off < 8 || off+2 > len(tiff) {
		return 0
	}
	count := int(bo.Uint16(tiff[off:]))
	for k := 0; k < count; k++ {
		e := off + 2 + 12*k
		if e+12 > len(tiff) {
			return 0
		}
		if bo.Uint16(tiff[e:]) == 0x0112 && bo.Uint16(tiff[e+2:]) == 3 {
			if v := bo.Uint16(tiff[e+8:]); v >= 2 && v <= 8 {
				return v
			}
			return 0
		}
	}
	return 0
}

// withOrientation puts, after a JPEG's start, an EXIF block holding only orientation; jpeg unchanged for 0.
func withOrientation(jpeg []byte, orientation uint16) []byte {
	if orientation == 0 {
		return jpeg
	}
	exif := []byte("Exif\x00\x00MM\x00\x2a\x00\x00\x00\x08" + // the TIFF header, its first directory at 8
		"\x00\x01" + // one entry
		"\x01\x12\x00\x03\x00\x00\x00\x01") // Orientation, SHORT, one of them
	exif = binary.BigEndian.AppendUint16(exif, orientation)
	exif = append(exif, 0, 0, 0, 0, 0, 0) // the value's padding, and no next directory
	seg := []byte{0xFF, 0xE1}
	seg = binary.BigEndian.AppendUint16(seg, uint16(len(exif)+2))
	seg = append(seg, exif...)
	return append(append(jpeg[:2:2], seg...), jpeg[2:]...)
}

// pngKept are the ancillary PNG chunks kept: colour, transparency and pixel size, nothing about who, where or when.
var pngKept = map[string]bool{
	"tRNS": true, "cHRM": true, "gAMA": true, "iCCP": true, "sBIT": true, "sRGB": true, "cICP": true, "mDCv": true,
	"cLLi": true, "bKGD": true, "pHYs": true, "hIST": true, "sPLT": true, "acTL": true, "fcTL": true, "fdAT": true,
}

// cleanPNG keeps a PNG's critical chunks and pngKept, and nothing after its end.
func cleanPNG(b []byte) ([]byte, error) {
	out := append([]byte(nil), b[:8]...)
	for i := 8; ; {
		if i+12 > len(b) {
			return nil, errors.New("a PNG chunk is cut short")
		}
		n := int(binary.BigEndian.Uint32(b[i:]))
		if n < 0 || n > len(b)-i-12 {
			return nil, errors.New("a PNG chunk runs past the file")
		}
		typ := string(b[i+4 : i+8])
		end := i + 12 + n
		if typ[0] >= 'A' && typ[0] <= 'Z' || pngKept[typ] {
			out = append(out, b[i:end]...)
		}
		if typ == "IEND" {
			return out, nil
		}
		i = end
	}
}

// webpKept are the WebP chunks kept: the image, its alpha, animation and colour profile.
var webpKept = map[string]bool{"VP8 ": true, "VP8L": true, "VP8X": true, "ALPH": true, "ANIM": true, "ANMF": true, "ICCP": true}

// cleanWebP keeps a WebP's webpKept chunks, clears VP8X's EXIF and XMP flags and writes the RIFF size again.
func cleanWebP(b []byte) ([]byte, error) {
	size := int(binary.LittleEndian.Uint32(b[4:8]))
	if size < 4 || size > len(b)-8 {
		return nil, errors.New("the WebP's size is wrong")
	}
	b = b[:8+size]
	out := append([]byte(nil), b[:12]...)
	for i := 12; i < len(b); {
		if i+8 > len(b) {
			return nil, errors.New("a WebP chunk is cut short")
		}
		n := int(binary.LittleEndian.Uint32(b[i+4:]))
		end := i + 8 + n + n%2
		if n < 0 || n > len(b)-i-8 {
			return nil, errors.New("a WebP chunk runs past the file")
		}
		if end > len(b) {
			end = len(b)
		}
		fourcc := string(b[i : i+4])
		if webpKept[fourcc] {
			start := len(out)
			out = append(out, b[i:end]...)
			if fourcc == "VP8X" && n > 0 {
				out[start+8] &^= 0x08 | 0x04 // EXIF and XMP
			}
		}
		i = end
	}
	binary.LittleEndian.PutUint32(out[4:], uint32(len(out)-8))
	return out, nil
}
