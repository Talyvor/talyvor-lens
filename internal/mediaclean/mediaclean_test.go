package mediaclean

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"
)

// where is the GPS position and camera a test photo carries in its metadata: it must never survive Clean.
const where = "GPS 47.0105N 28.8638E Pixel 9"

func photo() image.Image {
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for i := range img.Pix {
		img.Pix[i] = uint8(i)
	}
	img.Set(0, 0, color.RGBA{255, 0, 0, 255})
	return img
}

// exifWithGPS is an EXIF block (after "Exif\0\0") with Orientation 6 and a GPS directory holding where.
func exifWithGPS() []byte {
	t := []byte("MM\x00\x2a\x00\x00\x00\x08")
	t = append(t, 0, 2)                                      // the first directory, at 8: two entries
	t = append(t, 0x01, 0x12, 0, 3, 0, 0, 0, 1, 0, 6, 0, 0)  // Orientation 6
	t = append(t, 0x88, 0x25, 0, 4, 0, 0, 0, 1, 0, 0, 0, 38) // the GPS directory, at 38
	t = append(t, 0, 0, 0, 0)                                // no next directory
	t = append(t, 0, 1)                                      // the GPS directory: one entry
	t = append(t, 0, 1, 0, 2, 0, 0, 0, byte(len(where)), 0, 0, 0, 56)
	t = append(t, 0, 0, 0, 0)
	return append(t, where...)
}

func TestCleanJPEG_TheGPSAndTheCameraAreGoneAndTheOrientationStays(t *testing.T) {
	var enc bytes.Buffer
	if err := jpeg.Encode(&enc, photo(), nil); err != nil {
		t.Fatal(err)
	}
	app1 := append([]byte("Exif\x00\x00"), exifWithGPS()...)
	seg := binary.BigEndian.AppendUint16([]byte{0xFF, 0xE1}, uint16(len(app1)+2))
	xmp := append([]byte("http://ns.adobe.com/xap/1.0/\x00"), where...)
	xseg := binary.BigEndian.AppendUint16([]byte{0xFF, 0xE1}, uint16(len(xmp)+2))
	com := binary.BigEndian.AppendUint16([]byte{0xFF, 0xFE}, uint16(len(where)+2))
	in := append([]byte{0xFF, 0xD8}, seg...)
	in = append(append(append(append(in, app1...), xseg...), xmp...), append(com, where...)...)
	in = append(append(in, enc.Bytes()[2:]...), where...) // and a trailer after the image's end

	if typ, err := Sniff(in); err != nil || typ != JPEG {
		t.Fatalf("Sniff = %q %v, want a JPEG", typ, err)
	}
	out, err := Clean(JPEG, in)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte("GPS")) || bytes.Contains(out, []byte("Pixel 9")) || bytes.Contains(out, []byte{0x88, 0x25}) {
		t.Fatalf("the cleaned JPEG still holds its GPS position or camera:\n%q", out)
	}
	if o := exifOrientation(out[12:]); o != 6 {
		t.Fatalf("the cleaned JPEG's orientation = %d, want 6 kept", o)
	}
	if _, err := jpeg.Decode(bytes.NewReader(out)); err != nil {
		t.Fatalf("the cleaned JPEG does not decode: %v", err)
	}
}

func pngChunk(typ string, data []byte) []byte {
	c := binary.BigEndian.AppendUint32(nil, uint32(len(data)))
	c = append(append(c, typ...), data...)
	return binary.BigEndian.AppendUint32(c, crc32.ChecksumIEEE(c[4:]))
}

func TestCleanPNG_TheEXIFAndTextAreGone(t *testing.T) {
	var enc bytes.Buffer
	if err := png.Encode(&enc, photo()); err != nil {
		t.Fatal(err)
	}
	b := enc.Bytes()
	iend := len(b) - 12
	in := append([]byte(nil), b[:33]...) // the signature and IHDR
	in = append(in, pngChunk("eXIf", exifWithGPS())...)
	in = append(in, pngChunk("tEXt", append([]byte("Comment\x00"), where...))...)
	in = append(in, pngChunk("iTXt", append([]byte("XML:com.adobe.xmp\x00\x00\x00\x00\x00"), where...))...)
	in = append(append(in, b[33:iend]...), pngChunk("tIME", []byte{7, 234, 12, 12, 9, 30, 0})...)
	in = append(append(in, b[iend:]...), where...)

	out, err := Clean(PNG, in)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"GPS", "eXIf", "tEXt", "iTXt", "tIME"} {
		if bytes.Contains(out, []byte(s)) {
			t.Fatalf("the cleaned PNG still holds %q", s)
		}
	}
	if _, err := png.Decode(bytes.NewReader(out)); err != nil {
		t.Fatalf("the cleaned PNG does not decode: %v", err)
	}
}

func webpChunk(fourcc string, data []byte) []byte {
	c := binary.LittleEndian.AppendUint32([]byte(fourcc), uint32(len(data)))
	c = append(c, data...)
	if len(data)%2 == 1 {
		c = append(c, 0)
	}
	return c
}

