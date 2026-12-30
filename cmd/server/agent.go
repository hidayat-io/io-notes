package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	agentMaxScanNotes      = 2000
	agentMaxMCPUploadBytes = 4 << 20 // 4 MiB raw payload over JSON-RPC MCP
	agentDefaultReadBytes  = 256 << 10
	agentMaxReadBytes      = 4 << 20
	agentMaxNoteBytes      = 1_000_000
)

var attachRefRe = regexp.MustCompile(`attach:([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})`)

type agentErr struct {
	status  int
	code    string
	msg     string
	details map[string]any
}

func (e *agentErr) Error() string { return e.msg }

func newAgentErr(status int, code, msg string, details ...map[string]any) *agentErr {
	ae := &agentErr{status: status, code: code, msg: msg}
	if len(details) > 0 {
		ae.details = details[0]
	}
	return ae
}

func writeAgentErr(w http.ResponseWriter, err error) {
	var ae *agentErr
	if errors.As(err, &ae) {
		recordError(w, ae.code)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(ae.status)
		errObj := map[string]any{"code": ae.code, "message": ae.msg}
		for k, v := range ae.details {
			errObj[k] = v
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"error": errObj, "server_time": time.Now().UnixMilli()})
		return
	}
	jsonError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "terjadi kesalahan internal")
}

/* ----------------------------------------------------------- helper utils */

func extractAttachmentIDs(content string) []string {
	matches := attachRefRe.FindAllStringSubmatch(content, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

func previewText(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes]) + "…"
}

func (a *application) agentTargetFolder(p agentPrincipal, requested string) (string, error) {
	req := strings.TrimSpace(requested)
	if p.ScopeMode == "folder" {
		if req != "" && req != p.FolderID {
			return "", newAgentErr(http.StatusForbidden, "FOLDER_OUT_OF_SCOPE", "API key ini dikunci ke folder sandbox tertentu")
		}
		return p.FolderID, nil
	}
	return req, nil
}

func (a *application) verifyFolderOwned(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, userID, folderID string) (string, error) {
	if folderID == "" {
		return "", nil
	}
	var name string
	err := q.QueryRowContext(ctx, "SELECT name FROM folders WHERE user_id=? AND id=?", userID, folderID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", newAgentErr(http.StatusNotFound, "NOT_FOUND", "folder tidak ditemukan")
	}
	if err != nil {
		return "", newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
	}
	return name, nil
}

func (a *application) checkIdempotency(ctx context.Context, tx *sql.Tx, p agentPrincipal, method, idemKey string) ([]byte, bool, error) {
	idemKey = strings.TrimSpace(idemKey)
	if idemKey == "" {
		return nil, false, nil
	}
	if len(idemKey) > 128 {
		return nil, false, newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", "idempotency_key maksimal 128 karakter")
	}
	var storedMethod, rawJSON string
	err := tx.QueryRowContext(ctx, "SELECT method, response_json FROM agent_idempotency WHERE user_id=? AND key_id=? AND idem_key=?", p.User.ID, p.KeyID, idemKey).Scan(&storedMethod, &rawJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal memeriksa idempotency key")
	}
	if storedMethod != method {
		return nil, false, newAgentErr(http.StatusConflict, "IDEMPOTENCY_CONFLICT", "idempotency_key sudah dipakai untuk operasi lain")
	}
	return []byte(rawJSON), true, nil
}

func (a *application) saveIdempotency(ctx context.Context, tx *sql.Tx, p agentPrincipal, method, targetID, idemKey string, resp any, now int64) error {
	idemKey = strings.TrimSpace(idemKey)
	if idemKey == "" {
		return nil
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	// Best-effort cleanup of expired idempotency entries.
	_, _ = tx.ExecContext(ctx, "DELETE FROM agent_idempotency WHERE created_at < ?", now-int64(idempotencyTTL/time.Millisecond))
	_, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO agent_idempotency(user_id,key_id,idem_key,method,target_id,response_json,created_at) VALUES(?,?,?,?,?,?,?)",
		p.User.ID, p.KeyID, idemKey, method, targetID, string(raw), now)
	return err
}

func (a *application) bumpRevision(ctx context.Context, tx *sql.Tx, userID string) (int64, error) {
	if _, err := tx.ExecContext(ctx, "UPDATE user_sync_state SET last_revision=last_revision+1 WHERE user_id=?", userID); err != nil {
		return 0, err
	}
	var rev int64
	if err := tx.QueryRowContext(ctx, "SELECT last_revision FROM user_sync_state WHERE user_id=?", userID).Scan(&rev); err != nil {
		return 0, err
	}
	return rev, nil
}

func monotonicUpdatedAt(serverNow int64, current note, found bool) int64 {
	if found && serverNow <= current.UpdatedAt {
		return current.UpdatedAt + 1
	}
	return serverNow
}

type noteQueryRunner interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// resolveAgentNote finds an active, unlocked note within the principal's sandbox
// either by UUID or by exact/case-insensitive title.
func (a *application) resolveAgentNote(ctx context.Context, q noteQueryRunner, p agentPrincipal, id, title, folderID string) (note, error) {
	id = strings.TrimSpace(id)
	title = strings.TrimSpace(title)
	if id == "" && title == "" {
		return note{}, newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", "isi id atau title note")
	}
	if id != "" {
		n, found, err := a.getNote(ctx, q, p.User.ID, id)
		if err != nil {
			return note{}, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal membaca note")
		}
		if !found || n.DeletedAt != nil || n.IsLocked {
			return note{}, newAgentErr(http.StatusNotFound, "NOT_FOUND", "note tidak ditemukan")
		}
		if p.ScopeMode == "folder" && n.FolderID != p.FolderID {
			return note{}, newAgentErr(http.StatusNotFound, "NOT_FOUND", "note tidak ditemukan")
		}
		return n, nil
	}

	targetFolder, err := a.agentTargetFolder(p, folderID)
	if err != nil {
		return note{}, err
	}
	candidates, err := a.scanAgentNotes(ctx, q, p, targetFolder, 0, false)
	if err != nil {
		return note{}, err
	}
	var exact, ci []note
	for _, n := range candidates {
		t := strings.TrimSpace(n.Title)
		if t == title {
			exact = append(exact, n)
		} else if strings.EqualFold(t, title) {
			ci = append(ci, n)
		}
	}
	matches := exact
	if len(matches) == 0 {
		matches = ci
	}
	if len(matches) == 0 {
		return note{}, newAgentErr(http.StatusNotFound, "NOT_FOUND", "note dengan judul tersebut tidak ditemukan")
	}
	if len(matches) > 1 {
		brief := make([]map[string]any, 0, len(matches))
		for _, m := range matches {
			brief = append(brief, map[string]any{
				"id":         m.ID,
				"title":      m.Title,
				"folder_id":  m.FolderID,
				"revision":   m.Revision,
				"updated_at": m.UpdatedAt,
			})
		}
		return note{}, newAgentErr(http.StatusConflict, "AMBIGUOUS_TITLE", "ditemukan lebih dari satu note dengan judul yang sama; gunakan id", map[string]any{"matches": brief})
	}
	return matches[0], nil
}

func (a *application) scanAgentNotes(ctx context.Context, q noteQueryRunner, p agentPrincipal, folderFilter string, sinceRev int64, includeDeleted bool) ([]note, error) {
	var sb strings.Builder
	args := make([]any, 0, 5)
	sb.WriteString("SELECT id,title,content,folder_id,created_at,updated_at,deleted_at,mutation_id,revision,server_updated_at,password_hash,is_pinned,format FROM notes WHERE user_id=? AND password_hash=''")
	args = append(args, p.User.ID)
	if !includeDeleted {
		sb.WriteString(" AND deleted_at IS NULL")
	}
	if p.ScopeMode == "folder" {
		sb.WriteString(" AND folder_id=?")
		args = append(args, p.FolderID)
	} else if folderFilter != "" {
		sb.WriteString(" AND folder_id=?")
		args = append(args, folderFilter)
	}
	if sinceRev > 0 {
		sb.WriteString(" AND revision>?")
		args = append(args, sinceRev)
		sb.WriteString(" ORDER BY revision ASC LIMIT ?")
	} else {
		sb.WriteString(" ORDER BY is_pinned DESC, updated_at DESC LIMIT ?")
	}
	args = append(args, agentMaxScanNotes)

	rows, err := q.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
	}
	defer rows.Close()

	out := make([]note, 0, 64)
	for rows.Next() {
		n, err := scanNote(rows)
		if err == nil {
			err = a.noteCipher.transform(true, "notes", p.User.ID, n.ID, &n.Title, &n.Content)
		}
		if err != nil {
			return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal membaca notes")
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal membaca notes")
	}
	return out, nil
}

