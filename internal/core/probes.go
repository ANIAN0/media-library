package core

import (
	"context"
	"encoding/binary"
	"image"
	"io"
	"os"
)

// Read MP4/MOV headers only. Skip mdat, unsupported tracks and malformed boxes.
func movieInfo(f *os.File) (width, height int, seconds float64) {
	st, e := f.Stat()
	if e != nil {
		return
	}
	budget := 4096
	var boxes func(int64, int64, int)
	boxes = func(pos, end int64, depth int) {
		for pos+8 <= end && budget > 0 {
			budget--
			var h [16]byte
			if _, e := f.ReadAt(h[:8], pos); e != nil {
				return
			}
			size := int64(binary.BigEndian.Uint32(h[:]))
			start := pos + 8
			if size == 1 {
				if _, e := f.ReadAt(h[8:], start); e != nil {
					return
				}
				size = int64(binary.BigEndian.Uint64(h[8:]))
				start += 8
			}
			if size < start-pos || size > end-pos {
				return
			}
			next := pos + size
			switch string(h[4:8]) {
			case "moov":
				if depth == 0 {
					boxes(start, next, 1)
				}
			case "trak":
				if depth == 1 {
					boxes(start, next, 2)
				}
			case "mvhd":
				var data [32]byte
				if next-start >= 32 {
					if _, e := f.ReadAt(data[:], start); e == nil {
						scale := binary.BigEndian.Uint32(data[12:])
						duration := uint64(binary.BigEndian.Uint32(data[16:]))
						if data[0] == 1 {
							scale = binary.BigEndian.Uint32(data[20:])
							duration = binary.BigEndian.Uint64(data[24:])
						}
						if scale > 0 {
							seconds = float64(duration) / float64(scale)
						}
					}
				}
			case "tkhd":
				if next-start >= 84 {
					if _, e := f.ReadAt(h[:8], next-8); e == nil {
						w, hgt := int(binary.BigEndian.Uint16(h[:])), int(binary.BigEndian.Uint16(h[4:]))
						if w*hgt > width*height {
							width, height = w, hgt
						}
					}
				}
			}
			pos = next
		}
	}
	boxes(0, st.Size(), 0)
	return
}

func (s *IndexStore) probeMedia(ctx context.Context) error {
	state, e := OpenStateStore(s.dataDir)
	if e != nil {
		return e
	}
	lib, e := state.GetLibrary(ctx, s.libraryID)
	state.Close()
	if e != nil || lib.State != "online" {
		return e
	}
	last := ""
	for {
		rows, e := s.db.QueryContext(ctx, `SELECT f.rel_path,f.version,f.kind FROM files f LEFT JOIN probes p ON p.rel=f.rel_path AND p.version=f.version WHERE p.width IS NULL AND f.rel_path>? ORDER BY f.rel_path LIMIT 128`, last)
		if e != nil {
			return e
		}
		var batch []FileRecord
		for rows.Next() {
			var f FileRecord
			if e = rows.Scan(&f.RelPath, &f.Version, &f.Kind); e != nil {
				rows.Close()
				return e
			}
			batch = append(batch, f)
			last = f.RelPath
		}
		rows.Close()
		if e = rows.Err(); e != nil || len(batch) == 0 {
			return e
		}
		var ready []FileRecord
		for _, item := range batch {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			path, e := lib.CheckedFile(item)
			if e != nil {
				continue
			}
			file, e := os.Open(path)
			if e != nil {
				continue
			}
			if item.Kind == KindVideo {
				item.Width, item.Height, item.DurationS = movieInfo(file)
			} else if cfg, format, e := image.DecodeConfig(io.LimitReader(file, 8<<20)); e == nil {
				item.Width, item.Height = cfg.Width, cfg.Height
				if format == "jpeg" {
					file.Seek(0, 0)
					if jpegOrientation(file) >= 5 {
						item.Width, item.Height = item.Height, item.Width
					}
				}
			}
			file.Close()
			ready = append(ready, item)
		}
		tx, e := s.db.BeginTx(ctx, nil)
		if e != nil {
			return e
		}
		for _, f := range ready {
			if _, e = tx.ExecContext(ctx, `INSERT INTO probes(rel,version,identity,width,height,duration) SELECT rel_path,version,'',?,?,? FROM files WHERE rel_path=? AND version=? ON CONFLICT(rel) DO UPDATE SET width=excluded.width,height=excluded.height,duration=excluded.duration,version=excluded.version`, f.Width, f.Height, f.DurationS, f.RelPath, f.Version); e != nil {
				tx.Rollback()
				return e
			}
		}
		if e = tx.Commit(); e != nil {
			return e
		}
	}
}