func TestCleanWebP_TheEXIFAndXMPAreGoneAndTheirFlagsCleared(t *testing.T) {
	body := []byte("WEBP")
	body = append(body, webpChunk("VP8X", []byte{0x08 | 0x04 | 0x10, 0, 0, 0, 7, 0, 0, 7, 0, 0})...)
	body = append(body, webpChunk("VP8L", []byte{0x2f, 7, 0xc0, 0x01, 0x10})...)
	body = append(body, webpChunk("EXIF", exifWithGPS())...)
	body = append(body, webpChunk("XMP ", []byte(where))...)
	in := append(binary.LittleEndian.AppendUint32([]byte("RIFF"), uint32(len(body))), body...)

	if typ, err := Sniff(in); err != nil || typ != WebP {
		t.Fatalf("Sniff = %q %v, want a WebP", typ, err)
	}
	out, err := Clean(WebP, in)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte("GPS")) || bytes.Contains(out, []byte("EXIF")) || bytes.Contains(out, []byte("XMP ")) {
		t.Fatalf("the cleaned WebP still holds its metadata: %q", out)
	}
	if flags := out[20]; flags != 0x10 {
		t.Fatalf("VP8X's flags = %#x, want only alpha (0x10) left", flags)
	}
	if n := binary.LittleEndian.Uint32(out[4:]); int(n) != len(out)-8 || !bytes.Contains(out, []byte("VP8L")) {
		t.Fatalf("the RIFF size = %d for %d bytes, or the image is gone", n, len(out))
	}
}

func isoBox(typ string, payload []byte) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(8+len(payload))), append([]byte(typ), payload...)...)
}

func infe(id uint16, typ string) []byte {
	p := []byte{2, 0, 0, 0}
	p = binary.BigEndian.AppendUint16(p, id)
	p = append(append(p, 0, 0), typ...)
	return isoBox("infe", append(p, 0)) // an empty name
}

func TestCleanHEIC_TheExifItemsBytesAreZeroedAndTheImageIsKept(t *testing.T) {
	image := []byte("HEVC-CODED-IMAGE-DATA")
	exif := append([]byte{0, 0, 0, 0}, exifWithGPS()...)
	ftyp := isoBox("ftyp", []byte("heic\x00\x00\x00\x00mif1heic"))
	hdlr := isoBox("hdlr", append([]byte{0, 0, 0, 0, 0, 0, 0, 0}, "pict\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"...))
	iinf := isoBox("iinf", append([]byte{0, 0, 0, 0, 0, 2}, append(infe(1, "hvc1"), infe(2, "Exif")...)...))
	// iloc version 0: 4-byte offsets and lengths, no base; offsets filled once the layout is known.
	ilocBody := func(imageAt, exifAt int) []byte {
		p := []byte{0, 0, 0, 0, 0x44, 0x00, 0, 2}
		for _, it := range []struct{ id, at, n int }{{1, imageAt, len(image)}, {2, exifAt, len(exif)}} {
			p = binary.BigEndian.AppendUint16(p, uint16(it.id))
			p = append(p, 0, 0, 0, 1) // data_reference_index 0, one extent
			p = binary.BigEndian.AppendUint32(p, uint32(it.at))
			p = binary.BigEndian.AppendUint32(p, uint32(it.n))
		}
		return p
	}
	build := func(imageAt, exifAt int) []byte {
		meta := isoBox("meta", append(append(append([]byte{0, 0, 0, 0}, hdlr...), iinf...), isoBox("iloc", ilocBody(imageAt, exifAt))...))
		return append(append(append([]byte(nil), ftyp...), meta...), isoBox("mdat", append(append([]byte(nil), image...), exif...))...)
	}
	head := len(build(0, 0)) - len(image) - len(exif)
	in := build(head, head+len(image))

	if typ, err := Sniff(in); err != nil || typ != HEIC {
		t.Fatalf("Sniff = %q %v, want a HEIC", typ, err)
	}
	out, err := Clean(HEIC, in)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte("GPS")) || bytes.Contains(out, []byte("Pixel 9")) {
		t.Fatalf("the cleaned HEIC still holds its GPS position or camera")
	}
	if len(out) != len(in) || !bytes.Equal(out[head:head+len(image)], image) || !bytes.Equal(out[:head], in[:head]) {
		t.Fatal("the cleaned HEIC moved or changed something besides its Exif item")
	}
	if !bytes.Contains(in, []byte("GPS")) {
		t.Fatal("the test HEIC never held its GPS position")
	}
}

func TestSniff_TheTypeComesFromTheBytesNeverTheName(t *testing.T) {
	for name, b := range map[string][]byte{
		"a GIF":                       []byte("GIF89a\x01\x00\x01\x00"),
		"a program":                   []byte("MZ\x90\x00\x03\x00\x00\x00"),
		"an SVG":                      []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		"an HTML page named .jpg":     []byte("<!doctype html><title>photo.jpg</title>"),
		"an AVIF, not a HEIC":         isoBox("ftyp", []byte("avif\x00\x00\x00\x00mif1avif")),
		"nothing":                     nil,
		"a PDF without its signature": []byte("PDF-1.7 %%EOF"),
	} {
		if typ, err := Sniff(b); !errors.Is(err, ErrType) {
			t.Errorf("%s: Sniff = %q %v, want ErrType", name, typ, err)
		}
	}
	if typ, err := Sniff([]byte("%PDF-1.7\n%%EOF")); err != nil || typ != PDF {
		t.Fatalf("a PDF: Sniff = %q %v", typ, err)
	}
	// A file that starts like a JPEG but is not one is refused when it is cleaned.
	if _, err := Clean(JPEG, []byte{0xFF, 0xD8, 0xFF, 0xD9}); !errors.Is(err, ErrType) {
		t.Fatalf("a JPEG with no image: Clean = %v, want ErrType", err)
	}
}