func (a *application) collectFolderReferencedAttachments(ctx context.Context, q noteQueryRunner, p agentPrincipal) (map[string]bool, error) {
	if p.ScopeMode != "folder" {
		return nil, nil
	}
	notes, err := a.scanAgentNotes(ctx, q, p, p.FolderID, 0, false)
	if err != nil {
		return nil, err
	}
	refs := map[string]bool{}
	for _, n := range notes {
		for _, id := range extractAttachmentIDs(n.Content) {
			refs[id] = true
		}
	}
	return refs, nil
}

/* ----------------------------------------------------- core service ops */

func (a *application) agentWorkspaceInfo(ctx context.Context, p agentPrincipal) (map[string]any, error) {
	folders := make([]folder, 0)
	if p.ScopeMode == "folder" {
		var f folder
		err := a.db.QueryRowContext(ctx, "SELECT id,name,created_at,updated_at FROM folders WHERE user_id=? AND id=?", p.User.ID, p.FolderID).Scan(&f.ID, &f.Name, &f.CreatedAt, &f.UpdatedAt)
		if err != nil {
			return nil, newAgentErr(http.StatusForbidden, "FOLDER_SANDBOX_DELETED", "folder sandbox tidak tersedia")
		}
		folders = append(folders, f)
	} else {
		rows, err := a.db.QueryContext(ctx, "SELECT id,name,created_at,updated_at FROM folders WHERE user_id=? ORDER BY name COLLATE NOCASE", p.User.ID)
		if err != nil {
			return nil, newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
		}
		defer rows.Close()
		for rows.Next() {
			var f folder
			if err := rows.Scan(&f.ID, &f.Name, &f.CreatedAt, &f.UpdatedAt); err != nil {
				return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal membaca folder")
			}
			folders = append(folders, f)
		}
	}

	var latestRev int64
	_ = a.db.QueryRowContext(ctx, "SELECT last_revision FROM user_sync_state WHERE user_id=?", p.User.ID).Scan(&latestRev)

	var usedBytes int64
	_ = a.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(size_bytes),0) FROM attachments WHERE user_id=? AND deleted_at IS NULL", p.User.ID).Scan(&usedBytes)

	return map[string]any{
		"agent_name":          p.KeyName,
		"key_prefix":          p.Prefix,
		"scope_mode":          p.ScopeMode,
		"sandbox_folder_id":   p.FolderID,
		"scopes":              p.sortedScopes(),
		"folders":             folders,
		"latest_revision":     latestRev,
		"attachments_enabled": a.attachEnabled,
		"quota": map[string]int64{
			"used_bytes":     usedBytes,
			"quota_bytes":    a.cfg.AttachUserQuotaBytes,
			"max_file_bytes": a.cfg.AttachMaxBytes,
		},
		"server_time": time.Now().UnixMilli(),
	}, nil
}

func (a *application) agentCreateFolder(ctx context.Context, p agentPrincipal, rawName string) (map[string]any, error) {
	if p.ScopeMode == "folder" {
		return nil, newAgentErr(http.StatusForbidden, "FOLDER_SANDBOX_LOCKED", "API key ini dikunci ke satu folder sandbox dan tidak bisa membuat folder baru")
	}
	name := strings.TrimSpace(rawName)
	if name == "" || len([]rune(name)) > 80 {
		return nil, newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", "nama folder wajib diisi dan maksimal 80 karakter")
	}
	now := time.Now().UnixMilli()
	f := folder{ID: uuid(), Name: name, CreatedAt: now, UpdatedAt: now}
	if _, err := a.db.ExecContext(ctx, "INSERT INTO folders(user_id,id,name,created_at,updated_at) VALUES(?,?,?,?,?)", p.User.ID, f.ID, f.Name, f.CreatedAt, f.UpdatedAt); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal membuat folder")
	}
	return map[string]any{"folder": f, "server_time": now}, nil
}

type agentListNotesInput struct {
	FolderID       string
	Query          string
	SinceRevision  int64
	IncludeDeleted bool
	PinnedOnly     bool
	Limit          int
}

func (a *application) agentListNotes(ctx context.Context, p agentPrincipal, in agentListNotesInput) (map[string]any, error) {
	targetFolder, err := a.agentTargetFolder(p, in.FolderID)
	if err != nil {
		return nil, err
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	includeDeleted := in.IncludeDeleted && in.SinceRevision > 0
	all, err := a.scanAgentNotes(ctx, a.db, p, targetFolder, in.SinceRevision, includeDeleted)
	if err != nil {
		return nil, err
	}

	qLower := strings.ToLower(strings.TrimSpace(in.Query))
	items := make([]map[string]any, 0, min(len(all), limit))
	hasMore := false

	for _, n := range all {
		if in.PinnedOnly && !n.IsPinned {
			continue
		}
		if qLower != "" {
			if !strings.Contains(strings.ToLower(n.Title), qLower) && !strings.Contains(strings.ToLower(n.Content), qLower) {
				continue
			}
		}
		if len(items) >= limit {
			hasMore = true
			break
		}
		attIDs := extractAttachmentIDs(n.Content)
		entry := map[string]any{
			"id":               n.ID,
			"title":            n.Title,
			"preview":          previewText(n.Content, 240),
			"folder_id":        n.FolderID,
			"format":           n.Format,
			"is_pinned":        n.IsPinned,
			"revision":         n.Revision,
			"created_at":       n.CreatedAt,
			"updated_at":       n.UpdatedAt,
			"deleted":          n.DeletedAt != nil,
			"content_bytes":    len(n.Content),
			"attachment_count": len(attIDs),
		}
		if n.DeletedAt != nil {
			entry["deleted_at"] = *n.DeletedAt
		}
		items = append(items, entry)
	}

	var latestRev int64
	_ = a.db.QueryRowContext(ctx, "SELECT last_revision FROM user_sync_state WHERE user_id=?", p.User.ID).Scan(&latestRev)

	return map[string]any{
		"notes":           items,
		"count":           len(items),
		"has_more":        hasMore,
		"latest_revision": latestRev,
		"server_time":     time.Now().UnixMilli(),
	}, nil
}

type agentReadNoteInput struct {
	ID          string
	Title       string
	FolderID    string
	OffsetChars int
	MaxChars    int
}

func (a *application) agentReadNote(ctx context.Context, p agentPrincipal, in agentReadNoteInput) (map[string]any, error) {
	n, err := a.resolveAgentNote(ctx, a.db, p, in.ID, in.Title, in.FolderID)
	if err != nil {
		return nil, err
	}

	content := n.Content
	totalChars := utf8.RuneCountInString(content)
	truncated := false
	if in.OffsetChars > 0 || in.MaxChars > 0 {
		runes := []rune(content)
		start := min(max(in.OffsetChars, 0), len(runes))
		end := len(runes)
		if in.MaxChars > 0 && start+in.MaxChars < end {
			end = start + in.MaxChars
			truncated = true
		}
		content = string(runes[start:end])
	}

	// Collect metadata of attachments referenced in this note.
	attIDs := extractAttachmentIDs(n.Content)
	attachments := make([]map[string]any, 0, len(attIDs))
	if len(attIDs) > 0 {
		for _, attID := range attIDs {
			var at attachmentJSON
			var deletedAt sql.NullInt64
			var status string
			err := a.db.QueryRowContext(ctx,
				"SELECT id,filename,content_type,size_bytes,kind,status,created_at,deleted_at FROM attachments WHERE user_id=? AND id=?",
				p.User.ID, attID).Scan(&at.ID, &at.Filename, &at.ContentType, &at.SizeBytes, &at.Kind, &status, &at.CreatedAt, &deletedAt)
			if err == nil && !deletedAt.Valid && status == "active" {
				attachments = append(attachments, map[string]any{
					"id":           at.ID,
					"filename":     at.Filename,
					"content_type": at.ContentType,
					"size_bytes":   at.SizeBytes,
					"kind":         at.Kind,
					"created_at":   at.CreatedAt,
				})
			}
		}
	}

	// Recent audit actors for multi-agent awareness.
	recentEdits := make([]map[string]any, 0, 5)
	rows, err := a.db.QueryContext(ctx, "SELECT actor, created_at FROM note_audit WHERE user_id=? AND note_id=? ORDER BY created_at DESC LIMIT 5", p.User.ID, n.ID)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var actor string
			var createdAt int64
			if rows.Scan(&actor, &createdAt) == nil {
				recentEdits = append(recentEdits, map[string]any{"actor": actor, "created_at": createdAt})
			}
		}
	}

	return map[string]any{
		"note": map[string]any{
			"id":                n.ID,
			"title":             n.Title,
			"content":           content,
			"folder_id":         n.FolderID,
			"format":            n.Format,
			"is_pinned":         n.IsPinned,
			"revision":          n.Revision,
			"created_at":        n.CreatedAt,
			"updated_at":        n.UpdatedAt,
			"server_updated_at": n.ServerUpdatedAt,
			"total_chars":       totalChars,
			"truncated":         truncated,
		},
		"attachments":  attachments,
		"recent_edits": recentEdits,
		"server_time":  time.Now().UnixMilli(),
	}, nil
}

