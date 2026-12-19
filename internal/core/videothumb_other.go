//go:build !windows

package core

import "image"

func extractVideoThumb(_ string, _ int) (image.Image, error) {
	return nil, NewError(ErrCodePathInvalid, ExitInternal, false, "skip_thumb", "当前平台暂不支持视频封面提取", nil)
}
