// Package imageclean cuts the hidden data out of a picture (jzaga): a phone photo says
// where it was taken. It copies over only the parts that draw the picture, so the
// pixels, colour profile, transparency and animation stay exactly as they were, and
// keeps one thing from the EXIF data, which way up it goes. Anything it can't follow
// to the end is refused, never half-cleaned.
package imageclean

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"slices"
)

// ErrUnreadable means the bytes aren't a PNG, JPEG or WebP this package can follow.
var ErrUnreadable = errors.New("imageclean: unreadable image")

const pngSig = "\x89PNG\r\n\x1a\n"

// Clean returns a copy of a PNG, JPEG or WebP without its hidden data. Cleaning a clean
// picture changes nothing.
func Clean(b []byte) ([]byte, error) {
	switch {
	case bytes.HasPrefix(b, []byte("\xff\xd8")):
		return cleanJPEG(b)
	case bytes.HasPrefix(b, []byte(pngSig)):
		return cleanPNG(b)
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return cleanWebP(b)
	}
	return nil, ErrUnreadable
}

func cleanJPEG(b []byte) ([]byte, error) {
	var body []byte
	turn, frame, scan := 0, false, false
	for i := 2; ; {
		// Stray bytes before a marker are dropped, as browsers skip them.
		for i+1 < len(b) && (b[i] != 0xff || b[i+1] == 0xff || b[i+1] == 0) {
			i++
		}
		// The end: its marker, or where a file is cut short, which browsers still draw once
		// there's a scan. Phones put a video or a second photo after the marker.
		if i+4 > len(b) || b[i+1] == 0xd9 || (scan && i+2+int(binary.BigEndian.Uint16(b[i+2:])) > len(b)) {
			if !frame || !scan {
				return nil, ErrUnreadable
			}
			out := []byte("\xff\xd8")
			if turn > 1 {
				out = appendSegment(out, 0xe1, append([]byte("Exif\x00\x00"), orientationEXIF(turn)...))
			}
			return append(append(out, body...), 0xff, 0xd9), nil
		}
		m, end := b[i+1], i+2+int(binary.BigEndian.Uint16(b[i+2:]))
		if m < 0xc0 || (m >= 0xd0 && m <= 0xd8) || end < i+4 || end > len(b) {
			return nil, ErrUnreadable
		}
		data := b[i+4 : end]
		switch {
		case m == 0xe0 && len(data) >= 14 && bytes.HasPrefix(data, []byte("JFIF\x00")):
			body = appendSegment(body, m, append(slices.Clone(data[:12]), 0, 0)) // without its thumbnail
		case m == 0xe1 && bytes.HasPrefix(data, []byte("Exif\x00\x00")):
			if turn == 0 {
				turn = orientation(data[6:])
			}
		case m == 0xe2 && bytes.HasPrefix(data, []byte("ICC_PROFILE\x00")):
			body = appendSegment(body, m, data)
		case m == 0xee && len(data) >= 12 && bytes.HasPrefix(data, []byte("Adobe")):
			body = appendSegment(body, m, data[:12]) // how the colours are stored
		case m <= 0xcf || m == 0xdb || m == 0xdc || m == 0xdd: // frame, tables, line count, restarts
			frame = frame || (m != 0xc4 && m != 0xc8 && m != 0xcc)
			body = appendSegment(body, m, data)
		case m == 0xda:
			scan = true
			body = appendSegment(body, m, data)
			// The scan runs to the next real marker: not a stuffed zero, padding or a restart.
			start := end
			for end+1 < len(b) && (b[end] != 0xff || b[end+1] == 0 || b[end+1] == 0xff || (b[end+1] >= 0xd0 && b[end+1] <= 0xd7)) {
				end++
			}
			if end+1 >= len(b) { // cut short, maybe halfway through a marker
				if end = len(b); end > start && b[end-1] == 0xff {
					end--
				}
			}
			body = append(body, b[start:end]...)
		}
		i = end
	}
}

func appendSegment(out []byte, marker byte, data []byte) []byte {
	out = append(out, 0xff, marker)
	out = binary.BigEndian.AppendUint16(out, uint16(len(data)+2))
	return append(out, data...)
}

// pngKeep is every PNG chunk that changes how the picture is drawn.
var pngKeep = []string{"IHDR", "PLTE", "IDAT", "IEND", "tRNS", "gAMA", "cHRM", "sRGB", "iCCP", "sBIT", "cICP", "mDCV", "cLLI", "acTL", "fcTL", "fdAT"}