type agentCreateNoteInput struct {
	Title          string `json:"title"`
	Content        string `json:"content"`
	FolderID       string `json:"folder_id"`
	Format         string `json:"format"`
	IsPinned       bool   `json:"is_pinned"`
	IfTitleExists  string `json:"if_title_exists"` // "error" (default), "return_existing", "create_duplicate"
	IdempotencyKey string `json:"idempotency_key"`
}

func (a *application) agentCreateNote(ctx context.Context, p agentPrincipal, in agentCreateNoteInput) (map[string]any, error) {
	if len([]rune(in.Title)) > 500 {
		return nil, newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", "title maksimal 500 karakter")
	}
	if len(in.Content) > agentMaxNoteBytes {
		return nil, newAgentErr(http.StatusRequestEntityTooLarge, "NOTE_TOO_LARGE", "content melebihi batas 1 MB; pertimbangkan upload sebagai file attachment")
	}
	format := strings.TrimSpace(in.Format)
	if format == "" {
		format = "md"
	}
	if format != "md" && format != "text" {
		return nil, newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", "format harus md atau text")
	}
	onExists := strings.TrimSpace(in.IfTitleExists)
	if onExists == "" {
		onExists = "error"
	}
	if onExists != "error" && onExists != "return_existing" && onExists != "create_duplicate" {
		return nil, newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", "if_title_exists harus error, return_existing, atau create_duplicate")
	}

	targetFolder, err := a.agentTargetFolder(p, in.FolderID)
	if err != nil {
		return nil, err
	}

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
	}
	defer tx.Rollback()

	if cached, hit, err := a.checkIdempotency(ctx, tx, p, "create_note", in.IdempotencyKey); err != nil {
		return nil, err
	} else if hit {
		var out map[string]any
		_ = json.Unmarshal(cached, &out)
		return out, nil
	}

	if p.ScopeMode == "all" && targetFolder != "" {
		if _, err := a.verifyFolderOwned(ctx, tx, p.User.ID, targetFolder); err != nil {
			return nil, err
		}
	}

	trimmedTitle := strings.TrimSpace(in.Title)
	if trimmedTitle != "" && onExists != "create_duplicate" {
		existing, err := a.scanAgentNotes(ctx, tx, p, targetFolder, 0, false)
		if err != nil {
			return nil, err
		}
		for _, ex := range existing {
			if ex.FolderID == targetFolder && strings.EqualFold(strings.TrimSpace(ex.Title), trimmedTitle) {
				if onExists == "return_existing" {
					resp := map[string]any{"created": false, "note": agentNoteSummary(ex), "server_time": time.Now().UnixMilli()}
					_ = a.saveIdempotency(ctx, tx, p, "create_note", ex.ID, in.IdempotencyKey, resp, time.Now().UnixMilli())
					if err := tx.Commit(); err != nil {
						return nil, newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
					}
					return resp, nil
				}
				return nil, newAgentErr(http.StatusConflict, "TITLE_EXISTS", "note dengan judul tersebut sudah ada di folder ini; gunakan append_note/update_note atau if_title_exists='create_duplicate'", map[string]any{
					"existing_note_id":  ex.ID,
					"existing_revision": ex.Revision,
				})
			}
		}
	}

	rev, err := a.bumpRevision(ctx, tx, p.User.ID)
	if err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal membuat revision")
	}
	now := time.Now().UnixMilli()
	n := note{
		ID:              uuid(),
		Title:           in.Title,
		Content:         in.Content,
		FolderID:        targetFolder,
		CreatedAt:       now,
		UpdatedAt:       now,
		MutationID:      uuid(),
		Revision:        rev,
		ServerUpdatedAt: now,
		IsPinned:        in.IsPinned,
		Format:          format,
	}
	encTitle, encContent := n.Title, n.Content
	if err := a.noteCipher.transform(false, "notes", p.User.ID, n.ID, &encTitle, &encContent); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal mengenkripsi note")
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO notes(user_id,id,title,content,folder_id,created_at,updated_at,deleted_at,mutation_id,revision,server_updated_at,password_hash,is_pinned,format)
		VALUES(?,?,?,?,?,?,?,NULL,?,?,?,'',?,?)`,
		p.User.ID, n.ID, encTitle, encContent, n.FolderID, n.CreatedAt, n.UpdatedAt, n.MutationID, n.Revision, n.ServerUpdatedAt, n.IsPinned, n.Format); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal menyimpan note")
	}
	// Record initial audit trail with agent actor.
	if err := a.writeNoteAuditAs(ctx, tx, p.User.ID, n, now, p.actorName()); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal mencatat audit note")
	}

	resp := map[string]any{"created": true, "note": agentNoteSummary(n), "server_time": now}
	if err := a.saveIdempotency(ctx, tx, p, "create_note", n.ID, in.IdempotencyKey, resp, now); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal menyimpan idempotency")
	}
	if err := tx.Commit(); err != nil {
		return nil, newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
	}
	return resp, nil
}

type agentAppendNoteInput struct {
	ID              string `json:"id"`
	Title           string `json:"title"`
	FolderID        string `json:"folder_id"`
	Content         string `json:"content"`
	StampAuthor     *bool  `json:"stamp_author"`
	CreateIfMissing bool   `json:"create_if_missing"`
	Format          string `json:"format"`
	IdempotencyKey  string `json:"idempotency_key"`
}

func (a *application) agentAppendNote(ctx context.Context, p agentPrincipal, in agentAppendNoteInput) (map[string]any, error) {
	if strings.TrimSpace(in.Content) == "" {
		return nil, newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", "content untuk di-append wajib diisi")
	}
	stampAuthor := true
	if in.StampAuthor != nil {
		stampAuthor = *in.StampAuthor
	}
	format := strings.TrimSpace(in.Format)
	if format == "" {
		format = "md"
	}
	if format != "md" && format != "text" {
		return nil, newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", "format harus md atau text")
	}

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
	}
	defer tx.Rollback()

	if cached, hit, err := a.checkIdempotency(ctx, tx, p, "append_note", in.IdempotencyKey); err != nil {
		return nil, err
	} else if hit {
		var out map[string]any
		_ = json.Unmarshal(cached, &out)
		return out, nil
	}

	now := time.Now().UnixMilli()
	block := in.Content
	if stampAuthor {
		ts := time.UnixMilli(now).UTC().Format("2006-01-02 15:04 UTC")
		block = fmt.Sprintf("**[🤖 %s · %s]**\n%s", p.KeyName, ts, strings.TrimSpace(in.Content))
	}

	current, err := a.resolveAgentNote(ctx, tx, p, in.ID, in.Title, in.FolderID)
	created := false
	if err != nil {
		var ae *agentErr
		if errors.As(err, &ae) && ae.code == "NOT_FOUND" && in.CreateIfMissing && strings.TrimSpace(in.ID) == "" && strings.TrimSpace(in.Title) != "" {
			targetFolder, ferr := a.agentTargetFolder(p, in.FolderID)
			if ferr != nil {
				return nil, ferr
			}
			if p.ScopeMode == "all" && targetFolder != "" {
				if _, ferr := a.verifyFolderOwned(ctx, tx, p.User.ID, targetFolder); ferr != nil {
					return nil, ferr
				}
			}
			if len([]rune(in.Title)) > 500 {
				return nil, newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", "title maksimal 500 karakter")
			}
			if len(block) > agentMaxNoteBytes {
				return nil, newAgentErr(http.StatusRequestEntityTooLarge, "NOTE_TOO_LARGE", "content melebihi batas 1 MB")
			}
			rev, berr := a.bumpRevision(ctx, tx, p.User.ID)
			if berr != nil {
				return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal membuat revision")
			}
			current = note{
				ID:              uuid(),
				Title:           strings.TrimSpace(in.Title),
				Content:         block,
				FolderID:        targetFolder,
				CreatedAt:       now,
				UpdatedAt:       now,
				MutationID:      uuid(),
				Revision:        rev,
				ServerUpdatedAt: now,
				Format:          format,
			}
			encTitle, encContent := current.Title, current.Content
			if cerr := a.noteCipher.transform(false, "notes", p.User.ID, current.ID, &encTitle, &encContent); cerr != nil {
				return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal mengenkripsi note")
			}
			if _, ierr := tx.ExecContext(ctx, `
				INSERT INTO notes(user_id,id,title,content,folder_id,created_at,updated_at,deleted_at,mutation_id,revision,server_updated_at,password_hash,is_pinned,format)
				VALUES(?,?,?,?,?,?,?,NULL,?,?,?,'',0,?)`,
				p.User.ID, current.ID, encTitle, encContent, current.FolderID, current.CreatedAt, current.UpdatedAt, current.MutationID, current.Revision, current.ServerUpdatedAt, current.Format); ierr != nil {
				return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal membuat note")
			}
			if aerr := a.writeNoteAuditAs(ctx, tx, p.User.ID, current, now, p.actorName()); aerr != nil {
				return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal mencatat audit note")
			}
			created = true
		} else {
			return nil, err
		}
	}

	if !created {
		prev := current
		var nextContent string
		if strings.TrimSpace(current.Content) == "" {
			nextContent = block
		} else if stampAuthor {
			nextContent = strings.TrimRight(current.Content, "\n") + "\n\n---\n" + block
		} else {
			if strings.HasSuffix(current.Content, "\n") || strings.HasPrefix(block, "\n") {
				nextContent = current.Content + block
			} else {
				nextContent = current.Content + "\n" + block
			}
		}
		if len(nextContent) > agentMaxNoteBytes {
			return nil, newAgentErr(http.StatusRequestEntityTooLarge, "NOTE_TOO_LARGE", "hasil append melebihi batas 1 MB; buat note baru atau upload sebagai file attachment")
		}
		rev, berr := a.bumpRevision(ctx, tx, p.User.ID)
		if berr != nil {
			return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal membuat revision")
		}
		nextUpd := monotonicUpdatedAt(now, current, true)
		current.Content = nextContent
		current.UpdatedAt = nextUpd
		current.MutationID = uuid()
		current.Revision = rev
		current.ServerUpdatedAt = now

		if err := a.writeNoteAuditAs(ctx, tx, p.User.ID, prev, now, p.actorName()); err != nil {
			return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal mencatat audit note")
		}
		encTitle, encContent := current.Title, current.Content
		if err := a.noteCipher.transform(false, "notes", p.User.ID, current.ID, &encTitle, &encContent); err != nil {
			return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal mengenkripsi note")
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE notes SET content=?, updated_at=?, mutation_id=?, revision=?, server_updated_at=?
			WHERE user_id=? AND id=?`,
			encContent, current.UpdatedAt, current.MutationID, current.Revision, current.ServerUpdatedAt, p.User.ID, current.ID); err != nil {
			return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal memperbarui note")
		}
	}

	resp := map[string]any{"created": created, "note": agentNoteSummary(current), "server_time": now}
	if err := a.saveIdempotency(ctx, tx, p, "append_note", current.ID, in.IdempotencyKey, resp, now); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal menyimpan idempotency")
	}
	if err := tx.Commit(); err != nil {
		return nil, newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
	}
	return resp, nil
}

