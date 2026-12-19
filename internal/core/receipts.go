package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"strings"
)

// RecordReceipt inserts or updates a one-way external export receipt idempotently.
// Rejects reusing the same (target, requestId) for a different sourceKey.
func (s *StateStore) RecordReceipt(ctx context.Context, r ExportReceipt) (ExportReceipt, error) {
	if strings.TrimSpace(r.Target) == "" || strings.TrimSpace(r.SourceKey) == "" || strings.TrimSpace(r.RequestID) == "" {
		return ExportReceipt{}, NewError(ErrCodeInvalidArgument, ExitInvalidArgument, false, "check_params", "回执缺少 target/sourceKey/requestId", nil)
	}
	if r.State == "" {
		r.State = "planned"
	}

	var existingID, existingSource string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, source_key FROM export_receipts WHERE target = ? AND request_id = ?
	`, r.Target, r.RequestID).Scan(&existingID, &existingSource)
	if err == nil && existingSource != r.SourceKey {
		return ExportReceipt{}, NewError(ErrCodeRequestConflict, ExitInvalidArgument, false, "new_request_id", "相同 requestId 已绑定其他素材", nil)
	}
	if err != nil && err != sql.ErrNoRows {
		return ExportReceipt{}, NewError(ErrCodeInternal, ExitInternal, false, "retry", "核对导出回执失败", err)
	}

	sum := sha256.Sum256([]byte(r.Target + "\x00" + r.SourceKey))
	r.ID = "rcpt_" + hex.EncodeToString(sum[:8])
	now := nowISO()
	r.UpdatedAt = now
	if r.CreatedAt == "" {
		r.CreatedAt = now
	}

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO export_receipts(
			id, target, library_id, source_key, rel_path, content_hash,
			request_id, remote_id, remote_url, state, error, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(target, source_key) DO UPDATE SET
			content_hash = CASE WHEN excluded.content_hash != '' THEN excluded.content_hash ELSE export_receipts.content_hash END,
			remote_id    = CASE WHEN excluded.remote_id != '' THEN excluded.remote_id ELSE export_receipts.remote_id END,
			remote_url   = CASE WHEN excluded.remote_url != '' THEN excluded.remote_url ELSE export_receipts.remote_url END,
			state        = excluded.state,
			error        = excluded.error,
			updated_at   = excluded.updated_at
	`, r.ID, r.Target, r.LibraryID, r.SourceKey, r.RelPath, r.ContentHash,
		r.RequestID, r.RemoteID, r.RemoteURL, r.State, r.Error, r.CreatedAt, r.UpdatedAt)
	if err != nil {
		return ExportReceipt{}, NewError(ErrCodeInternal, ExitInternal, false, "retry", "写入导出回执失败", err)
	}
	return r, nil
}

// ListReceipts returns receipts filtered optionally by libraryID, relPath, or target.
func (s *StateStore) ListReceipts(ctx context.Context, libraryID, relPath, target string, limit int) ([]ExportReceipt, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var args []any
	where := "WHERE 1=1"
	if libraryID != "" {
		where += " AND library_id = ?"
		args = append(args, libraryID)
	}
	if relPath != "" {
		where += " AND rel_path = ?"
		args = append(args, relPath)
	}
	if target != "" {
		where += " AND target = ?"
		args = append(args, target)
	}
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, `
		SELECT id, target, library_id, source_key, rel_path, content_hash,
		       request_id, remote_id, remote_url, state, error, created_at, updated_at
		FROM export_receipts
		`+where+`
		ORDER BY updated_at DESC
		LIMIT ?
	`, args...)
	if err != nil {
		return nil, NewError(ErrCodeInternal, ExitInternal, false, "retry", "查询导出回执失败", err)
	}
	defer rows.Close()

	var out []ExportReceipt
	for rows.Next() {
		var r ExportReceipt
		if err := rows.Scan(
			&r.ID, &r.Target, &r.LibraryID, &r.SourceKey, &r.RelPath, &r.ContentHash,
			&r.RequestID, &r.RemoteID, &r.RemoteURL, &r.State, &r.Error, &r.CreatedAt, &r.UpdatedAt,
		); err != nil {
			return nil, NewError(ErrCodeInternal, ExitInternal, false, "retry", "解析导出回执失败", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
