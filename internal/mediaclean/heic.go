package mediaclean

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
)

// heic.go — a HEIC photo keeps its metadata as items of its meta box: an Exif item, and XMP as a mime item. Their
// bytes, wherever iloc says they are (in the file or in the meta box's idat), are overwritten with zeros in place, so
// no offset in the file moves and the image itself is untouched. A photo whose items cannot be read this way, an
// image sequence, or metadata stored by reference to another item, is refused rather than kept with its metadata.

// isHEIC: b starts with an ftyp box whose major or compatible brand is heic or heix.
func isHEIC(b []byte) bool {
	if len(b) < 16 || string(b[4:8]) != "ftyp" {
		return false
	}
	n := int(binary.BigEndian.Uint32(b))
	if n < 16 || n > len(b) {
		return false
	}
	for i := 8; i+4 <= n; i += 4 {
		if i == 12 { // the minor version
			continue
		}
		if brand := string(b[i : i+4]); brand == "heic" || brand == "heix" {
			return true
		}
	}
	return false
}

// box is one ISOBMFF box: its type and where its payload (after the header) starts and ends in the file.
type box struct {
	typ        string
	start, end int
}

// boxes are the boxes in b[from:to].
func boxes(b []byte, from, to int) ([]box, error) {
	var out []box
	for i := from; i < to; {
		if i+8 > to {
			return nil, errors.New("a HEIC box is cut short")
		}
		size, head := int(binary.BigEndian.Uint32(b[i:])), 8
		switch size {
		case 0:
			size = to - i
		case 1:
			if i+16 > to {
				return nil, errors.New("a HEIC box is cut short")
			}
			if binary.BigEndian.Uint32(b[i+8:]) != 0 {
				return nil, errors.New("a HEIC box runs past the file")
			}
			size, head = int(binary.BigEndian.Uint32(b[i+12:])), 16
		}
		if size < head || size > to-i {
			return nil, errors.New("a HEIC box runs past the file")
		}
		out = append(out, box{typ: string(b[i+4 : i+8]), start: i + head, end: i + size})
		i += size
	}
	return out, nil
}

// reader reads big-endian fields from b[pos:end], remembering the first read past end. A field of 8 bytes must fit
// in 4: nothing in a 10 MB photo lies further.
type reader struct {
	b        []byte
	pos, end int
	short    bool
}

func (r *reader) uint(n int) int {
	if n == 0 {
		return 0
	}
	if r.pos+n > r.end {
		r.short = true
		r.pos = r.end
		return 0
	}
	field := r.b[r.pos : r.pos+n]
	r.pos += n
	if n > 4 {
		if binary.BigEndian.Uint32(field) != 0 {
			r.short = true
			return 0
		}
		field = field[n-4:]
	}
	var v uint32
	for _, c := range field {
		v = v<<8 | uint32(c)
	}
	return int(v)
}

func (r *reader) cstring() string {
	k := bytes.IndexByte(r.b[r.pos:r.end], 0)
	if k < 0 {
		r.short = true
		r.pos = r.end
		return ""
	}
	s := string(r.b[r.pos : r.pos+k])
	r.pos += k + 1
	return s
}

// metadataItems are the ids of meta's Exif and XMP items, read from its iinf box.
func metadataItems(b []byte, iinf box) (map[int]bool, error) {
	r := &reader{b: b, pos: iinf.start, end: iinf.end}
	version := r.uint(1)
	r.uint(3)
	if version == 0 {
		r.uint(2)
	} else {
		r.uint(4)
	}
	if r.short {
		return nil, errors.New("the HEIC item list is cut short")
	}
	entries, err := boxes(b, r.pos, iinf.end)
	if err != nil {
		return nil, err
	}
	items := map[int]bool{}
	for _, e := range entries {
		if e.typ != "infe" {
			continue
		}
		r := &reader{b: b, pos: e.start, end: e.end}
		v := r.uint(1)
		r.uint(3)
		var id int
		typ, contentType := "mime", ""
		switch {
		case v < 2:
			id = r.uint(2)
			r.uint(2)
			r.cstring()
			contentType = r.cstring()
		default:
			if v == 2 {
				id = r.uint(2)
			} else {
				id = r.uint(4)
			}
			r.uint(2)
			typ = string(b[r.pos:min(r.pos+4, r.end)])
			r.uint(4)
			r.cstring()
			if typ == "mime" {
				contentType = r.cstring()
			}
		}
		if r.short {
			return nil, errors.New("a HEIC item entry is cut short")
		}
		ct := strings.ToLower(contentType)
		if typ == "Exif" || typ == "mime" && (strings.Contains(ct, "xmp") || strings.Contains(ct, "rdf+xml")) {
			items[id] = true
		}
	}
	return items, nil
}

