package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// A share token is randomToken(): 32 random bytes as unpadded base64url, which is
// always 43 characters. Anything else cannot be a token this server issued, so it
// is refused before it reaches the database.
const shareTokenLen = 43

func isShareToken(s string) bool {
	if len(s) != shareTokenLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// The primary key starts with a digest for indexed lookup. Only the server
// can recover the link for the owner from the authenticated ciphertext.
func (c noteCipher) storeShare(userID, noteID, token string) (string, error) {
	if c.AEAD == nil {
		return token, nil
	}
	digest := shareDigest(token)
	sealed, unused := token, ""
	if err := c.transform(false, "note_shares", userID, noteID, &sealed, &unused); err != nil {
		return "", err
	}
	return digest + "." + sealed + "." + unused, nil
}

func (c noteCipher) openShare(userID, noteID, value string) (string, error) {
	if c.AEAD == nil {
		return value, nil
	}
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return "", errors.New("invalid stored share")
	}
	token, unused := parts[1], parts[2]
	if err := c.transform(true, "note_shares", userID, noteID, &token, &unused); err != nil {
		return "", err
	}
	if shareDigest(token) != parts[0] {
		return "", errors.New("invalid share digest")
	}
	return token, nil
}

func shareDigest(token string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

// getShare tells the owner whether the note has a link and whether it currently
// works (the same guard sharedRead applies: not in Trash, not locked).
func (a *application) getShare(w http.ResponseWriter, r *http.Request) {
	u := r.Context().Value(userKey{}).(user)
	n, found, err := a.getNote(r.Context(), a.db, u.ID, r.PathValue("id"))
	if err != nil {
		jsonError(w, 500, "INTERNAL_ERROR", "gagal membaca note")
		return
	}
	if !found {
		jsonError(w, 404, "NOT_FOUND", "note tidak ditemukan")
		return
	}
	var token string
	err = a.db.QueryRowContext(r.Context(), "SELECT token FROM note_shares WHERE user_id=? AND note_id=?", u.ID, n.ID).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		jsonOK(w, map[string]any{"shared": false})
		return
	}
	if err != nil {
		jsonError(w, 500, "INTERNAL_ERROR", "gagal membaca link share")
		return
	}
	token, err = a.noteCipher.openShare(u.ID, n.ID, token)
	if err != nil {
		jsonError(w, 500, "INTERNAL_ERROR", "gagal membaca link share")
		return
	}
	jsonOK(w, map[string]any{"shared": true, "token": token, "active": n.DeletedAt == nil && !n.IsLocked})
}

// putShare creates the note's link, or returns the existing one. With
// {"regenerate": true} the old token is dropped and a new one issued.
func (a *application) putShare(w http.ResponseWriter, r *http.Request) {
	u := r.Context().Value(userKey{}).(user)
	var in struct {
		Regenerate bool `json:"regenerate"`
	}
	// An empty body is a plain "create or fetch"; anything else must be well-formed.
	if err := decodeJSON(r, &in, 256); err != nil && !errors.Is(err, io.EOF) {
		jsonError(w, 400, "BAD_JSON", "request share tidak valid")
		return
	}
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		jsonError(w, 503, "DATABASE_UNAVAILABLE", "database tidak tersedia")
		return
	}
	defer tx.Rollback()
	n, found, err := a.getNote(r.Context(), tx, u.ID, r.PathValue("id"))
	if err != nil {
		jsonError(w, 500, "INTERNAL_ERROR", "gagal membaca note")
		return
	}
	if !found || n.DeletedAt != nil {
		jsonError(w, 404, "NOT_FOUND", "note tidak ditemukan")
		return
	}
	if n.IsLocked {
		jsonError(w, 409, "NOTE_LOCKED", "note yang dikunci tidak bisa dibagikan")
		return
	}
	if in.Regenerate {
		if _, err = tx.ExecContext(r.Context(), "DELETE FROM note_shares WHERE user_id=? AND note_id=?", u.ID, n.ID); err != nil {
			jsonError(w, 500, "INTERNAL_ERROR", "gagal mengganti link share")
			return
		}
	}
	// DO NOTHING keeps two simultaneous first-time requests down to one row; both
	// then read back the token that actually won.
	stored, err := a.noteCipher.storeShare(u.ID, n.ID, randomToken())
	if err != nil {
		jsonError(w, 500, "INTERNAL_ERROR", "gagal membuat link share")
		return
	}
	if _, err = tx.ExecContext(r.Context(), "INSERT INTO note_shares(token,user_id,note_id,created_at) VALUES(?,?,?,?) ON CONFLICT(user_id,note_id) DO NOTHING", stored, u.ID, n.ID, time.Now().UnixMilli()); err != nil {
		jsonError(w, 500, "INTERNAL_ERROR", "gagal membuat link share")
		return
	}
	var token string
	if err = tx.QueryRowContext(r.Context(), "SELECT token FROM note_shares WHERE user_id=? AND note_id=?", u.ID, n.ID).Scan(&token); err != nil {
		jsonError(w, 500, "INTERNAL_ERROR", "gagal membaca link share")
		return
	}
	token, err = a.noteCipher.openShare(u.ID, n.ID, token)
	if err != nil {
		jsonError(w, 500, "INTERNAL_ERROR", "gagal membaca link share")
		return
	}
	if err = tx.Commit(); err != nil {
		jsonError(w, 503, "DATABASE_UNAVAILABLE", "database tidak tersedia")
		return
	}
	jsonOK(w, map[string]any{"token": token})
}