type agentPatchNoteInput struct {
	ID               string `json:"id"`
	Title            string `json:"title"`
	FolderID         string `json:"folder_id"`
	OldText          string `json:"old_text"`
	NewText          string `json:"new_text"`
	ReplaceAll       bool   `json:"replace_all"`
	ExpectedRevision int64  `json:"expected_revision"`
	IdempotencyKey   string `json:"idempotency_key"`
}

func (a *application) agentPatchNote(ctx context.Context, p agentPrincipal, in agentPatchNoteInput) (map[string]any, error) {
	if in.OldText == "" {
		return nil, newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", "old_text wajib diisi")
	}
	if in.ExpectedRevision <= 0 {
		return nil, newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", "expected_revision wajib diisi (> 0) untuk mencegah tabrakan edit")
	}

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
	}
	defer tx.Rollback()

	if cached, hit, err := a.checkIdempotency(ctx, tx, p, "patch_note", in.IdempotencyKey); err != nil {
		return nil, err
	} else if hit {
		var out map[string]any
		_ = json.Unmarshal(cached, &out)
		return out, nil
	}

	current, err := a.resolveAgentNote(ctx, tx, p, in.ID, in.Title, in.FolderID)
	if err != nil {
		return nil, err
	}
	if current.Revision != in.ExpectedRevision {
		return nil, newAgentErr(http.StatusConflict, "REVISION_CONFLICT", "note sudah berubah sejak terakhir dibaca; baca ulang lalu coba lagi", map[string]any{
			"current_revision": current.Revision,
			"updated_at":       current.UpdatedAt,
			"current_note":     agentNoteSummary(current),
		})
	}
	count := strings.Count(current.Content, in.OldText)
	if count == 0 {
		return nil, newAgentErr(http.StatusUnprocessableEntity, "PATCH_TARGET_NOT_FOUND", "old_text tidak ditemukan di dalam note")
	}
	if count > 1 && !in.ReplaceAll {
		return nil, newAgentErr(http.StatusUnprocessableEntity, "PATCH_TARGET_AMBIGUOUS", "old_text muncul lebih dari satu kali; berikan konteks lebih spesifik atau set replace_all=true", map[string]any{"occurrences": count})
	}

	var nextContent string
	if in.ReplaceAll {
		nextContent = strings.ReplaceAll(current.Content, in.OldText, in.NewText)
	} else {
		nextContent = strings.Replace(current.Content, in.OldText, in.NewText, 1)
	}
	if len(nextContent) > agentMaxNoteBytes {
		return nil, newAgentErr(http.StatusRequestEntityTooLarge, "NOTE_TOO_LARGE", "hasil patch melebihi batas 1 MB")
	}

	now := time.Now().UnixMilli()
	prev := current
	rev, err := a.bumpRevision(ctx, tx, p.User.ID)
	if err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal membuat revision")
	}
	current.Content = nextContent
	current.UpdatedAt = monotonicUpdatedAt(now, prev, true)
	current.MutationID = uuid()
	current.Revision = rev
	current.ServerUpdatedAt = now

	if err := a.writeNoteAuditAs(ctx, tx, p.User.ID, prev, now, p.actorName()); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal mencatat audit note")
	}
	encTitle, encContent := current.Title, current.Content
	if err := a.noteCipher.transform(false, "notes", p.User.ID, current.ID, &encTitle, &encContent); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal mengenkripsi note")
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE notes SET content=?, updated_at=?, mutation_id=?, revision=?, server_updated_at=?
		WHERE user_id=? AND id=?`,
		encContent, current.UpdatedAt, current.MutationID, current.Revision, current.ServerUpdatedAt, p.User.ID, current.ID); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal menyimpan patch note")
	}

	resp := map[string]any{"replacements": count, "note": agentNoteSummary(current), "server_time": now}
	if err := a.saveIdempotency(ctx, tx, p, "patch_note", current.ID, in.IdempotencyKey, resp, now); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal menyimpan idempotency")
	}
	if err := tx.Commit(); err != nil {
		return nil, newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
	}
	return resp, nil
}

type agentUpdateNoteInput struct {
	ID               string  `json:"id"`
	LookupTitle      string  `json:"lookup_title"`
	Title            *string `json:"title"`
	Content          *string `json:"content"`
	FolderID         *string `json:"folder_id"`
	IsPinned         *bool   `json:"is_pinned"`
	Format           *string `json:"format"`
	ExpectedRevision int64   `json:"expected_revision"`
	Force            bool    `json:"force"`
}

func (a *application) agentUpdateNote(ctx context.Context, p agentPrincipal, in agentUpdateNoteInput) (map[string]any, error) {
	if !in.Force && in.ExpectedRevision <= 0 {
		return nil, newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", "expected_revision wajib diisi (atau set force=true jika memang ingin menimpa)")
	}
	if in.Title != nil && len([]rune(*in.Title)) > 500 {
		return nil, newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", "title maksimal 500 karakter")
	}
	if in.Content != nil && len(*in.Content) > agentMaxNoteBytes {
		return nil, newAgentErr(http.StatusRequestEntityTooLarge, "NOTE_TOO_LARGE", "content melebihi batas 1 MB")
	}
	if in.Format != nil && *in.Format != "md" && *in.Format != "text" {
		return nil, newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", "format harus md atau text")
	}

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
	}
	defer tx.Rollback()

	current, err := a.resolveAgentNote(ctx, tx, p, in.ID, in.LookupTitle, "")
	if err != nil {
		return nil, err
	}
	if !in.Force && current.Revision != in.ExpectedRevision {
		return nil, newAgentErr(http.StatusConflict, "REVISION_CONFLICT", "note sudah berubah sejak terakhir dibaca; baca ulang lalu merge", map[string]any{
			"current_revision": current.Revision,
			"updated_at":       current.UpdatedAt,
			"current_note":     agentNoteSummary(current),
		})
	}

	prev := current
	if in.Title != nil {
		current.Title = *in.Title
	}
	if in.Content != nil {
		current.Content = *in.Content
	}
	if in.FolderID != nil {
		targetFolder, ferr := a.agentTargetFolder(p, *in.FolderID)
		if ferr != nil {
			return nil, ferr
		}
		if p.ScopeMode == "all" && targetFolder != "" {
			if _, ferr := a.verifyFolderOwned(ctx, tx, p.User.ID, targetFolder); ferr != nil {
				return nil, ferr
			}
		}
		current.FolderID = targetFolder
	}
	if in.IsPinned != nil {
		current.IsPinned = *in.IsPinned
	}
	if in.Format != nil {
		current.Format = *in.Format
	}

	now := time.Now().UnixMilli()
	rev, err := a.bumpRevision(ctx, tx, p.User.ID)
	if err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal membuat revision")
	}
	current.UpdatedAt = monotonicUpdatedAt(now, prev, true)
	current.MutationID = uuid()
	current.Revision = rev
	current.ServerUpdatedAt = now

	if err := a.writeNoteAuditAs(ctx, tx, p.User.ID, prev, now, p.actorName()); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal mencatat audit note")
	}
	encTitle, encContent := current.Title, current.Content
	if err := a.noteCipher.transform(false, "notes", p.User.ID, current.ID, &encTitle, &encContent); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal mengenkripsi note")
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE notes SET title=?, content=?, folder_id=?, is_pinned=?, format=?, updated_at=?, mutation_id=?, revision=?, server_updated_at=?
		WHERE user_id=? AND id=?`,
		encTitle, encContent, current.FolderID, current.IsPinned, current.Format, current.UpdatedAt, current.MutationID, current.Revision, current.ServerUpdatedAt, p.User.ID, current.ID); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal memperbarui note")
	}
	if err := tx.Commit(); err != nil {
		return nil, newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
	}
	return map[string]any{"note": agentNoteSummary(current), "server_time": now}, nil
}

