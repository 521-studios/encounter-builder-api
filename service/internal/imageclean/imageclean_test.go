package imageclean

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"reflect"
	"strings"
	"testing"
)

// Every picture here is made up, and every hidden part in it says SECRET.

// exif is made-up EXIF data: a description, which way up, and a GPS pointer.
func exif(o binary.ByteOrder, turn uint16) []byte {
	b := []byte("II*\x00")
	if o == binary.BigEndian {
		b = []byte("MM\x00*")
	}
	app := o.(binary.AppendByteOrder)
	b = app.AppendUint16(app.AppendUint32(b, 8), 3)
	for _, e := range [][4]uint32{{0x010e, 2, 7, 50}, {0x0112, 3, 1, uint32(turn)}, {0x8825, 4, 1, 50}} {
		b = app.AppendUint32(app.AppendUint16(app.AppendUint16(b, uint16(e[0])), uint16(e[1])), e[2])
		if e[1] == 3 {
			b = app.AppendUint16(app.AppendUint16(b, uint16(e[3])), 0)
		} else {
			b = app.AppendUint32(b, e[3])
		}
	}
	return append(b, "\x00\x00\x00\x00SECRET place 39.7N 105W"...)
}

func picture() image.Image {
	m := image.NewNRGBA(image.Rect(0, 0, 40, 30))
	for i := range m.Pix {
		m.Pix[i] = byte(i * 7)
	}
	return m
}

func seg(marker byte, data string) string { return string(appendSegment(nil, marker, []byte(data))) }

func jpegWith(extra string) []byte {
	var b bytes.Buffer
	_ = jpeg.Encode(&b, picture(), nil)
	raw := b.String()
	sos := strings.Index(raw, "\xff\xda")
	return []byte(raw[:2] + extra + raw[2:sos] + seg(0xfe, "SECRET before the scan") + raw[sos:] + "SECRET video after the end")
}

func chunk(typ, data string) string {
	b := binary.BigEndian.AppendUint32(nil, uint32(len(data)))
	b = append(b, typ+data...)
	return string(binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(b[4:])))
}

func pngWith(extra string) []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, picture())
	raw := b.String()
	return []byte(raw[:33] + extra + raw[33:len(raw)-12] + chunk("tEXt", "Comment\x00SECRET") + raw[len(raw)-12:] + "SECRET after the end")
}

// Two 3x2 WebP files with EXIF (turned 6) and XMP: one still, with a colour profile, and one animated.
const (
	stillWebP = "UklGRpoAAABXRUJQVlA4WAoAAAA8AAAAAgAAAQAASUNDUAgAAABQUk9GSUxFIVZQOEwWAAAALwJAABAP8I//QR6UB/5HGm5wENH/EEVYSUY0AAAATU0AKgAAAAgAAgEOAAIAAAANAAAAJgESAAMAAAABAAYAAAAAAABTRUNSRVQgcGxhY2UAAFhNUCARAAAAPHg+U0VDUkVUIHhtcDwveD4A"
	movieWebP = "UklGRqQBAABXRUJQVlA4WAoAAAAeAAAAAgAAAQAAQU5JTQYAAAAAAAAAAABBTk1GcgAAAAAAAAAAAAIAAAEAAGQAAAJBTFBIBwAAAAD/gICAgIAAVlA4IEoAAABQAQCdASoDAAIAAUAmJagABHQAAP7xCw/7WjqP2TTSaqi//8NQzvL9o/43gHicL//9h19NX5O/qb//9xn//0Ovpq/J39Tf/WgAAEFOTUauAAAAAAAAAAAAAgAAAQAAZAAAAkFMUEgHAAAAAICAgICA/wBWUDgghgAAAFABAJ0BKgMAAgABQCYlqAAFjAAA/sPf4pyP8n/+RX/yEHv+xa5z//1cqKKz+07cl46//Vz8av/VC//Vz8av/VC//Vz8av/W//673/fCO/+u9/3xy//Xe/745f//R4+Ctif/1lf//Dx8FbE+v3/7r/4EVfsA/Y3/+zeqf+BFX7AP2N/uAAAARVhJRjoAAABFeGlmAABNTQAqAAAACAACAQ4AAgAAAA0AAAAmARIAAwAAAAEABgAAAAAAAFNFQ1JFVCBwbGFjZQAAWE1QIAYAAABTRUNSRVQ="
)