// deleteShare is idempotent: turning off a link that does not exist is still ok.
func (a *application) deleteShare(w http.ResponseWriter, r *http.Request) {
	u := r.Context().Value(userKey{}).(user)
	if _, err := a.db.ExecContext(r.Context(), "DELETE FROM note_shares WHERE user_id=? AND note_id=?", u.ID, r.PathValue("id")); err != nil {
		jsonError(w, 500, "INTERNAL_ERROR", "gagal mematikan link share")
		return
	}
	jsonOK(w, map[string]any{"ok": true})
}

func shareUnavailable(w http.ResponseWriter) {
	jsonError(w, 404, "NOT_FOUND", "link tidak tersedia")
}

// sharedRead is the only endpoint a recipient without an account can reach. The
// share token must point at a note that exists, is not in Trash and is not locked.
// Every way of failing it answers the same 404, so the response never says which
// of those it was. The JOIN keeps the answer right even if a foreign key cascade
// did not run. Viewers may send their last updated_at to avoid downloading an
// unchanged note while the share page polls for edits.
func (a *application) sharedRead(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Robots-Tag", "noindex")
	var in struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(r, &in, 4096); err != nil {
		jsonError(w, 400, "BAD_JSON", "request tidak valid")
		return
	}
	if !isShareToken(in.Token) {
		shareUnavailable(w)
		return
	}
	knownUpdatedAt, _ := strconv.ParseInt(r.Header.Get("X-LiteNotes-Known-Updated-At"), 10, 64)
	low, high := in.Token, in.Token
	if a.noteCipher.AEAD != nil {
		digest := shareDigest(in.Token)
		low, high = digest+".", digest+"/"
	}
	var updatedAt int64
	err := a.db.QueryRowContext(r.Context(),
		`SELECT n.updated_at
		 FROM note_shares s JOIN notes n ON n.user_id=s.user_id AND n.id=s.note_id
		 WHERE s.token>=? AND s.token<=? AND n.deleted_at IS NULL AND n.password_hash=''`, low, high).Scan(&updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		shareUnavailable(w)
		return
	}
	if err != nil {
		jsonError(w, 500, "INTERNAL_ERROR", "gagal membaca note")
		return
	}
	if knownUpdatedAt > 0 && knownUpdatedAt == updatedAt {
		jsonOK(w, map[string]any{"unchanged": true, "updated_at": updatedAt})
		return
	}
	var title, content, format, userID, noteID string
	err = a.db.QueryRowContext(r.Context(),
		`SELECT n.title, n.content, n.format, n.updated_at, n.user_id, n.id
		 FROM note_shares s JOIN notes n ON n.user_id=s.user_id AND n.id=s.note_id
		 WHERE s.token>=? AND s.token<=? AND n.deleted_at IS NULL AND n.password_hash=''`, low, high).Scan(&title, &content, &format, &updatedAt, &userID, &noteID)
	if errors.Is(err, sql.ErrNoRows) {
		shareUnavailable(w)
		return
	}
	if err != nil {
		jsonError(w, 500, "INTERNAL_ERROR", "gagal membaca note")
		return
	}
	if err := a.noteCipher.transform(true, "notes", userID, noteID, &title, &content); err != nil {
		jsonError(w, 500, "INTERNAL_ERROR", "gagal membaca note")
		return
	}
	jsonOK(w, map[string]any{"title": title, "content": content, "format": format, "updated_at": updatedAt})
}
