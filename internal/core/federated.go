package core

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
)

type QueryRequest struct {
	QueryParams
	LibraryIDs []string `json:"libraryIds,omitempty"`
}
type pageState struct {
	At       int64
	Snapshot string
	Cursors  map[string]string
}

func sqliteFold(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 32
		}
		return r
	}, s)
}
func (s *Service) Query(ctx context.Context, r QueryRequest) (QueryResult, error) {
	result := QueryResult{Items: []Card{}, librarySnapshots: map[string]string{}}
	ids := slices.Clone(r.LibraryIDs)
	if r.CollectionID != "" {
		catalog, e := s.State.Catalog(ctx, "collection", "get", CatalogRequest{ID: r.CollectionID})
		if e != nil {
			return result, e
		}
		d := catalog.Items[0]
		if len(ids) == 0 {
			ids = slices.Clone(d.LibraryIDs)
		}
		if r.SortBy == "" {
			r.SortBy = d.SortBy
		}
		if r.Order == "" {
			r.Order = d.Order
		}
	}
	if len(ids) == 0 {
		libs, e := s.State.ListLibraries(ctx)
		if e != nil {
			return result, e
		}
		for _, lib := range libs {
			ids = append(ids, lib.ID)
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) == 0 {
		return result, missingEntry("没有已登记的媒体库")
	}
	if r.Limit <= 0 {
		r.Limit = 80
	}
	r.Limit = min(160, r.Limit)
	if r.SortBy == "" {
		r.SortBy = "time"
	}
	if r.Order == "" {
		r.Order = "desc"
	}
	if !slices.Contains([]string{"name", "size", "time"}, r.SortBy) || !slices.Contains([]string{"asc", "desc"}, r.Order) {
		return result, invalid("排序参数无效")
	}
	page := pageState{At: nowMS(), Cursors: map[string]string{}}
	if r.Cursor != "" {
		b, e := base64.RawURLEncoding.DecodeString(r.Cursor)
		if e != nil || json.Unmarshal(b, &page) != nil || page.Cursors == nil || page.At <= 0 || page.Snapshot == "" {
			return result, invalid("分页游标无效")
		}
	}
	r.Cursor = ""
	r.asOf = page.At
	raw, _ := json.Marshal(r)
	stamp := string(raw)
	keys := map[string]string{}
	more := false
	result.Failed = map[string]*Error{}
	var firstFailure error
	for _, id := range ids {
		lib, idx, e := s.OpenIndex(ctx, id, false)
		if e != nil {
			if len(ids) == 1 || ctx.Err() != nil || AsError(e).Code == ErrCodeNotRegistered {
				return result, e
			}
			if firstFailure == nil {
				firstFailure = e
			}
			result.Failed[id] = AsError(e)
			stamp += id + ":" + AsError(e).Code
			continue
		}
		if id != lib.ID {
			idx.Close()
			return result, invalid("libraryIds 请使用登记 ID")
		}
		online := lib.State == "online"
		if !online {
			result.Offline = append(result.Offline, id)
		}
		p := r.QueryParams
		p.Cursor = page.Cursors[id]
		p.online = &online
		res, e := idx.QueryCards(ctx, p)
		idx.Close()
		if e != nil {
			return result, e
		}
		if len(result.librarySnapshots) > 0 && result.MetadataRevision != res.MetadataRevision {
			return result, conflict("整理数据已变化")
		}
		result.MetadataRevision = res.MetadataRevision
		result.Revision = res.Revision
		keys[id] = res.filterKey
		result.librarySnapshots[id] = res.Snapshot
		stamp += id + res.Snapshot
		more = more || res.NextCursor != ""
		result.Items = append(result.Items, res.Items...)
	}
	if len(result.librarySnapshots) == 0 && firstFailure != nil {
		return result, firstFailure
	}
	result.Snapshot = stableID("snapshot_", stamp+strings.Join(result.Offline, ","))
	if page.Snapshot != "" && page.Snapshot != result.Snapshot {
		return result, conflict("查询范围或版本已变化")
	}
	page.Snapshot = result.Snapshot
	slices.SortFunc(result.Items, func(a, b Card) int {
		n := cmp.Compare(a.SortTime, b.SortTime)
		switch r.SortBy {
		case "name":
			n = cmp.Compare(sqliteFold(a.Title), sqliteFold(b.Title))
		case "size":
			n = cmp.Compare(a.Size, b.Size)
		}
		n = cmp.Or(n, cmp.Compare(a.ID, b.ID), cmp.Compare(a.LibraryID, b.LibraryID))
		if r.Order == "desc" {
			return -n
		}
		return n
	})
	if more || len(result.Items) > r.Limit {
		result.Items = result.Items[:min(len(result.Items), r.Limit)]
		for _, c := range result.Items {
			page.Cursors[c.LibraryID] = encodeCursor(r.SortBy, c, keys[c.LibraryID], page.At)
		}
		raw, _ = json.Marshal(page)
		result.NextCursor = base64.RawURLEncoding.EncodeToString(raw)
	}
	return result, nil
}