func (a *application) agentDeleteNote(ctx context.Context, p agentPrincipal, id, title string, expectedRevision int64) (map[string]any, error) {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
	}
	defer tx.Rollback()

	current, err := a.resolveAgentNote(ctx, tx, p, id, title, "")
	if err != nil {
		return nil, err
	}
	if expectedRevision > 0 && current.Revision != expectedRevision {
		return nil, newAgentErr(http.StatusConflict, "REVISION_CONFLICT", "note sudah berubah sejak terakhir dibaca", map[string]any{
			"current_revision": current.Revision,
		})
	}

	now := time.Now().UnixMilli()
	prev := current
	rev, err := a.bumpRevision(ctx, tx, p.User.ID)
	if err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal membuat revision")
	}
	// Preserve SQLite CHECK(deleted_at IS NULL OR deleted_at = updated_at).
	nextUpd := monotonicUpdatedAt(now, prev, true)
	delAt := nextUpd
	current.UpdatedAt = nextUpd
	current.DeletedAt = &delAt
	current.MutationID = uuid()
	current.Revision = rev
	current.ServerUpdatedAt = now

	if err := a.writeNoteAuditAs(ctx, tx, p.User.ID, prev, now, p.actorName()); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal mencatat audit note")
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE notes SET deleted_at=?, updated_at=?, mutation_id=?, revision=?, server_updated_at=?
		WHERE user_id=? AND id=?`,
		delAt, nextUpd, current.MutationID, rev, now, p.User.ID, current.ID); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal memindahkan note ke Trash")
	}
	if err := tx.Commit(); err != nil {
		return nil, newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
	}
	return map[string]any{
		"ok":          true,
		"id":          current.ID,
		"trashed":     true,
		"revision":    rev,
		"deleted_at":  delAt,
		"server_time": now,
	}, nil
}

func agentNoteSummary(n note) map[string]any {
	return map[string]any{
		"id":                n.ID,
		"title":             n.Title,
		"folder_id":         n.FolderID,
		"format":            n.Format,
		"is_pinned":         n.IsPinned,
		"revision":          n.Revision,
		"created_at":        n.CreatedAt,
		"updated_at":        n.UpdatedAt,
		"server_updated_at": n.ServerUpdatedAt,
		"content_bytes":     len(n.Content),
	}
}

/* ----------------------------------------------------- file exchange ops */

func (a *application) agentListFiles(ctx context.Context, p agentPrincipal) (map[string]any, error) {
	if !a.attachEnabled || a.store == nil {
		return nil, newAgentErr(http.StatusServiceUnavailable, "ATTACHMENTS_NOT_CONFIGURED", "fitur lampiran tidak dikonfigurasi")
	}
	var allowedRefs map[string]bool
	if p.ScopeMode == "folder" {
		var err error
		allowedRefs, err = a.collectFolderReferencedAttachments(ctx, a.db, p)
		if err != nil {
			return nil, err
		}
	}

	rows, err := a.db.QueryContext(ctx, `
		SELECT id, filename, content_type, size_bytes, kind, created_at, folder_id
		FROM attachments
		WHERE user_id=? AND deleted_at IS NULL AND status='active'
		ORDER BY created_at DESC LIMIT 500`, p.User.ID)
	if err != nil {
		return nil, newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
	}
	defer rows.Close()

	files := make([]map[string]any, 0)
	for rows.Next() {
		var id, filename, ct, kind, folderID string
		var size, createdAt int64
		if err := rows.Scan(&id, &filename, &ct, &size, &kind, &createdAt, &folderID); err != nil {
			return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal membaca daftar file")
		}
		if p.ScopeMode == "folder" && folderID != p.FolderID && !allowedRefs[id] {
			continue
		}
		files = append(files, map[string]any{
			"id":             id,
			"filename":       filename,
			"content_type":   ct,
			"size_bytes":     size,
			"kind":           kind,
			"folder_id":      folderID,
			"created_at":     createdAt,
			"embed_markdown": fmt.Sprintf("![%s](attach:%s)", filename, id),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal membaca daftar file")
	}

	var used int64
	_ = a.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(size_bytes),0) FROM attachments WHERE user_id=? AND deleted_at IS NULL", p.User.ID).Scan(&used)
	return map[string]any{
		"files":       files,
		"count":       len(files),
		"quota":       map[string]int64{"used_bytes": used, "quota_bytes": a.cfg.AttachUserQuotaBytes, "max_file_bytes": a.cfg.AttachMaxBytes},
		"server_time": time.Now().UnixMilli(),
	}, nil
}

func (a *application) agentCanAccessFile(ctx context.Context, q noteQueryRunner, p agentPrincipal, fileID string) (attachmentJSON, string, error) {
	var at attachmentJSON
	var folderID, status string
	var deletedAt sql.NullInt64
	err := q.QueryRowContext(ctx,
		"SELECT id,filename,content_type,size_bytes,kind,status,created_at,deleted_at,folder_id FROM attachments WHERE user_id=? AND id=?",
		p.User.ID, fileID).Scan(&at.ID, &at.Filename, &at.ContentType, &at.SizeBytes, &at.Kind, &status, &at.CreatedAt, &deletedAt, &folderID)
	if errors.Is(err, sql.ErrNoRows) || deletedAt.Valid || status != "active" {
		return attachmentJSON{}, "", newAgentErr(http.StatusNotFound, "NOT_FOUND", "file tidak ditemukan")
	}
	if err != nil {
		return attachmentJSON{}, "", newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal membaca file")
	}
	if p.ScopeMode == "folder" && folderID != p.FolderID {
		refs, err := a.collectFolderReferencedAttachments(ctx, q, p)
		if err != nil {
			return attachmentJSON{}, "", err
		}
		if !refs[at.ID] {
			return attachmentJSON{}, "", newAgentErr(http.StatusNotFound, "NOT_FOUND", "file tidak ditemukan")
		}
	}
	return at, folderID, nil
}

type agentUploadFileInput struct {
	Filename        string
	FolderID        string
	Body            io.Reader
	SizeBytes       int64
	AttachToNoteID  string
	AttachToTitle   string
	AttachComment   string
	IdempotencyKey  string
}

func (a *application) agentUploadFile(ctx context.Context, p agentPrincipal, in agentUploadFileInput) (map[string]any, error) {
	if !a.attachEnabled || a.store == nil {
		return nil, newAgentErr(http.StatusServiceUnavailable, "ATTACHMENTS_NOT_CONFIGURED", "fitur lampiran tidak dikonfigurasi")
	}
	name := sanitizeFilename(in.Filename)
	if name == "" {
		return nil, newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", "filename wajib diisi")
	}
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	canonicalMIME, ok := extCanonicalMIME[ext]
	if !ok {
		return nil, newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("ekstensi file .%s tidak didukung atau diblokir demi keamanan", ext))
	}
	rule, ok := attachAllowlist[canonicalMIME]
	if !ok {
		return nil, newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", "jenis file tidak didukung")
	}
	if in.SizeBytes <= 0 {
		return nil, newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", "file tidak boleh kosong")
	}
	if in.SizeBytes > a.cfg.AttachMaxBytes {
		return nil, newAgentErr(http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", fmt.Sprintf("ukuran file melebihi batas %d MB", a.cfg.AttachMaxBytes>>20))
	}
	targetFolder, err := a.agentTargetFolder(p, in.FolderID)
	if err != nil {
		return nil, err
	}
	if (in.AttachToNoteID != "" || in.AttachToTitle != "") && !p.hasScope(scopeNotesWrite) {
		return nil, newAgentErr(http.StatusForbidden, "INSUFFICIENT_SCOPE", "memasang lampiran ke note memerlukan izin notes:write")
	}

	_ = a.sweepAttachments(ctx)

	// Check idempotency before uploading bytes to R2.
	if strings.TrimSpace(in.IdempotencyKey) != "" {
		tx, err := a.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
		}
		cached, hit, ierr := a.checkIdempotency(ctx, tx, p, "upload_file", in.IdempotencyKey)
		_ = tx.Rollback()
		if ierr != nil {
			return nil, ierr
		}
		if hit {
			var out map[string]any
			_ = json.Unmarshal(cached, &out)
			return out, nil
		}
	}

	// Verify quota before pushing object bytes to store.
	var globalUsed, userUsed int64
	if err := a.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(size_bytes),0) FROM attachments WHERE deleted_at IS NULL").Scan(&globalUsed); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal memeriksa kuota")
	}
	if globalUsed+in.SizeBytes > a.cfg.AttachGlobalCapBytes {
		return nil, newAgentErr(http.StatusServiceUnavailable, "STORAGE_FULL", "penyimpanan bersama penuh")
	}
	if err := a.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(size_bytes),0) FROM attachments WHERE user_id=? AND deleted_at IS NULL", p.User.ID).Scan(&userUsed); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal memeriksa kuota")
	}
	if userUsed+in.SizeBytes > a.cfg.AttachUserQuotaBytes {
		return nil, newAgentErr(http.StatusRequestEntityTooLarge, "QUOTA_EXCEEDED", "kuota lampiran akun penuh", map[string]any{
			"used_bytes":  userUsed,
			"quota_bytes": a.cfg.AttachUserQuotaBytes,
		})
	}

	attID := uuid()
	objKey := p.User.ID + "/" + attID
	if err := a.store.Put(ctx, objKey, canonicalMIME, in.Body, in.SizeBytes); err != nil {
		a.logger.Error("agent_upload_put_failed", "user", p.User.ID, "error", err)
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal mengunggah file ke object storage")
	}

	now := time.Now().UnixMilli()
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		_ = a.store.Delete(ctx, objKey)
		return nil, newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
	}
	defer tx.Rollback()

	if p.ScopeMode == "all" && targetFolder != "" {
		if _, err := a.verifyFolderOwned(ctx, tx, p.User.ID, targetFolder); err != nil {
			_ = a.store.Delete(ctx, objKey)
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO attachments(user_id,id,filename,content_type,size_bytes,kind,status,created_at,confirmed_at,folder_id,api_key_id)
		VALUES(?,?,?,?,?,?,'active',?,?,?,?)`,
		p.User.ID, attID, name, canonicalMIME, in.SizeBytes, rule.kind, now, now, targetFolder, p.KeyID); err != nil {
		_ = a.store.Delete(ctx, objKey)
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal mencatat metadata file")
	}

	embed := fmt.Sprintf("![%s](attach:%s)", name, attID)
	resp := map[string]any{
		"file": map[string]any{
			"id":           attID,
			"filename":     name,
			"content_type": canonicalMIME,
			"size_bytes":   in.SizeBytes,
			"kind":         rule.kind,
			"folder_id":    targetFolder,
			"created_at":   now,
		},
		"embed_markdown": embed,
		"server_time":    now,
	}

	if err := a.saveIdempotency(ctx, tx, p, "upload_file", attID, in.IdempotencyKey, resp, now); err != nil {
		_ = a.store.Delete(ctx, objKey)
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal menyimpan idempotency")
	}
	if err := tx.Commit(); err != nil {
		_ = a.store.Delete(ctx, objKey)
		return nil, newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
	}

	if in.AttachToNoteID != "" || in.AttachToTitle != "" {
		content := embed
		if strings.TrimSpace(in.AttachComment) != "" {
			content = strings.TrimSpace(in.AttachComment) + "\n\n" + embed
		}
		stamp := true
		attached, aerr := a.agentAppendNote(ctx, p, agentAppendNoteInput{
			ID:          in.AttachToNoteID,
			Title:       in.AttachToTitle,
			FolderID:    targetFolder,
			Content:     content,
			StampAuthor: &stamp,
		})
		if aerr != nil {
			resp["attach_warning"] = aerr.Error()
		} else {
			resp["attached_note"] = attached["note"]
		}
	}
	return resp, nil
}