// Two 40x24 JPEG files the standard library can't write: one with a restart marker after every
// block, as cameras do, and a progressive one, which has many scans.
const (
	restartJPEG     = "/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDABQODxIPDRQSEBIXFRQYHjIhHhwcHj0sLiQySUBMS0dARkVQWnNiUFVtVkVGZIhlbXd7gYKBTmCNl4x9lnN+gXz/2wBDARUXFx4aHjshITt8U0ZTfHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHz/wAARCAAYACgDASIAAhEBAxEB/8QAHwAAAQUBAQEBAQEAAAAAAAAAAAECAwQFBgcICQoL/8QAtRAAAgEDAwIEAwUFBAQAAAF9AQIDAAQRBRIhMUEGE1FhByJxFDKBkaEII0KxwRVS0fAkM2JyggkKFhcYGRolJicoKSo0NTY3ODk6Q0RFRkdISUpTVFVWV1hZWmNkZWZnaGlqc3R1dnd4eXqDhIWGh4iJipKTlJWWl5iZmqKjpKWmp6ipqrKztLW2t7i5usLDxMXGx8jJytLT1NXW19jZ2uHi4+Tl5ufo6erx8vP09fb3+Pn6/8QAHwEAAwEBAQEBAQEBAQAAAAAAAAECAwQFBgcICQoL/8QAtREAAgECBAQDBAcFBAQAAQJ3AAECAxEEBSExBhJBUQdhcRMiMoEIFEKRobHBCSMzUvAVYnLRChYkNOEl8RcYGRomJygpKjU2Nzg5OkNERUZHSElKU1RVVldYWVpjZGVmZ2hpanN0dXZ3eHl6goOEhYaHiImKkpOUlZaXmJmaoqOkpaanqKmqsrO0tba3uLm6wsPExcbHyMnK0tPU1dbX2Nna4uPk5ebn6Onq8vP09fb3+Pn6/90ABAAB/9oADAMBAAIRAxEAPwDl0t/ap0tvarsdv7VajtvapprnMqeIsf/QxUtfap0tPatARBeMZNSLCze30qpeyi+XdnXSxDP/0aa2gHXiitNbVVxniipbj1SXqz2419Nz/9Iit/arQh2qMDk0UVzU5yjRclueHTm7n//TvRW3tUyxEnCjA9aKK5JNxUYx0uclKbP/1NpbdV4xk+lFFFeY5yUnGOljaMnY/9k="
	progressiveJPEG = "/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDABQODxIPDRQSEBIXFRQYHjIhHhwcHj0sLiQySUBMS0dARkVQWnNiUFVtVkVGZIhlbXd7gYKBTmCNl4x9lnN+gXz/2wBDARUXFx4aHjshITt8U0ZTfHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHz/wgARCAAYACgDASIAAhEBAxEB/8QAGAABAQEBAQAAAAAAAAAAAAAAAAIDBAX/xAAYAQADAQEAAAAAAAAAAAAAAAABAgQDBf/aAAwDAQACEAMQAAAB8u99QnPfRTUYuktEamfEqwUWM6f/xAAYEAEAAwEAAAAAAAAAAAAAAAAAAQISEf/aAAgBAQABBQLLLLLKKoq44yiriKuMv//EABcRAAMBAAAAAAAAAAAAAAAAAAABAgP/2gAIAQMBAT8BnQnQVksliZ//xAAZEQADAQEBAAAAAAAAAAAAAAAAAREhAhL/2gAIAQIBAT8B50flYYctrijyJFdiP//EABQQAQAAAAAAAAAAAAAAAAAAADD/2gAIAQEABj8Cf//EABgQAQEBAQEAAAAAAAAAAAAAAAEAECFR/9oACAEBAAE/ISEKU2HENgmHJgeIBf/aAAwDAQACAAMAAAAQRdNCDC//xAAYEQEBAQEBAAAAAAAAAAAAAAAAAREhMf/aAAgBAwEBPxDBZx9V1dTH/8QAGhEBAQADAQEAAAAAAAAAAAAAAQARIUExcf/aAAgBAgEBPxAXK6ZegPrKB7JGhmSWjF//xAAbEAADAQEBAQEAAAAAAAAAAAAAARFhIVExcf/aAAgBAQABPxDIzMjMSvvDAxEvErMD8IF4ZCgi6zMa3Ei9OBK/D//Z"
)

func palettePNG() []byte {
	m := image.NewPaletted(image.Rect(0, 0, 9, 9), color.Palette{color.NRGBA{}, color.NRGBA{R: 200, A: 255}, color.NRGBA{B: 90, A: 128}})
	for i := range m.Pix {
		m.Pix[i] = byte(i % 3)
	}
	var b bytes.Buffer
	_ = png.Encode(&b, m)
	return append(b.Bytes(), "SECRET"...)
}