func cleanPNG(b []byte) ([]byte, error) {
	const headerEnd = len(pngSig) + 12 + 13
	out := []byte(pngSig)
	turn, pixels := 0, false
	for i := len(pngSig); ; {
		if len(b)-i < 12 {
			return nil, ErrUnreadable
		}
		n := int64(binary.BigEndian.Uint32(b[i:]))
		if n > int64(len(b)-i-12) {
			return nil, ErrUnreadable
		}
		end, typ := i+12+int(n), string(b[i+4:i+8])
		if (i == len(pngSig)) != (typ == "IHDR") || (typ == "IHDR" && n != 13) {
			return nil, ErrUnreadable
		}
		switch {
		case slices.Contains(pngKeep, typ):
			out = append(out, b[i:end]...)
			pixels = pixels || typ == "IDAT"
		case typ == "eXIf":
			if turn == 0 {
				turn = orientation(b[i+8 : end-4])
			}
		case typ[0]&0x20 == 0: // the picture can't be drawn without it, and we don't know it
			return nil, ErrUnreadable
		}
		i = end
		if typ == "IEND" { // anything after it is dropped
			if !pixels {
				return nil, ErrUnreadable
			}
			if turn > 1 {
				exif := orientationEXIF(turn)
				chunk := binary.BigEndian.AppendUint32(nil, uint32(len(exif)))
				chunk = append(append(chunk, "eXIf"...), exif...)
				chunk = binary.BigEndian.AppendUint32(chunk, crc32.ChecksumIEEE(chunk[4:]))
				out = slices.Insert(out, headerEnd, chunk...)
			}
			return out, nil
		}
	}
}

const webpHasEXIF, webpHasXMP = 0x08, 0x04

func cleanWebP(b []byte) ([]byte, error) {
	size := int64(binary.LittleEndian.Uint32(b[4:]))
	if size < 4 || size > int64(len(b)-8) {
		return nil, ErrUnreadable
	}
	turn, flags, pixels := 0, -1, false // flags is where the extended header's are in out
	out := slices.Clone(b[:12])
	err := webpChunks(b[12:8+size], func(typ string, data []byte) error {
		switch typ {
		case "VP8X":
			if len(out) != 12 || len(data) != 10 {
				return ErrUnreadable
			}
			flags = len(out) + 8
		case "VP8 ", "VP8L":
			pixels = true
		case "ALPH", "ICCP", "ANIM":
		case "ANMF": // one frame: 16 bytes of placing, then its own chunks
			if len(data) < 16 {
				return ErrUnreadable
			}
			frame := slices.Clone(data[:16])
			if err := webpChunks(data[16:], func(typ string, data []byte) error {
				switch typ {
				case "VP8 ", "VP8L":
					pixels = true
				case "ALPH":
				default:
					return nil
				}
				frame = appendWebP(frame, typ, data)
				return nil
			}); err != nil {
				return err
			}
			data = frame
		case "EXIF":
			if turn == 0 {
				turn = orientation(bytes.TrimPrefix(data, []byte("Exif\x00\x00")))
			}
			return nil
		default:
			return nil
		}
		out = appendWebP(out, typ, data)
		return nil
	})
	if err != nil || !pixels {
		return nil, ErrUnreadable
	}
	if flags >= 0 {
		out[flags] &^= webpHasEXIF | webpHasXMP
		if turn > 1 {
			out[flags] |= webpHasEXIF
			out = appendWebP(out, "EXIF", orientationEXIF(turn))
		}
	}
	binary.LittleEndian.PutUint32(out[4:], uint32(len(out)-8))
	return out, nil
}

func webpChunks(b []byte, each func(typ string, data []byte) error) error {
	for len(b) > 0 {
		if len(b) < 8 {
			return ErrUnreadable
		}
		n := int64(binary.LittleEndian.Uint32(b[4:]))
		if n > int64(len(b)-8) {
			return ErrUnreadable
		}
		if err := each(string(b[:4]), b[8:8+n]); err != nil {
			return err
		}
		b = b[min(8+n+n%2, int64(len(b))):] // some writers leave the last padding byte off
	}
	return nil
}

func appendWebP(out []byte, typ string, data []byte) []byte {
	out = append(out, typ...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(data)))
	out = append(out, data...)
	if len(data)%2 == 1 {
		out = append(out, 0)
	}
	return out
}

// orientation reads which way up a picture goes, 1 to 8, from EXIF data. Data that
// makes no sense is 1, as browsers take it.
func orientation(t []byte) int {
	var o binary.ByteOrder = binary.BigEndian
	switch {
	case bytes.HasPrefix(t, []byte("II*\x00")):
		o = binary.LittleEndian
	case !bytes.HasPrefix(t, []byte("MM\x00*")):
		return 1
	}
	if len(t) < 8 {
		return 1
	}
	at := int64(o.Uint32(t[4:]))
	if at+2 > int64(len(t)) {
		return 1
	}
	n := int(o.Uint16(t[at:]))
	for e := t[at+2:]; n > 0 && len(e) >= 12; n, e = n-1, e[12:] {
		if o.Uint16(e) == 0x0112 && o.Uint16(e[2:]) == 3 {
			if v := int(o.Uint16(e[8:])); v >= 1 && v <= 8 {
				return v
			}
			return 1
		}
	}
	return 1
}

// orientationEXIF is EXIF data that says only which way up the picture goes.
func orientationEXIF(turn int) []byte {
	return []byte{'M', 'M', 0, '*', 0, 0, 0, 8, 0, 1, 0x01, 0x12, 0, 3, 0, 0, 0, 1, 0, byte(turn), 0, 0, 0, 0, 0, 0}
}