type agentReadFileResult struct {
	Meta        attachmentJSON
	FolderID    string
	IsText      bool
	Text        string
	RawBytes    []byte
	OffsetBytes int64
	TotalBytes  int64
	Truncated   bool
}

func (a *application) agentReadFile(ctx context.Context, p agentPrincipal, fileID string, offsetBytes, maxBytes int64) (*agentReadFileResult, error) {
	if !a.attachEnabled || a.store == nil {
		return nil, newAgentErr(http.StatusServiceUnavailable, "ATTACHMENTS_NOT_CONFIGURED", "fitur lampiran tidak dikonfigurasi")
	}
	at, folderID, err := a.agentCanAccessFile(ctx, a.db, p, strings.TrimSpace(fileID))
	if err != nil {
		return nil, err
	}
	if offsetBytes < 0 {
		offsetBytes = 0
	}
	if maxBytes <= 0 {
		maxBytes = agentDefaultReadBytes
	}
	if maxBytes > agentMaxReadBytes {
		maxBytes = agentMaxReadBytes
	}

	rc, err := a.store.Get(ctx, p.User.ID+"/"+at.ID)
	if err != nil {
		return nil, newAgentErr(http.StatusNotFound, "NOT_FOUND", "file tidak ditemukan di storage")
	}
	defer rc.Close()

	if offsetBytes > 0 {
		if _, err := io.CopyN(io.Discard, rc, offsetBytes); err != nil && !errors.Is(err, io.EOF) {
			return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal membaca offset file")
		}
	}
	data, err := io.ReadAll(io.LimitReader(rc, maxBytes+1))
	if err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal membaca isi file")
	}
	truncated := false
	if int64(len(data)) > maxBytes {
		data = data[:maxBytes]
		truncated = true
	} else if offsetBytes+int64(len(data)) < at.SizeBytes {
		truncated = true
	}

	res := &agentReadFileResult{
		Meta:        at,
		FolderID:    folderID,
		IsText:      isTextLikeContentType(at.ContentType),
		RawBytes:    data,
		OffsetBytes: offsetBytes,
		TotalBytes:  at.SizeBytes,
		Truncated:   truncated,
	}
	if res.IsText {
		res.Text = string(data)
	}
	return res, nil
}

