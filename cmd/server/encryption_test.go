package main

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
)

func TestEncryptedNotesMigrationAndSync(t *testing.T) {
	a := newTestApp(t)
	u := a.mustUser(t, "encryption-test", "encryption@example.com")
	id := testUUID(801)
	pushOne(t, a, u, id, 1000, "first plaintext", nil)
	token := shareToken(t, a, u, id, nil)
	key := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	var err error
	a.noteCipher, err = initNoteCipher(context.Background(), a.db, key)
	if err != nil {
		t.Fatal(err)
	}
	var storedToken string
	if err := a.db.QueryRow("SELECT token FROM note_shares").Scan(&storedToken); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(storedToken, token) {
		t.Fatal("share token remained plaintext")
	}
	if got := shareToken(t, a, u, id, nil); got != token {
		t.Fatal("migration changed the existing share link")
	}
	pushOne(t, a, u, id, 2000, "second plaintext", nil)
	for _, table := range []string{"notes", "note_audit"} {
		var title, content string
		if err := a.db.QueryRow("SELECT title,content FROM "+table).Scan(&title, &content); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(title, "plaintext") || content == "body" || title == "" || content == "" {
			t.Fatalf("%s fields weren't encrypted", table)
		}
	}
	if w := readShared(t, a, token); w.Code != 200 || decodeBody(t, w)["title"] != "second plaintext" {
		t.Fatal("shared read failed")
	}
	if w := a.do(t, u, "GET", "/api/v1/sync/pull", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "second plaintext") {
		t.Fatal("sync pull failed")
	}
	if w := a.do(t, u, "GET", "/api/v1/notes/"+id+"/history", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "first plaintext") {
		t.Fatal("history read failed")
	}
	if _, err := initNoteCipher(context.Background(), a.db, ""); err == nil {
		t.Fatal("accepted missing key")
	}
	wrong := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("w", 32)))
	if _, err := initNoteCipher(context.Background(), a.db, wrong); err == nil {
		t.Fatal("accepted wrong key")
	}
	if _, err := initNoteCipher(context.Background(), a.db, key); err != nil {
		t.Fatal(err)
	}
}