// cleanHEIC zeroes, in a copy of b, the bytes of every Exif and XMP item of its meta box.
func cleanHEIC(in []byte) ([]byte, error) {
	b := append([]byte(nil), in...)
	top, err := boxes(b, 0, len(b))
	if err != nil {
		return nil, err
	}
	var meta *box
	for k := range top {
		switch top[k].typ {
		case "moov":
			return nil, errors.New("an image sequence")
		case "meta":
			if meta != nil {
				return nil, errors.New("two meta boxes")
			}
			meta = &top[k]
		}
	}
	if meta == nil || meta.end-meta.start < 4 {
		return nil, errors.New("no meta box")
	}
	children, err := boxes(b, meta.start+4, meta.end)
	if err != nil {
		return nil, err
	}
	var iinf, iloc, idat *box
	for k := range children {
		switch children[k].typ {
		case "iinf":
			iinf = &children[k]
		case "iloc":
			iloc = &children[k]
		case "idat":
			idat = &children[k]
		}
	}
	if iinf == nil {
		return b, nil // no items, so no metadata items
	}
	items, err := metadataItems(b, *iinf)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return b, nil
	}
	if iloc == nil {
		return nil, errors.New("metadata items with no locations")
	}
	r := &reader{b: b, pos: iloc.start, end: iloc.end}
	v := r.uint(1)
	r.uint(3)
	if v > 2 {
		return nil, errors.New("an iloc version this cannot read")
	}
	sizes := r.uint(1)
	offsetSize, lengthSize := int(sizes>>4), int(sizes&0x0F)
	sizes = r.uint(1)
	baseSize, indexSize := int(sizes>>4), int(sizes&0x0F)
	if v == 0 {
		indexSize = 0
	}
	for _, s := range []int{offsetSize, lengthSize, baseSize, indexSize} {
		if s != 0 && s != 4 && s != 8 {
			return nil, errors.New("an iloc field size this cannot read")
		}
	}
	var count int
	if v < 2 {
		count = r.uint(2)
	} else {
		count = r.uint(4)
	}
	for ; count > 0 && !r.short; count-- {
		var id int
		if v < 2 {
			id = r.uint(2)
		} else {
			id = r.uint(4)
		}
		method := 0
		if v > 0 {
			method = r.uint(2) & 0x0F
		}
		dataRef := r.uint(2)
		base := r.uint(baseSize)
		extents := r.uint(2)
		for ; extents > 0 && !r.short; extents-- {
			r.uint(indexSize)
			off, n := base+r.uint(offsetSize), r.uint(lengthSize)
			if !items[id] {
				continue
			}
			var from, to int
			switch {
			case method == 0 && dataRef == 0:
				from, to = 0, len(b)
			case method == 1 && idat != nil:
				from, to = idat.start, idat.end
			default:
				return nil, errors.New("metadata stored where this cannot reach")
			}
			if n == 0 || off > to-from || n > to-from-off {
				return nil, errors.New("a metadata item runs past its data")
			}
			clear(b[from+off : from+off+n])
		}
	}
	if r.short {
		return nil, errors.New("the HEIC item locations are cut short")
	}
	return b, nil
}