func (a *application) agentDeleteFile(ctx context.Context, p agentPrincipal, fileID string) (map[string]any, error) {
	if !a.attachEnabled || a.store == nil {
		return nil, newAgentErr(http.StatusServiceUnavailable, "ATTACHMENTS_NOT_CONFIGURED", "fitur lampiran tidak dikonfigurasi")
	}
	fileID = strings.TrimSpace(fileID)
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
	}
	defer tx.Rollback()

	at, _, err := a.agentCanAccessFile(ctx, tx, p, fileID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, "UPDATE attachments SET deleted_at=? WHERE user_id=? AND id=? AND deleted_at IS NULL", now, p.User.ID, at.ID); err != nil {
		return nil, newAgentErr(http.StatusInternalServerError, "INTERNAL_ERROR", "gagal menghapus file")
	}
	if err := tx.Commit(); err != nil {
		return nil, newAgentErr(http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia")
	}
	return map[string]any{"ok": true, "id": at.ID, "deleted_at": now, "server_time": now}, nil
}

/* ----------------------------------------------------- REST HTTP handlers */

func (a *application) handleAgentWorkspace(w http.ResponseWriter, r *http.Request) {
	p, _ := agentFromCtx(r.Context())
	out, err := a.agentWorkspaceInfo(r.Context(), p)
	if err != nil {
		writeAgentErr(w, err)
		return
	}
	jsonOK(w, out)
}

func (a *application) handleAgentCreateFolder(w http.ResponseWriter, r *http.Request) {
	p, _ := agentFromCtx(r.Context())
	var in struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &in, 4096); err != nil {
		jsonError(w, 400, "BAD_JSON", "request tidak valid")
		return
	}
	out, err := a.agentCreateFolder(r.Context(), p, in.Name)
	if err != nil {
		writeAgentErr(w, err)
		return
	}
	jsonOK(w, out)
}

