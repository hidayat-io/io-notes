package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

type noteCipher struct{ cipher.AEAD }

func (c noteCipher) transform(decrypt bool, table, userID, id string, title, content *string) error {
	if c.AEAD == nil {
		return nil
	}
	for _, field := range []struct {
		name  string
		value *string
	}{{"title", title}, {"content", content}} {
		aad, _ := json.Marshal([]string{table, userID, id, field.name})
		if decrypt {
			raw, err := base64.RawStdEncoding.DecodeString(*field.value)
			if err != nil || len(raw) < c.NonceSize() {
				return errors.New("invalid encrypted note field")
			}
			plain, err := c.Open(nil, raw[:c.NonceSize()], raw[c.NonceSize():], aad)
			if err != nil {
				return err
			}
			*field.value = string(plain)
		} else {
			nonce := make([]byte, c.NonceSize())
			if _, err := rand.Read(nonce); err != nil {
				return err
			}
			*field.value = base64.RawStdEncoding.EncodeToString(c.Seal(nonce, nonce, []byte(*field.value), aad))
		}
	}
	return nil
}

// Move existing rows and record the key check in the same transaction.
func initNoteCipher(ctx context.Context, db *sql.DB, key string) (noteCipher, error) {
	var c noteCipher
	if key != "" {
		raw, err := base64.StdEncoding.DecodeString(key)
		if err != nil || len(raw) != 32 {
			return c, errors.New("NOTE_ENCRYPTION_KEY must encode 32 bytes in base64")
		}
		block, err := aes.NewCipher(raw)
		if err != nil {
			return c, err
		}
		c.AEAD, err = cipher.NewGCM(block)
		if err != nil {
			return c, err
		}
	}
	if _, err := db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS note_encryption (id INTEGER PRIMARY KEY CHECK(id=1), title TEXT NOT NULL, content TEXT NOT NULL)"); err != nil {
		return c, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return c, err
	}
	defer tx.Rollback()
	var title, content string
	err = tx.QueryRowContext(ctx, "SELECT title,content FROM note_encryption WHERE id=1").Scan(&title, &content)
	if err == nil {
		if c.AEAD == nil || c.transform(true, "key-check", "", "", &title, &content) != nil || title != "litenotes" || content != "v1" {
			return c, errors.New("missing or incorrect NOTE_ENCRYPTION_KEY")
		}
		return c, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return c, err
	}
	if c.AEAD == nil {
		return c, nil
	}
	for _, table := range []string{"notes", "note_audit"} {
		if err := encryptTable(ctx, tx, c, table); err != nil {
			return c, fmt.Errorf("encrypt %s: %w", table, err)
		}
	}
	if err := encryptShares(ctx, tx, c); err != nil {
		return c, err
	}
	title, content = "litenotes", "v1"
	if err := c.transform(false, "key-check", "", "", &title, &content); err != nil {
		return c, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO note_encryption VALUES(1,?,?)", title, content); err != nil {
		return c, err
	}
	return c, tx.Commit()
}

func encryptTable(ctx context.Context, tx *sql.Tx, c noteCipher, table string) error {
	idExpr := "id"
	if table == "note_audit" {
		idExpr = "CAST(id AS TEXT)"
	}
	for offset := 0; ; offset += 32 {
		rows, err := tx.QueryContext(ctx, "SELECT user_id,"+idExpr+",title,content FROM "+table+" ORDER BY user_id,id LIMIT 32 OFFSET "+strconv.Itoa(offset))
		if err != nil {
			return err
		}
		type row struct{ user, id, title, content string }
		var batch []row
		for rows.Next() {
			var r row
			if err = rows.Scan(&r.user, &r.id, &r.title, &r.content); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, r)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, r := range batch {
			if err = c.transform(false, table, r.user, r.id, &r.title, &r.content); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "UPDATE "+table+" SET title=?,content=? WHERE user_id=? AND id=?", r.title, r.content, r.user, r.id); err != nil {
				return err
			}
		}
		if len(batch) < 32 {
			return nil
		}
	}
}

func (a *application) writeNoteAudit(ctx context.Context, tx *sql.Tx, userID string, n note, now int64) error {
	return a.writeNoteAuditAs(ctx, tx, userID, n, now, "user")
}

func (a *application) writeNoteAuditAs(ctx context.Context, tx *sql.Tx, userID string, n note, now int64, actor string) error {
	if actor == "" {
		actor = "user"
	}
	title, content := n.Title, n.Content
	if a.noteCipher.AEAD != nil {
		title, content = "", ""
	}
	var id int64
	err := tx.QueryRowContext(ctx, "INSERT INTO note_audit(user_id,note_id,title,content,folder_id,deleted_at,mutation_id,created_at,actor) VALUES(?,?,?,?,?,?,?,?,?) RETURNING id", userID, n.ID, title, content, n.FolderID, n.DeletedAt, n.MutationID, now, actor).Scan(&id)
	if err != nil || a.noteCipher.AEAD == nil {
		return err
	}
	title, content = n.Title, n.Content
	if err := a.noteCipher.transform(false, "note_audit", userID, strconv.FormatInt(id, 10), &title, &content); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE note_audit SET title=?,content=? WHERE id=?", title, content, id)
	return err
}

func encryptShares(ctx context.Context, tx *sql.Tx, c noteCipher) error {
	rows, err := tx.QueryContext(ctx, "SELECT user_id,note_id,token FROM note_shares")
	if err != nil {
		return err
	}
	type share struct{ user, id, token string }
	var shares []share
	for rows.Next() {
		var s share
		if err := rows.Scan(&s.user, &s.id, &s.token); err != nil {
			rows.Close()
			return err
		}
		shares = append(shares, s)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, s := range shares {
		encrypted, err := c.storeShare(s.user, s.id, s.token)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE note_shares SET token=? WHERE user_id=? AND note_id=?", encrypted, s.user, s.id); err != nil {
			return err
		}
	}
	return nil
}
