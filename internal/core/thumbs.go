package core

import (
	"crypto/sha256"
	"encoding/hex"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const (
	thumbAlgoVersion   = "v1"
	maxDecodePixels    = 80_000_000 // Guard against huge decompression bombs
	DefaultThumbSize   = 320
	DefaultPreviewSize = 1600
)

// ThumbCache stores derived JPEG thumbnails in the private application cache directory.
// Never writes into the user's media root.
type ThumbCache struct {
	rootDir string
}

// NewThumbCache creates a ThumbCache rooted at cache/<libID>/thumbs.
func NewThumbCache(dataDir, libraryID string) *ThumbCache {
	return &ThumbCache{rootDir: ThumbsDir(dataDir, libraryID)}
}

// PathFor returns the bucketed cache path for a file version and target max edge size.
func (tc *ThumbCache) PathFor(fileID, version string, maxEdge int) string {
	sum := sha256.Sum256([]byte(fileID + "|" + version + "|" + strconv.Itoa(maxEdge) + "|" + thumbAlgoVersion))
	key := hex.EncodeToString(sum[:16])
	return filepath.Join(tc.rootDir, key[:2], key+".jpg")
}

// GetOrCreate returns the cached JPEG thumbnail path for a local image/GIF file.
// Uses bounded header inspection before full decode and atomic temp-file publish.
func (tc *ThumbCache) GetOrCreate(absSource, fileID, version string, maxEdge int) (string, error) {
	if maxEdge <= 0 {
		maxEdge = DefaultThumbSize
	}
	dst := tc.PathFor(fileID, version, maxEdge)
	if info, err := os.Stat(dst); err == nil && info.Size() > 0 {
		return dst, nil
	}

	// Inspect dimensions before allocating full pixel buffer.
	cfgFile, err := os.Open(absSource)
	if err != nil {
		return "", err
	}
	cfg, _, cfgErr := image.DecodeConfig(cfgFile)
	_ = cfgFile.Close()
	if cfgErr != nil {
		return "", cfgErr
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxDecodePixels {
		return "", NewError(ErrCodePathInvalid, ExitInternal, false, "skip_preview", "图片尺寸超出安全解码预算", nil)
	}

	srcFile, err := os.Open(absSource)
	if err != nil {
		return "", err
	}
	img, _, err := image.Decode(srcFile)
	_ = srcFile.Close()
	if err != nil {
		return "", err
	}

	out := resizeFit(img, maxEdge)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", err
	}
	tmp := dst + ".tmp." + strconv.Itoa(os.Getpid())
	tf, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	if err := jpeg.Encode(tf, out, &jpeg.Options{Quality: 84}); err != nil {
		_ = tf.Close()
		_ = os.Remove(tmp)
		return "", err
	}
	if err := tf.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		if info, statErr := os.Stat(dst); statErr == nil && info.Size() > 0 {
			return dst, nil
		}
		return "", err
	}
	return dst, nil
}

func resizeFit(src image.Image, maxEdge int) image.Image {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw <= maxEdge && sh <= maxEdge {
		return src
	}
	var dw, dh int
	if sw >= sh {
		dw = maxEdge
		dh = max(1, sh*maxEdge/sw)
	} else {
		dh = maxEdge
		dw = max(1, sw*maxEdge/sh)
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	draw.BiLinear.Scale(dst, dst.Bounds(), src, b, draw.Over, nil)
	return dst
}