func decode64(s string) []byte {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

func samples() map[string][]byte {
	iptc := seg(0xed, "Photoshop 3.0\x00SECRET")
	adobe := seg(0xee, "Adobe\x00\x64\x00\x00\x00\x00\x01SECRET")
	jfif := seg(0xe0, "JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x01\x01SECRET")
	icc := seg(0xe2, "ICC_PROFILE\x00\x01\x01PROFILE")
	hidden := iptc + icc + seg(0xe1, "http://ns.adobe.com/xap/1.0/\x00SECRET") + seg(0xe2, "MPF\x00SECRET") + seg(0xe0, "JFXX\x00SECRET")
	return map[string][]byte{
		"jpeg turned, little-endian": jpegWith(seg(0xe1, "Exif\x00\x00"+string(exif(binary.LittleEndian, 6))) + jfif + adobe + hidden),
		"jpeg turned, big-endian":    jpegWith("\xff\xff" + seg(0xe1, "Exif\x00\x00"+string(exif(binary.BigEndian, 8)))[1:] + hidden),
		"jpeg upright":               jpegWith(seg(0xe1, "Exif\x00\x00"+string(exif(binary.BigEndian, 1)))),
		"png turned":                 pngWith(chunk("iCCP", "p\x00\x00PROFILE") + chunk("eXIf", string(exif(binary.LittleEndian, 3))) + chunk("zTXt", "x\x00\x00SECRET") + chunk("iTXt", "XML:com.adobe.xmp\x00SECRET") + chunk("tIME", "SECRET!")),
		"png palette":                palettePNG(),
		"jpeg restarts":              append(decode64(restartJPEG), "SECRET"...),
		"jpeg progressive":           append(decode64(progressiveJPEG), "SECRET"...),
		"jpeg stray bytes":           jpegWith("\x00SECRET" + seg(0xfe, "x") + "\x00"),
		"png upright":                pngWith(chunk("acTL", "\x00\x00\x00\x01\x00\x00\x00\x00") + chunk("prVt", "SECRET")),
		"webp still":                 append(decode64(stillWebP), "SECRET after the end"...),
		"webp animated":              decode64(movieWebP),
	}
}

func pixels(t *testing.T, b []byte) image.Image {
	t.Helper()
	m, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestClean(t *testing.T) {
	turns := map[string]string{"jpeg turned, little-endian": "\x06", "jpeg turned, big-endian": "\x08", "png turned": "\x03", "webp still": "\x06", "webp animated": "\x06"}
	keeps := map[string][]string{
		"jpeg turned, little-endian": {"PROFILE", "JFIF", "Adobe"}, "jpeg turned, big-endian": {"PROFILE"}, "png turned": {"PROFILE"}, "png upright": {"acTL"},
		"webp still":    {"PROFILE!", string(decode64(stillWebP)[46:76])},                                     // the whole VP8L chunk
		"webp animated": {string(decode64(movieWebP)[30:strings.Index(string(decode64(movieWebP)), "EXIF")])}, // every frame
	}
	for name, dirty := range samples() {
		before := bytes.Clone(dirty)
		got, err := Clean(dirty)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !bytes.Equal(before, dirty) {
			t.Errorf("%s: changed its input", name)
		}
		if !bytes.Contains(dirty, []byte("SECRET")) || bytes.Contains(got, []byte("SECRET")) {
			t.Errorf("%s: hidden data kept: %q", name, got)
		}
		for _, k := range keeps[name] {
			if !bytes.Contains(got, []byte(k)) {
				t.Errorf("%s: lost %q", name, k)
			}
		}
		tag := []byte("MM\x00*\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00" + turns[name])
		if want := turns[name] != ""; bytes.Contains(got, tag) != want || bytes.Contains(got, []byte("MM\x00*")) != want {
			t.Errorf("%s: says which way up %t, want %t", name, !want, want)
		}
		if again, err := Clean(got); err != nil || !bytes.Equal(again, got) {
			t.Errorf("%s: cleaning it again changed it (%v)", name, err)
		}
		if strings.HasPrefix(name, "webp") {
			if n := int(binary.LittleEndian.Uint32(got[4:])); n != len(got)-8 || got[20]&webpHasXMP != 0 || got[20]&webpHasEXIF == 0 {
				t.Errorf("%s: size %d of %d, flags %x", name, n, len(got), got[20])
			}
			continue // the standard library can't decode it
		}
		if !reflect.DeepEqual(pixels(t, got), pixels(t, dirty)) {
			t.Errorf("%s: the picture changed", name)
		}
	}
}

// A JPEG cut short still shows in a browser, so it's cleaned, not refused.
func TestCleanJPEGCutShort(t *testing.T) {
	whole := jpegWith(seg(0xfe, "SECRET"))
	end := bytes.Index(whole, []byte("\xff\xd9SECRET"))
	for _, cut := range []int{end - 20, end, end + 1} {
		got, err := Clean(whole[:cut])
		if err != nil || !bytes.HasSuffix(got, []byte("\xff\xd9")) || bytes.Contains(got, []byte("SECRET")) {
			t.Errorf("cut at %d of %d: %v", cut, end, err)
		}
		if again, err := Clean(got); err != nil || !bytes.Equal(again, got) {
			t.Errorf("cut at %d: cleaning it again changed it (%v)", cut, err)
		}
	}
}

// A progressive one is cut anywhere from its first scan on; padding before a restart stays drawable.
func TestCleanJPEGCutBetweenScans(t *testing.T) {
	whole := decode64(progressiveJPEG)
	for cut := bytes.Index(whole, []byte("\xff\xda")) + 20; cut < len(whole); cut++ {
		if got, err := Clean(whole[:cut]); err != nil || !bytes.HasSuffix(got, []byte("\xff\xd9")) {
			t.Fatalf("cut at %d of %d: %v", cut, len(whole), err)
		}
	}
	// The standard library won't decode this one, but browsers skip the pair.
	if got, err := Clean(jpegWith("\xff\x00SECRET")); err != nil || bytes.Contains(got, []byte("SECRET")) {
		t.Fatalf("a stray ff 00: %v", err)
	}
	padded := bytes.Replace(decode64(restartJPEG), []byte("\xff\xd0"), []byte("\xff\xff\xd0"), 1)
	if got, err := Clean(padded); err != nil || !bytes.Contains(got, []byte("\xff\xd1")) {
		t.Fatalf("padding before a restart: %v", err)
	}
}

func TestCleanRefuses(t *testing.T) {
	good := pngWith("")
	size := func(b []byte, at int, v string) []byte {
		b = bytes.Clone(b)
		copy(b[at:], v)
		return b
	}
	for name, b := range map[string][]byte{
		"nothing":              nil,
		"text":                 []byte("hello"),
		"gif":                  []byte("GIF89a......"),
		"jpeg start only":      []byte("\xff\xd8"),
		"jpeg end only":        []byte("\xff\xd8\xff\xd9"),
		"jpeg no picture":      []byte("\xff\xd8" + seg(0xfe, "x") + "\xff\xd9"),
		"jpeg long segment":    []byte("\xff\xd8\xff\xe1\xff\xffSECRET"),
		"jpeg short segment":   []byte("\xff\xd8\xff\xe1\x00\x01\xff\xd9"),
		"jpeg junk":            []byte("\xff\xd8junk"),
		"jpeg scan header end": []byte("\xff\xd8\xff\xda\x00\x03\xff"), // found by FuzzClean
		"png start only":       []byte(pngSig),
		"png no header":        []byte(pngSig + chunk("IDAT", "x") + chunk("IEND", "")),
		"png no picture":       []byte(pngSig + chunk("IHDR", strings.Repeat("x", 13)) + chunk("IEND", "")),
		"png short header":     []byte(pngSig + chunk("IHDR", "x") + chunk("IDAT", "x") + chunk("IEND", "")),
		"png unknown critical": pngWith(chunk("ABCD", "x")),
		"png cut short":        good[:len(good)-len("SECRET after the end")-1],
		"png lying size":       size(good, 33, "\xff\xff\xff\xff"),
		"webp lying file size": size(decode64(stillWebP), 4, "\xff\xff\xff\xff"),
		"webp tiny file size":  size(decode64(stillWebP), 4, "\x00\x00\x00\x00"),
		"webp lying chunk":     size(decode64(stillWebP), 34, "\xff\xff\xff\xff"),
		"webp short header":    []byte("RIFF\x0c\x00\x00\x00WEBPVP8X\x00\x00\x00\x00"),
		"webp no picture":      []byte("RIFF\x04\x00\x00\x00WEBP"),
		"webp short frame":     []byte("RIFF\x0c\x00\x00\x00WEBPANMF\x00\x00\x00\x00"),
	} {
		if got, err := Clean(b); err != ErrUnreadable || got != nil {
			t.Errorf("%s = %d bytes, %v; want refused", name, len(got), err)
		}
	}
}

func TestOrientation(t *testing.T) {
	good := exif(binary.BigEndian, 5)
	for i := range good { // cut anywhere, it never panics
		orientation(good[:i])
	}
	for b, want := range map[string]int{
		string(good): 5, string(exif(binary.LittleEndian, 9)): 1, string(exif(binary.LittleEndian, 0)): 1, "": 1, "MM\x00*": 1,
		"MM\x00*\xff\xff\xff\xff\x00\x01": 1, "MM\x00*\x00\x00\x00\x08\xff\xff": 1,
	} {
		if got := orientation([]byte(b)); got != want {
			t.Errorf("orientation(%q) = %d, want %d", b, got, want)
		}
	}
}

func FuzzClean(f *testing.F) {
	for _, b := range samples() {
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		got, err := Clean(b)
		if err != nil {
			return
		}
		if len(got) > len(b)+64 {
			t.Fatalf("grew from %d to %d", len(b), len(got))
		}
		if again, err := Clean(got); err != nil || !bytes.Equal(again, got) {
			t.Fatalf("cleaning it again changed it (%v)", err)
		}
	})
}
