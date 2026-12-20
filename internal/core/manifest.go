package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// RawManifest models the read-only post.json v1 contract written by social tools.
type RawManifest struct {
	SchemaVersion int                `json:"schemaVersion"`
	Revision      int64              `json:"revision"`
	Platform      string             `json:"platform"`
	PostID        string             `json:"postId"`
	Author        RawManifestAuthor  `json:"author"`
	Title         *string            `json:"title"`
	Text          *string            `json:"text"`
	PublishedAt   *string            `json:"publishedAt"`
	URL           *string            `json:"url"`
	State         string             `json:"state"`
	Assets        []RawManifestAsset `json:"assets"`
}

// RawManifestAuthor identifies the author captured at archive time.
type RawManifestAuthor struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// RawManifestAsset describes a single archived file inside the post directory.
type RawManifestAsset struct {
	AssetID string `json:"assetId"`
	Version int    `json:"version"`
	Order   int    `json:"order"`
	File    string `json:"file"`
	Kind    string `json:"kind"`
	Bytes   int64  `json:"bytes"`
	SHA256  string `json:"sha256,omitempty"`
	PairID  string `json:"pairId,omitempty"`
	Role    string `json:"role,omitempty"` // still, motion
}

// ParsedManifest contains validated post metadata and asset bindings.
type ParsedManifest struct {
	Post   PostSummary
	Assets []RawManifestAsset
	// Pairs maps a validated pairId to its still and motion filenames.
	Pairs map[string]MediaPair
}

// MediaPair links exactly one still image and one motion video inside a post directory.
type MediaPair struct {
	PairID     string
	StillFile  string
	MotionFile string
}

// ParseManifestFile reads and validates a post.json inside absDir.
// Returns (nil, nil) when post.json does not exist.
// Untrusted manifests never cause fatal scan errors; invalid manifests return warnings.
func ParseManifestFile(absDir, relDir string) (*ParsedManifest, []string) {
	path := filepath.Join(absDir, ManifestFilename)
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, []string{"无法读取清单文件信息"}
	}
	if isReparsePoint(info) || !info.Mode().IsRegular() {
		return nil, []string{"清单不是普通文件，已降级为普通目录"}
	}
	if info.Size() > MaxManifestBytes {
		return nil, []string{fmt.Sprintf("清单超过大小上限 (%d bytes)，已降级为普通目录", MaxManifestBytes)}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, []string{"读取清单失败，已降级为普通目录"}
	}
	return parseManifestBytes(data, relDir)
}

func parseManifestBytes(data []byte, relDir string) (*ParsedManifest, []string) {
	var raw RawManifest
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, []string{"清单 JSON 解析失败，已降级为普通目录"}
	}
	if raw.SchemaVersion != 1 {
		return nil, []string{fmt.Sprintf("不支持的清单主版本 %d，已降级为普通目录", raw.SchemaVersion)}
	}
	if strings.TrimSpace(raw.Platform) == "" || strings.TrimSpace(raw.PostID) == "" || strings.TrimSpace(raw.Author.ID) == "" {
		return nil, []string{"清单缺少必需标识字段 (platform/postId/author.id)"}
	}
	if len(raw.Assets) > MaxManifestAssets {
		return nil, []string{fmt.Sprintf("清单附件超过上限 (%d)，已降级为普通目录", MaxManifestAssets)}
	}

	var warnings []string
	seenFiles := make(map[string]struct{}, len(raw.Assets))
	validAssets := make([]RawManifestAsset, 0, len(raw.Assets))
	pairStill := make(map[string][]string)
	pairMotion := make(map[string][]string)

	for _, a := range raw.Assets {
		if err := ValidateSingleFilename(a.File); err != nil {
			warnings = append(warnings, fmt.Sprintf("跳过非法文件名引用: %s", a.File))
			continue
		}
		key := strings.ToLower(a.File)
		if _, dup := seenFiles[key]; dup {
			warnings = append(warnings, fmt.Sprintf("清单存在重复文件引用: %s", a.File))
			continue
		}
		seenFiles[key] = struct{}{}

		kind := strings.ToLower(strings.TrimSpace(a.Kind))
		if kind != KindImage && kind != KindGIF && kind != KindVideo {
			warnings = append(warnings, fmt.Sprintf("未知附件类型 %q (%s)", a.Kind, a.File))
			continue
		}
		if a.AssetID == "" || a.Version < 1 || a.Order < 0 || a.Bytes < 0 {
			warnings = append(warnings, "附件标识或版本无效: "+a.File)
			continue
		}
		a.Kind = kind
		a.Role = strings.ToLower(strings.TrimSpace(a.Role))
		if (a.Role == "still" && kind != KindImage) || (a.Role == "motion" && kind != KindVideo) {
			warnings = append(warnings, "配对类型不符: "+a.File)
			a.PairID = ""
			a.Role = ""
		}

		if (a.PairID == "") != (a.Role == "") {
			warnings = append(warnings, fmt.Sprintf("配对字段不完整，已按普通附件展示: %s", a.File))
			a.PairID = ""
			a.Role = ""
		} else if a.PairID != "" {
			role := strings.ToLower(strings.TrimSpace(a.Role))
			switch role {
			case "still":
				pairStill[a.PairID] = append(pairStill[a.PairID], a.File)
			case "motion":
				pairMotion[a.PairID] = append(pairMotion[a.PairID], a.File)
			default:
				warnings = append(warnings, fmt.Sprintf("未知配对角色 %q (%s)", a.Role, a.File))
				a.PairID = ""
				a.Role = ""
			}
			if a.PairID != "" {
				a.Role = role
			}
		}
		validAssets = append(validAssets, a)
	}

	pairs := make(map[string]MediaPair)
	for pid, stills := range pairStill {
		motions := pairMotion[pid]
		if len(stills) == 1 && len(motions) == 1 {
			pairs[pid] = MediaPair{
				PairID:     pid,
				StillFile:  stills[0],
				MotionFile: motions[0],
			}
		} else {
			warnings = append(warnings, fmt.Sprintf("配对 %s 不满足一静一动，已分开展示", pid))
		}
	}

	for pid := range pairMotion {
		if len(pairStill[pid]) == 0 {
			warnings = append(warnings, fmt.Sprintf("配对 %s 缺少静图", pid))
		}
	}
	sort.Strings(warnings)
	state := strings.ToLower(strings.TrimSpace(raw.State))
	if state != "complete" && state != "partial" {
		state = "partial"
	}

	post := PostSummary{
		Platform:   strings.TrimSpace(raw.Platform),
		PostID:     strings.TrimSpace(raw.PostID),
		RelDir:     relDir,
		Revision:   raw.Revision,
		AuthorID:   strings.TrimSpace(raw.Author.ID),
		AuthorName: strings.TrimSpace(raw.Author.Name),
		State:      state,
		Warnings:   warnings,
	}
	if raw.Title != nil {
		post.Title = *raw.Title
	}
	if raw.Text != nil {
		post.Text = *raw.Text
	}
	if raw.PublishedAt != nil {
		post.PublishedAt = strings.TrimSpace(*raw.PublishedAt)
	}
	if raw.URL != nil {
		post.URL = strings.TrimSpace(*raw.URL)
	}

	return &ParsedManifest{
		Post:   post,
		Assets: validAssets,
		Pairs:  pairs,
	}, warnings
}