func (a *application) handleAgentListNotes(w http.ResponseWriter, r *http.Request) {
	p, _ := agentFromCtx(r.Context())
	q := r.URL.Query()
	sinceRev, _ := strconv.ParseInt(q.Get("since_revision"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	in := agentListNotesInput{
		FolderID:       q.Get("folder_id"),
		Query:          q.Get("query"),
		SinceRevision:  sinceRev,
		IncludeDeleted: q.Get("include_deleted") == "1" || q.Get("include_deleted") == "true",
		PinnedOnly:     q.Get("pinned_only") == "1" || q.Get("pinned_only") == "true",
		Limit:          limit,
	}
	out, err := a.agentListNotes(r.Context(), p, in)
	if err != nil {
		writeAgentErr(w, err)
		return
	}
	jsonOK(w, out)
}

func (a *application) handleAgentReadNote(w http.ResponseWriter, r *http.Request) {
	p, _ := agentFromCtx(r.Context())
	q := r.URL.Query()
	offsetChars, _ := strconv.Atoi(q.Get("offset_chars"))
	maxChars, _ := strconv.Atoi(q.Get("max_chars"))
	out, err := a.agentReadNote(r.Context(), p, agentReadNoteInput{
		ID:          r.PathValue("id"),
		Title:       q.Get("title"),
		FolderID:    q.Get("folder_id"),
		OffsetChars: offsetChars,
		MaxChars:    maxChars,
	})
	if err != nil {
		writeAgentErr(w, err)
		return
	}
	jsonOK(w, out)
}

func (a *application) handleAgentCreateNote(w http.ResponseWriter, r *http.Request) {
	p, _ := agentFromCtx(r.Context())
	var in agentCreateNoteInput
	if err := decodeJSON(r, &in, agentMaxNoteBytes+65536); err != nil {
		jsonError(w, 400, "BAD_JSON", "request tidak valid")
		return
	}
	if in.IdempotencyKey == "" {
		in.IdempotencyKey = r.Header.Get("Idempotency-Key")
	}
	out, err := a.agentCreateNote(r.Context(), p, in)
	if err != nil {
		writeAgentErr(w, err)
		return
	}
	jsonOK(w, out)
}

func (a *application) handleAgentAppendNote(w http.ResponseWriter, r *http.Request) {
	p, _ := agentFromCtx(r.Context())
	var in agentAppendNoteInput
	if err := decodeJSON(r, &in, agentMaxNoteBytes+65536); err != nil {
		jsonError(w, 400, "BAD_JSON", "request tidak valid")
		return
	}
	if id := r.PathValue("id"); id != "" && in.ID == "" {
		in.ID = id
	}
	if in.IdempotencyKey == "" {
		in.IdempotencyKey = r.Header.Get("Idempotency-Key")
	}
	out, err := a.agentAppendNote(r.Context(), p, in)
	if err != nil {
		writeAgentErr(w, err)
		return
	}
	jsonOK(w, out)
}

func (a *application) handleAgentPatchNote(w http.ResponseWriter, r *http.Request) {
	p, _ := agentFromCtx(r.Context())
	var in agentPatchNoteInput
	if err := decodeJSON(r, &in, agentMaxNoteBytes+65536); err != nil {
		jsonError(w, 400, "BAD_JSON", "request tidak valid")
		return
	}
	if id := r.PathValue("id"); id != "" && in.ID == "" {
		in.ID = id
	}
	if in.IdempotencyKey == "" {
		in.IdempotencyKey = r.Header.Get("Idempotency-Key")
	}
	out, err := a.agentPatchNote(r.Context(), p, in)
	if err != nil {
		writeAgentErr(w, err)
		return
	}
	jsonOK(w, out)
}

func (a *application) handleAgentUpdateNote(w http.ResponseWriter, r *http.Request) {
	p, _ := agentFromCtx(r.Context())
	var in agentUpdateNoteInput
	if err := decodeJSON(r, &in, agentMaxNoteBytes+65536); err != nil {
		jsonError(w, 400, "BAD_JSON", "request tidak valid")
		return
	}
	if id := r.PathValue("id"); id != "" && in.ID == "" {
		in.ID = id
	}
	out, err := a.agentUpdateNote(r.Context(), p, in)
	if err != nil {
		writeAgentErr(w, err)
		return
	}
	jsonOK(w, out)
}

func (a *application) handleAgentDeleteNote(w http.ResponseWriter, r *http.Request) {
	p, _ := agentFromCtx(r.Context())
	q := r.URL.Query()
	expRev, _ := strconv.ParseInt(q.Get("expected_revision"), 10, 64)
	out, err := a.agentDeleteNote(r.Context(), p, r.PathValue("id"), q.Get("title"), expRev)
	if err != nil {
		writeAgentErr(w, err)
		return
	}
	jsonOK(w, out)
}

func (a *application) handleAgentListFiles(w http.ResponseWriter, r *http.Request) {
	p, _ := agentFromCtx(r.Context())
	out, err := a.agentListFiles(r.Context(), p)
	if err != nil {
		writeAgentErr(w, err)
		return
	}
	jsonOK(w, out)
}

func (a *application) handleAgentUploadFile(w http.ResponseWriter, r *http.Request) {
	p, _ := agentFromCtx(r.Context())
	ct := r.Header.Get("Content-Type")
	idemKey := r.Header.Get("Idempotency-Key")

	// Support JSON (text or base64), multipart/form-data, or raw binary body with X-Filename.
	if strings.HasPrefix(ct, "application/json") {
		var in struct {
			Filename       string `json:"filename"`
			Text           string `json:"text"`
			ContentBase64  string `json:"content_base64"`
			FolderID       string `json:"folder_id"`
			AttachToNoteID string `json:"attach_to_note_id"`
			AttachToTitle  string `json:"attach_to_title"`
			AttachComment  string `json:"attach_comment"`
			IdempotencyKey string `json:"idempotency_key"`
		}
		// Base64 expands 4/3x plus JSON framing.
		maxJSON := (a.cfg.AttachMaxBytes*4)/3 + 65536
		if err := decodeJSON(r, &in, maxJSON); err != nil {
			jsonError(w, 400, "BAD_JSON", "request upload JSON tidak valid")
			return
		}
		if in.IdempotencyKey != "" {
			idemKey = in.IdempotencyKey
		}
		var data []byte
		if in.ContentBase64 != "" {
			var err error
			data, err = base64.StdEncoding.DecodeString(in.ContentBase64)
			if err != nil {
				jsonError(w, 400, "VALIDATION_ERROR", "content_base64 tidak valid")
				return
			}
		} else {
			data = []byte(in.Text)
		}
		out, err := a.agentUploadFile(r.Context(), p, agentUploadFileInput{
			Filename:       in.Filename,
			FolderID:       in.FolderID,
			Body:           bytes.NewReader(data),
			SizeBytes:      int64(len(data)),
			AttachToNoteID: in.AttachToNoteID,
			AttachToTitle:  in.AttachToTitle,
			AttachComment:  in.AttachComment,
			IdempotencyKey: idemKey,
		})
		if err != nil {
			writeAgentErr(w, err)
			return
		}
		jsonOK(w, out)
		return
	}

	if strings.HasPrefix(ct, "multipart/form-data") {
		r.Body = http.MaxBytesReader(w, r.Body, a.cfg.AttachMaxBytes+256*1024)
		if err := r.ParseMultipartForm(2 << 20); err != nil {
			jsonError(w, 400, "VALIDATION_ERROR", "multipart upload tidak valid atau melebihi batas ukuran")
			return
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
		file, hdr, err := r.FormFile("file")
		if err != nil {
			jsonError(w, 400, "VALIDATION_ERROR", "field multipart 'file' wajib diisi")
			return
		}
		defer file.Close()
		filename := strings.TrimSpace(r.FormValue("filename"))
		if filename == "" {
			filename = hdr.Filename
		}
		// Spool to temp file if needed to know exact byte count safely without exhausting RAM.
		tmp, err := os.CreateTemp("", "litenotes-agent-up-*")
		if err != nil {
			jsonError(w, 500, "INTERNAL_ERROR", "gagal menyiapkan buffer upload")
			return
		}
		defer func() { _ = tmp.Close(); _ = os.Remove(tmp.Name()) }()
		n, err := io.Copy(tmp, io.LimitReader(file, a.cfg.AttachMaxBytes+1))
		if err != nil {
			jsonError(w, 400, "VALIDATION_ERROR", "gagal membaca file upload")
			return
		}
		if n > a.cfg.AttachMaxBytes {
			jsonError(w, 413, "PAYLOAD_TOO_LARGE", fmt.Sprintf("ukuran file melebihi batas %d MB", a.cfg.AttachMaxBytes>>20))
			return
		}
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			jsonError(w, 500, "INTERNAL_ERROR", "gagal membaca buffer upload")
			return
		}
		out, err := a.agentUploadFile(r.Context(), p, agentUploadFileInput{
			Filename:       filename,
			FolderID:       r.FormValue("folder_id"),
			Body:           tmp,
			SizeBytes:      n,
			AttachToNoteID: r.FormValue("attach_to_note_id"),
			AttachToTitle:  r.FormValue("attach_to_title"),
			AttachComment:  r.FormValue("attach_comment"),
			IdempotencyKey: idemKey,
		})
		if err != nil {
			writeAgentErr(w, err)
			return
		}
		jsonOK(w, out)
		return
	}

	// Raw binary upload with X-Filename header.
	filename := r.Header.Get("X-Filename")
	if strings.TrimSpace(filename) == "" {
		jsonError(w, 400, "VALIDATION_ERROR", "gunakan application/json, multipart/form-data, atau kirim header X-Filename untuk raw upload")
		return
	}
	tmp, err := os.CreateTemp("", "litenotes-agent-raw-*")
	if err != nil {
		jsonError(w, 500, "INTERNAL_ERROR", "gagal menyiapkan buffer upload")
		return
	}
	defer func() { _ = tmp.Close(); _ = os.Remove(tmp.Name()) }()
	n, err := io.Copy(tmp, io.LimitReader(r.Body, a.cfg.AttachMaxBytes+1))
	if err != nil {
		jsonError(w, 400, "VALIDATION_ERROR", "gagal membaca body upload")
		return
	}
	if n > a.cfg.AttachMaxBytes {
		jsonError(w, 413, "PAYLOAD_TOO_LARGE", fmt.Sprintf("ukuran file melebihi batas %d MB", a.cfg.AttachMaxBytes>>20))
		return
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		jsonError(w, 500, "INTERNAL_ERROR", "gagal membaca buffer upload")
		return
	}
	q := r.URL.Query()
	out, err := a.agentUploadFile(r.Context(), p, agentUploadFileInput{
		Filename:       filename,
		FolderID:       q.Get("folder_id"),
		Body:           tmp,
		SizeBytes:      n,
		AttachToNoteID: q.Get("attach_to_note_id"),
		AttachToTitle:  q.Get("attach_to_title"),
		AttachComment:  q.Get("attach_comment"),
		IdempotencyKey: idemKey,
	})
	if err != nil {
		writeAgentErr(w, err)
		return
	}
	jsonOK(w, out)
}

func (a *application) handleAgentReadFileMeta(w http.ResponseWriter, r *http.Request) {
	p, _ := agentFromCtx(r.Context())
	q := r.URL.Query()
	offsetBytes, _ := strconv.ParseInt(q.Get("offset_bytes"), 10, 64)
	maxBytes, _ := strconv.ParseInt(q.Get("max_bytes"), 10, 64)
	res, err := a.agentReadFile(r.Context(), p, r.PathValue("id"), offsetBytes, maxBytes)
	if err != nil {
		writeAgentErr(w, err)
		return
	}
	payload := map[string]any{
		"file": map[string]any{
			"id":             res.Meta.ID,
			"filename":       res.Meta.Filename,
			"content_type":   res.Meta.ContentType,
			"size_bytes":     res.Meta.SizeBytes,
			"kind":           res.Meta.Kind,
			"folder_id":      res.FolderID,
			"created_at":     res.Meta.CreatedAt,
			"embed_markdown": fmt.Sprintf("![%s](attach:%s)", res.Meta.Filename, res.Meta.ID),
		},
		"is_text":      res.IsText,
		"offset_bytes": res.OffsetBytes,
		"total_bytes":  res.TotalBytes,
		"truncated":    res.Truncated,
		"server_time":  time.Now().UnixMilli(),
	}
	if res.IsText {
		payload["text"] = res.Text
	} else {
		payload["content_base64"] = base64.StdEncoding.EncodeToString(res.RawBytes)
	}
	jsonOK(w, payload)
}

func (a *application) handleAgentDownloadFile(w http.ResponseWriter, r *http.Request) {
	p, _ := agentFromCtx(r.Context())
	if !a.attachEnabled || a.store == nil {
		jsonError(w, 503, "ATTACHMENTS_NOT_CONFIGURED", "fitur lampiran tidak dikonfigurasi")
		return
	}
	at, _, err := a.agentCanAccessFile(r.Context(), a.db, p, r.PathValue("id"))
	if err != nil {
		writeAgentErr(w, err)
		return
	}
	rc, err := a.store.Get(r.Context(), p.User.ID+"/"+at.ID)
	if err != nil {
		jsonError(w, 404, "NOT_FOUND", "file tidak ditemukan")
		return
	}
	defer rc.Close()
	if isTextLikeContentType(at.ContentType) {
		w.Header().Set("Content-Type", at.ContentType+"; charset=utf-8")
	} else {
		w.Header().Set("Content-Type", at.ContentType)
	}
	w.Header().Set("Content-Length", strconv.FormatInt(at.SizeBytes, 10))
	w.Header().Set("Content-Disposition", `attachment; filename="`+sanitizeHeaderFilename(at.Filename)+`"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.Copy(w, io.LimitReader(rc, at.SizeBytes))
}

func (a *application) handleAgentDeleteFile(w http.ResponseWriter, r *http.Request) {
	p, _ := agentFromCtx(r.Context())
	out, err := a.agentDeleteFile(r.Context(), p, r.PathValue("id"))
	if err != nil {
		writeAgentErr(w, err)
		return
	}
	jsonOK(w, out)
}

// Unused import guard for sort if future helpers need it; keep file clean.
var _ = sort.Strings
