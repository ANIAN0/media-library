package core

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Read only the TIFF orientation entry in JPEG APP1. Unknown tags leave
// the source unchanged. Rotate through a view so we don't allocate a second
// full-size bitmap just to generate a thumbnail.
func jpegOrientation(r io.Reader) int {
	stream := io.LimitReader(r, 1<<20)
	var h [4]byte
	if _, err := io.ReadFull(stream, h[:2]); err != nil || h[0] != 255 || h[1] != 216 {
		return 1
	}
	for {
		if _, err := io.ReadFull(stream, h[:]); err != nil || h[0] != 255 || h[1] == 218 {
			return 1
		}
		length := int(binary.BigEndian.Uint16(h[2:])) - 2
		if length < 0 {
			return 1
		}
		if h[1] != 225 {
			if _, err := io.CopyN(io.Discard, stream, int64(length)); err != nil {
				return 1
			}
			continue
		}
		b := make([]byte, length)
		if _, err := io.ReadFull(stream, b); err != nil {
			return 1
		}
		if len(b) < 14 || !bytes.HasPrefix(b, []byte("Exif\x00\x00")) {
			continue
		}
		b = b[6:]
		var order binary.ByteOrder = binary.LittleEndian
		if string(b[:2]) == "MM" {
			order = binary.BigEndian
		} else if string(b[:2]) != "II" {
			return 1
		}
		if order.Uint16(b[2:]) != 42 {
			return 1
		}
		i := int(order.Uint32(b[4:]))
		if i < 8 || i > len(b)-2 {
			return 1
		}
		n := int(order.Uint16(b[i:]))
		i += 2
		for ; n > 0 && i+12 <= len(b); n-- {
			if order.Uint16(b[i:]) == 274 && order.Uint16(b[i+2:]) == 3 && order.Uint32(b[i+4:]) == 1 {
				return int(order.Uint16(b[i+8:]))
			}
			i += 12
		}
		return 1
	}
}

type orientedView struct {
	image.Image
	orientation int
}

func oriented(src image.Image, n int) image.Image {
	if n < 2 || n > 8 {
		return src
	}
	return orientedView{src, n}
}
func (v orientedView) Bounds() image.Rectangle {
	b := v.Image.Bounds()
	if v.orientation >= 5 {
		return image.Rect(0, 0, b.Dy(), b.Dx())
	}
	return image.Rect(0, 0, b.Dx(), b.Dy())
}
func (v orientedView) At(x, y int) color.Color {
	b := v.Image.Bounds()
	if v.orientation >= 5 {
		x, y = y, x
	}
	switch v.orientation {
	case 2, 3, 7, 8:
		x = b.Dx() - 1 - x
	}
	switch v.orientation {
	case 3, 4, 6, 7:
		y = b.Dy() - 1 - y
	}
	return v.Image.At(x+b.Min.X, y+b.Min.Y)
}

// MyGo 0.11 calls gif.DecodeAll. Bound both compressed bytes and decoded
// frame areas before handing off; over-budget animations use a static frame.
func ReadAnimation(p string) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (24<<20)+1))
	bad := errors.New("动图超过预览预算或数据不完整")
	if err != nil || len(data) > 24<<20 || len(data) < 13 || string(data[:3]) != "GIF" {
		return nil, bad
	}
	u := func(i int) int { return int(binary.LittleEndian.Uint16(data[i:])) }
	palette := func(b byte) int {
		if b&128 == 0 {
			return 0
		}
		return 6 << (b & 7)
	}
	w, h := u(6), u(8)
	if w == 0 || h == 0 {
		return nil, bad
	}
	budget := int64(96<<20) - int64(w)*int64(h)*8
	frames := 0
	for i := 13 + palette(data[10]); i < len(data); {
		switch data[i] {
		case 0x3b:
			if frames == 0 {
				return nil, bad
			}
			return data, nil
		case 0x21:
			i += 2
		case 0x2c:
			if i+11 > len(data) {
				return nil, bad
			}
			fw, fh := u(i+5), u(i+7)
			frames++
			budget -= int64(fw) * int64(fh)
			if budget < 0 || frames > 1000 || u(i+1)+fw > w || u(i+3)+fh > h {
				return nil, bad
			}
			i += 11 + palette(data[i+9])
		default:
			return nil, bad
		}
		for {
			if i >= len(data) {
				return nil, bad
			}
			n := int(data[i])
			i++
			if n == 0 {
				break
			}
			i += n
		}
	}
	return nil, bad
}

// Trim only our versioned cache files, never user media.
func (tc *ThumbCache) Trim(ctx context.Context) {
	type entry struct {
		p              string
		size, modified int64
	}
	var entries []entry
	var used int64
	if checkLocalPath(tc.rootDir) != nil {
		return
	}
	err := filepath.WalkDir(tc.rootDir, func(p string, d os.DirEntry, e error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if e != nil {
			return nil
		}
		info, e := d.Info()
		if e != nil || isReparsePoint(info) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		key := strings.TrimSuffix(strings.TrimSuffix(d.Name(), ".jpg"), ".png")
		if len(key) != 32 || key == d.Name() || filepath.Base(filepath.Dir(p)) != key[:2] || strings.Trim(key, "0123456789abcdef") != "" {
			return nil
		}
		used += info.Size()
		entries = append(entries, entry{p, info.Size(), info.ModTime().UnixNano()})
		return nil
	})
	const limit int64 = 4 << 30
	if err != nil || used <= limit {
		return
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].modified < entries[j].modified })
	root, err := os.OpenRoot(tc.rootDir)
	if err != nil {
		return
	}
	defer root.Close()
	for _, v := range entries {
		if ctx.Err() != nil || used <= limit*8/10 {
			break
		}
		rel, e := filepath.Rel(tc.rootDir, v.p)
		if e == nil && root.Remove(rel) == nil {
			used -= v.size
		}
	}
}
