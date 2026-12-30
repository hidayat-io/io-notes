package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func (a *application) doAgent(t *testing.T, token, method, path string, body any, headers ...map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if raw, ok := body.(string); ok {
			buf.WriteString(raw)
		} else {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatalf("encode body: %v", err)
			}
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, h := range headers {
		for k, v := range h {
			req.Header.Set(k, v)
		}
	}
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	return w
}

func decodeJSONMap(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode JSON (status %d): %v\nbody: %s", w.Code, err, w.Body.String())
	}
	return out
}

func createAgentKeyForTest(t *testing.T, a *application, u user, payload map[string]any) (string, map[string]any) {
	t.Helper()
	w := a.do(t, u, "POST", "/api/v1/keys", payload)
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/keys: got %d, body=%s", w.Code, w.Body.String())
	}
	out := decodeJSONMap(t, w)
	tok, _ := out["token"].(string)
	if !isValidAPIKeyFormat(tok) {
		t.Fatalf("invalid generated token format: %q", tok)
	}
	return tok, out
}

func TestAPIKeySecurityBoundariesAndRevocation(t *testing.T) {
	store := newFakeStore()
	a := newAttachApp(t, store, nil)
	u := a.mustUser(t, "sub-owner", "owner@example.com")

	// Create key via cookie session with auto-created sandbox folder.
	tok, created := createAgentKeyForTest(t, a, u, map[string]any{
		"name":               "claude-mac",
		"preset":             "collaborator",
		"scope_mode":         "folder",
		"create_folder_name": "AI Playground",
		"expires_in_days":    90,
	})
	keyObj := created["key"].(map[string]any)
	keyID := keyObj["id"].(string)

	// 1. Agent Bearer token MUST NOT access cookie-only key management endpoints.
	if w := a.doAgent(t, tok, "GET", "/api/v1/keys", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("bearer token must not access /api/v1/keys: got %d", w.Code)
	}
	if w := a.doAgent(t, tok, "POST", "/api/v1/keys", map[string]any{"name": "rogue", "scope_mode": "all"}); w.Code != http.StatusUnauthorized {
		t.Fatalf("bearer token must not create keys: got %d", w.Code)
	}

	// 2. Cookie session MUST BE IGNORED on Bearer-only agent/MCP routes (zero CSRF).
	if w := a.do(t, u, "GET", "/api/v1/agent/workspace", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("cookie session must not authenticate /api/v1/agent/workspace: got %d", w.Code)
	}
	if w := a.do(t, u, "POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"}); w.Code != http.StatusUnauthorized {
		t.Fatalf("cookie session must not authenticate /mcp: got %d", w.Code)
	}

	// 3. Cross-origin CORS is allowed on /mcp and /api/v1/agent/*, but still blocked on /api/v1/keys.
	wOpt := a.doAgent(t, "", "OPTIONS", "/mcp", nil, map[string]string{"Origin": "https://evil-or-inspector.example"})
	if wOpt.Code != http.StatusNoContent || wOpt.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("OPTIONS /mcp expected 204 with ACAO=*, got %d ACAO=%q", wOpt.Code, wOpt.Header().Get("Access-Control-Allow-Origin"))
	}
	wCrossAgent := a.doAgent(t, tok, "GET", "/api/v1/agent/workspace", nil, map[string]string{"Origin": "https://inspector.example"})
	if wCrossAgent.Code != http.StatusOK {
		t.Fatalf("cross-origin Bearer agent request failed: %d %s", wCrossAgent.Code, wCrossAgent.Body.String())
	}
	// Cross-origin cookie write on /api/v1/keys must still be rejected.
	reqCrossCookie := httptest.NewRequest("POST", "/api/v1/keys", strings.NewReader(`{"name":"x","scope_mode":"all"}`))
	reqCrossCookie.Header.Set("Content-Type", "application/json")
	reqCrossCookie.Header.Set("Origin", "https://evil.example")
	wCrossCookie := httptest.NewRecorder()
	a.routes().ServeHTTP(wCrossCookie, reqCrossCookie)
	if wCrossCookie.Code != http.StatusForbidden {
		t.Fatalf("cross-origin /api/v1/keys expected 403, got %d", wCrossCookie.Code)
	}

	// 4. Instant revocation evicts in-memory auth cache immediately.
	wRevoke := a.do(t, u, "DELETE", "/api/v1/keys/"+keyID, nil)
	if wRevoke.Code != http.StatusOK {
		t.Fatalf("revoke failed: %d %s", wRevoke.Code, wRevoke.Body.String())
	}
	wAfter := a.doAgent(t, tok, "GET", "/api/v1/agent/workspace", nil)
	if wAfter.Code != http.StatusUnauthorized {
		t.Fatalf("revoked key must immediately fail with 401, got %d %s", wAfter.Code, wAfter.Body.String())
	}
	if errObj := decodeJSONMap(t, wAfter)["error"].(map[string]any); errObj["code"] != "KEY_REVOKED" {
		t.Fatalf("expected KEY_REVOKED, got %v", errObj["code"])
	}
}

func TestFolderSandboxFailClosedLockedNotesAndAttachmentIDOR(t *testing.T) {
	store := newFakeStore()
	a := newAttachApp(t, store, func(c *config) {
		c.AttachMaxBytes = 10 << 20
		c.AttachUserQuotaBytes = 50 << 20
		c.AttachGlobalCapBytes = 100 << 20
	})
	u := a.mustUser(t, "sub-sandbox", "sandbox@example.com")

	// Owner creates Private folder and AI Playground folder.
	wPriv := a.do(t, u, "POST", "/api/v1/folders", map[string]any{"name": "Private"})
	privFolderID := decodeJSONMap(t, wPriv)["folder"].(map[string]any)["id"].(string)

	tok, created := createAgentKeyForTest(t, a, u, map[string]any{
		"name":               "sandbox-bot",
		"preset":             "collaborator",
		"scope_mode":         "folder",
		"create_folder_name": "AI Playground",
	})
	playFolderID := created["key"].(map[string]any)["folder_id"].(string)

	// Upload two owner attachments: one private KTP, one shared spec referenced inside AI Playground.
	ktpID := uuid()
	specID := uuid()
	now := time.Now().UnixMilli()
	store.put(u.ID+"/"+ktpID, []byte("SECRET_KTP_DATA"))
	store.put(u.ID+"/"+specID, []byte("# Public Spec For Agents"))
	_, err := a.db.Exec(`INSERT INTO attachments(user_id,id,filename,content_type,size_bytes,kind,status,created_at,confirmed_at,folder_id) VALUES(?,?,?,?,?,?,'active',?,?,?)`,
		u.ID, ktpID, "ktp.txt", "text/plain", 15, "document", now, now, privFolderID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.db.Exec(`INSERT INTO attachments(user_id,id,filename,content_type,size_bytes,kind,status,created_at,confirmed_at,folder_id) VALUES(?,?,?,?,?,?,'active',?,?,?)`,
		u.ID, specID, "spec.md", "text/markdown", 24, "document", now, now, "")
	if err != nil {
		t.Fatal(err)
	}

	// Owner pushes 3 notes:
	// 1. Private note in Private folder
	// 2. Locked note in AI Playground folder
	// 3. Normal note in AI Playground referencing specID
	privNoteID, lockedNoteID, playNoteID := uuid(), uuid(), uuid()
	wPush := a.do(t, u, "POST", "/api/v1/sync/push", map[string]any{
		"device_id": "web",
		"mutations": []map[string]any{
			{"mutation_id": uuid(), "note": map[string]any{"id": privNoteID, "title": "My Secrets", "content": "Bank PIN 1234", "folder_id": privFolderID, "created_at": now, "updated_at": now, "format": "text"}},
			{"mutation_id": uuid(), "note": map[string]any{"id": lockedNoteID, "title": "Locked Secret", "content": "Top Secret", "folder_id": playFolderID, "created_at": now, "updated_at": now, "format": "text"}},
			{"mutation_id": uuid(), "note": map[string]any{"id": playNoteID, "title": "Brief", "content": "Read spec:\n![spec.md](attach:" + specID + ")", "folder_id": playFolderID, "created_at": now, "updated_at": now, "format": "md"}},
		},
	})
	if wPush.Code != http.StatusOK {
		t.Fatalf("push failed: %d %s", wPush.Code, wPush.Body.String())
	}
	if wLock := a.do(t, u, "PUT", "/api/v1/notes/"+lockedNoteID+"/password", map[string]any{"password": "strongpassword123"}); wLock.Code != http.StatusOK {
		t.Fatalf("lock failed: %d %s", wLock.Code, wLock.Body.String())
	}

	// Agent lists notes -> MUST see ONLY "Brief", never private note or locked note.
	wList := a.doAgent(t, tok, "GET", "/api/v1/agent/notes", nil)
	if wList.Code != http.StatusOK {
		t.Fatalf("list notes: %d %s", wList.Code, wList.Body.String())
	}
	notes := decodeJSONMap(t, wList)["notes"].([]any)
	if len(notes) != 1 || notes[0].(map[string]any)["id"] != playNoteID {
		t.Fatalf("expected only playNoteID, got %v", notes)
	}

	// Direct ID access to private note and locked note -> MUST return 404 NOT_FOUND.
	if w := a.doAgent(t, tok, "GET", "/api/v1/agent/notes/"+privNoteID, nil); w.Code != http.StatusNotFound {
		t.Fatalf("private note access must be 404, got %d", w.Code)
	}
	if w := a.doAgent(t, tok, "GET", "/api/v1/agent/notes/"+lockedNoteID, nil); w.Code != http.StatusNotFound {
		t.Fatalf("locked note access must be 404, got %d", w.Code)
	}

	// Attachment IDOR test: agent MUST NOT see or read ktpID, but MUST see and read specID (referenced in AI Playground note).
	wFiles := a.doAgent(t, tok, "GET", "/api/v1/agent/files", nil)
	if wFiles.Code != http.StatusOK {
		t.Fatalf("list files: %d %s", wFiles.Code, wFiles.Body.String())
	}
	files := decodeJSONMap(t, wFiles)["files"].([]any)
	if len(files) != 1 || files[0].(map[string]any)["id"] != specID {
		t.Fatalf("expected only specID in sandbox files, got %v", files)
	}
	if w := a.doAgent(t, tok, "GET", "/api/v1/agent/files/"+ktpID, nil); w.Code != http.StatusNotFound {
		t.Fatalf("private attachment IDOR must be 404, got %d", w.Code)
	}
	if w := a.doAgent(t, tok, "GET", "/api/v1/agent/files/"+ktpID+"/content", nil); w.Code != http.StatusNotFound {
		t.Fatalf("private attachment raw download IDOR must be 404, got %d", w.Code)
	}
	wSpec := a.doAgent(t, tok, "GET", "/api/v1/agent/files/"+specID, nil)
	if wSpec.Code != http.StatusOK || decodeJSONMap(t, wSpec)["text"] != "# Public Spec For Agents" {
		t.Fatalf("expected readable specID, got %d %s", wSpec.Code, wSpec.Body.String())
	}

	// Blocked XSS file extension (.html, .svg) MUST be refused.
	if w := a.doAgent(t, tok, "POST", "/api/v1/agent/files", map[string]any{"filename": "evil.html", "text": "<script>alert(1)</script>"}); w.Code != http.StatusBadRequest {
		t.Fatalf("html upload must be blocked, got %d", w.Code)
	}
	if w := a.doAgent(t, tok, "POST", "/api/v1/agent/files", map[string]any{"filename": "evil.svg", "text": "<svg onload=alert(1)/>"}); w.Code != http.StatusBadRequest {
		t.Fatalf("svg upload must be blocked, got %d", w.Code)
	}

	// Collaborator preset MUST NOT delete notes.
	if w := a.doAgent(t, tok, "DELETE", "/api/v1/agent/notes/"+playNoteID, nil); w.Code != http.StatusForbidden {
		t.Fatalf("collaborator must be forbidden from deleting notes, got %d", w.Code)
	}

	// Fail-closed test: owner deletes AI Playground folder -> key MUST IMMEDIATELY fail with 403 FOLDER_SANDBOX_DELETED!
	if wDel := a.do(t, u, "DELETE", "/api/v1/folders/"+playFolderID, nil); wDel.Code != http.StatusOK {
		t.Fatalf("delete folder: %d %s", wDel.Code, wDel.Body.String())
	}
	wBlocked := a.doAgent(t, tok, "GET", "/api/v1/agent/notes", nil)
	if wBlocked.Code != http.StatusForbidden {
		t.Fatalf("deleted sandbox folder must fail-closed with 403, got %d %s", wBlocked.Code, wBlocked.Body.String())
	}
	if decodeJSONMap(t, wBlocked)["error"].(map[string]any)["code"] != "FOLDER_SANDBOX_DELETED" {
		t.Fatalf("expected FOLDER_SANDBOX_DELETED, got %s", wBlocked.Body.String())
	}
}

func TestMultiAgentCollaborationEncryptionCASAndClockSkew(t *testing.T) {
	store := newFakeStore()
	a := newAttachApp(t, store, func(c *config) {
		c.AttachMaxBytes = 10 << 20
		c.AttachUserQuotaBytes = 50 << 20
		c.AttachGlobalCapBytes = 100 << 20
	})
	// Enable AES-256-GCM noteCipher to verify full encryption compatibility!
	rawKey := make([]byte, 32)
	_, _ = rand.Read(rawKey)
	var err error
	a.noteCipher, err = initNoteCipher(context.Background(), a.db, base64.StdEncoding.EncodeToString(rawKey))
	if err != nil {
		t.Fatalf("initNoteCipher: %v", err)
	}

	u := a.mustUser(t, "sub-team", "team@example.com")
	tokA, createdA := createAgentKeyForTest(t, a, u, map[string]any{
		"name":               "claude-mac",
		"preset":             "manager",
		"scope_mode":         "folder",
		"create_folder_name": "AI Playground",
	})
	folderID := createdA["key"].(map[string]any)["folder_id"].(string)
	tokB, _ := createAgentKeyForTest(t, a, u, map[string]any{
		"name":       "codex-vps",
		"preset":     "collaborator",
		"scope_mode": "folder",
		"folder_id":  folderID,
	})

	// Agent A appends by title with create_if_missing + idempotency key.
	w1 := a.doAgent(t, tokA, "POST", "/api/v1/agent/notes/append", map[string]any{
		"title":             "Shared Plan",
		"content":           "- [ ] Implement API\n- [ ] Write tests",
		"create_if_missing": true,
		"idempotency_key":   "idem-1",
	})
	if w1.Code != http.StatusOK {
		t.Fatalf("append 1 failed: %d %s", w1.Code, w1.Body.String())
	}
	res1 := decodeJSONMap(t, w1)
	if res1["created"] != true {
		t.Fatalf("expected created=true")
	}
	noteID := res1["note"].(map[string]any)["id"].(string)
	rev1 := int64(res1["note"].(map[string]any)["revision"].(float64))

	// Verify DB row is ACTUALLY encrypted (ciphertext does not contain plaintext).
	var rawTitle, rawContent string
	if err := a.db.QueryRow("SELECT title, content FROM notes WHERE user_id=? AND id=?", u.ID, noteID).Scan(&rawTitle, &rawContent); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rawTitle, "Shared Plan") || strings.Contains(rawContent, "Implement API") {
		t.Fatalf("expected encrypted DB row, found plaintext!")
	}

	// Retry Agent A with SAME idempotency_key -> must return same revision and NOT duplicate content.
	w1Retry := a.doAgent(t, tokA, "POST", "/api/v1/agent/notes/append", map[string]any{
		"title":             "Shared Plan",
		"content":           "- [ ] Implement API\n- [ ] Write tests",
		"create_if_missing": true,
		"idempotency_key":   "idem-1",
	})
	if w1Retry.Code != http.StatusOK || int64(decodeJSONMap(t, w1Retry)["note"].(map[string]any)["revision"].(float64)) != rev1 {
		t.Fatalf("idempotency retry mismatch: %d %s", w1Retry.Code, w1Retry.Body.String())
	}

	// Agent B searches encrypted notes via query -> must find "Shared Plan".
	wSearch := a.doAgent(t, tokB, "GET", "/api/v1/agent/notes?query=implement+api", nil)
	if wSearch.Code != http.StatusOK || len(decodeJSONMap(t, wSearch)["notes"].([]any)) != 1 {
		t.Fatalf("search over encrypted notes failed: %d %s", wSearch.Code, wSearch.Body.String())
	}

	// Agent B appends to the same note -> atomic append with author stamp.
	w2 := a.doAgent(t, tokB, "POST", "/api/v1/agent/notes/append", map[string]any{
		"title":   "Shared Plan",
		"content": "Picked up API implementation.",
	})
	if w2.Code != http.StatusOK {
		t.Fatalf("append 2 failed: %d %s", w2.Code, w2.Body.String())
	}
	rev2 := int64(decodeJSONMap(t, w2)["note"].(map[string]any)["revision"].(float64))
	if rev2 <= rev1 {
		t.Fatalf("expected rev2 > rev1, got %d <= %d", rev2, rev1)
	}

	// Agent A attempts patch_note with STALE rev1 -> MUST return 409 REVISION_CONFLICT.
	wConflict := a.doAgent(t, tokA, "PATCH", "/api/v1/agent/notes/"+noteID, map[string]any{
		"old_text":          "- [ ] Implement API",
		"new_text":          "- [x] Implement API",
		"expected_revision": rev1,
	})
	if wConflict.Code != http.StatusConflict {
		t.Fatalf("stale patch expected 409, got %d %s", wConflict.Code, wConflict.Body.String())
	}

	// Agent A retries patch_note with fresh rev2 -> succeeds.
	wPatch := a.doAgent(t, tokA, "PATCH", "/api/v1/agent/notes/"+noteID, map[string]any{
		"old_text":          "- [ ] Implement API",
		"new_text":          "- [x] Implement API",
		"expected_revision": rev2,
	})
	if wPatch.Code != http.StatusOK {
		t.Fatalf("fresh patch failed: %d %s", wPatch.Code, wPatch.Body.String())
	}

	// Verify content has both agent stamps and patched checklist item.
	wRead := a.doAgent(t, tokB, "GET", "/api/v1/agent/notes/by-title?title=Shared+Plan", nil)
	if wRead.Code != http.StatusOK {
		t.Fatalf("read by title failed: %d %s", wRead.Code, wRead.Body.String())
	}
	readOut := decodeJSONMap(t, wRead)
	content := readOut["note"].(map[string]any)["content"].(string)
	if !strings.Contains(content, "claude-mac") || !strings.Contains(content, "codex-vps") || !strings.Contains(content, "- [x] Implement API") {
		t.Fatalf("unexpected merged content:\n%s", content)
	}

	// Verify note_audit recorded distinct agent actors and owner can view them in /history.
	wHist := a.do(t, u, "GET", "/api/v1/notes/"+noteID+"/history", nil)
	if wHist.Code != http.StatusOK {
		t.Fatalf("history failed: %d %s", wHist.Code, wHist.Body.String())
	}
	entries := decodeJSONMap(t, wHist)["entries"].([]any)
	foundCodex := false
	for _, e := range entries {
		if e.(map[string]any)["actor"] == "agent:codex-vps" {
			foundCodex = true
		}
	}
	if !foundCodex {
		t.Fatalf("expected agent:codex-vps in note history, got %v", entries)
	}

	// Clock skew / PWA LWW test: push a future timestamp (+60s) from human browser,
	// then let agent append -> agent updated_at MUST be strictly greater (monotonic)!
	futureTS := time.Now().UnixMilli() + 60_000
	wHuman := a.do(t, u, "POST", "/api/v1/sync/push", map[string]any{
		"device_id": "laptop",
		"mutations": []map[string]any{
			{"mutation_id": uuid(), "note": map[string]any{"id": noteID, "title": "Shared Plan", "content": content + "\nHuman edit", "folder_id": folderID, "created_at": futureTS - 1000, "updated_at": futureTS, "format": "md"}},
		},
	})
	if wHuman.Code != http.StatusOK {
		t.Fatalf("human push failed: %d %s", wHuman.Code, wHuman.Body.String())
	}
	wAfterSkew := a.doAgent(t, tokB, "POST", "/api/v1/agent/notes/"+noteID+"/append", map[string]any{"content": "Follow-up after skewed laptop"})
	if wAfterSkew.Code != http.StatusOK {
		t.Fatalf("agent append after skew failed: %d %s", wAfterSkew.Code, wAfterSkew.Body.String())
	}
	agentUpd := int64(decodeJSONMap(t, wAfterSkew)["note"].(map[string]any)["updated_at"].(float64))
	if agentUpd <= futureTS {
		t.Fatalf("monotonic updated_at violated: agent=%d <= human_future=%d", agentUpd, futureTS)
	}

	// Multipart file upload via REST + auto-attach to note.
	var mbuf bytes.Buffer
	mw := multipart.NewWriter(&mbuf)
	fw, _ := mw.CreateFormFile("file", "metrics.json")
	_, _ = fw.Write([]byte(`{"ok":true,"latency_ms":12}`))
	_ = mw.WriteField("attach_to_title", "Shared Plan")
	_ = mw.Close()
	reqUp := httptest.NewRequest("POST", "/api/v1/agent/files", &mbuf)
	reqUp.Header.Set("Authorization", "Bearer "+tokB)
	reqUp.Header.Set("Content-Type", mw.FormDataContentType())
	wUp := httptest.NewRecorder()
	a.routes().ServeHTTP(wUp, reqUp)
	if wUp.Code != http.StatusOK {
		t.Fatalf("multipart upload failed: %d %s", wUp.Code, wUp.Body.String())
	}
	upRes := decodeJSONMap(t, wUp)
	fileID := upRes["file"].(map[string]any)["id"].(string)
	if !strings.Contains(upRes["embed_markdown"].(string), "attach:"+fileID) {
		t.Fatalf("missing embed_markdown: %v", upRes)
	}

	// Agent A (Manager) soft-deletes note -> appears in delta polling with include_deleted=true.
	beforeDelRev := int64(upRes["attached_note"].(map[string]any)["revision"].(float64))
	wDel := a.doAgent(t, tokA, "DELETE", "/api/v1/agent/notes/"+noteID, nil)
	if wDel.Code != http.StatusOK {
		t.Fatalf("delete note failed: %d %s", wDel.Code, wDel.Body.String())
	}
	wDelta := a.doAgent(t, tokB, "GET", fmt.Sprintf("/api/v1/agent/notes?since_revision=%d&include_deleted=1", beforeDelRev), nil)
	if wDelta.Code != http.StatusOK {
		t.Fatalf("delta poll failed: %d %s", wDelta.Code, wDelta.Body.String())
	}
	deltaNotes := decodeJSONMap(t, wDelta)["notes"].([]any)
	if len(deltaNotes) != 1 || deltaNotes[0].(map[string]any)["deleted"] != true {
		t.Fatalf("expected trashed note in delta poll, got %v", deltaNotes)
	}
}

func TestMCPStreamableHTTPProtocolAndTools(t *testing.T) {
	store := newFakeStore()
	a := newAttachApp(t, store, func(c *config) {
		c.AttachMaxBytes = 10 << 20
		c.AttachUserQuotaBytes = 50 << 20
		c.AttachGlobalCapBytes = 100 << 20
	})
	u := a.mustUser(t, "sub-mcp", "mcp@example.com")

	collabTok, created := createAgentKeyForTest(t, a, u, map[string]any{
		"name":               "cursor-agent",
		"preset":             "collaborator",
		"scope_mode":         "folder",
		"create_folder_name": "AI Playground",
	})
	folderID := created["key"].(map[string]any)["folder_id"].(string)
	observerTok, _ := createAgentKeyForTest(t, a, u, map[string]any{
		"name":       "observer-agent",
		"preset":     "observer",
		"scope_mode": "folder",
		"folder_id":  folderID,
	})

	// 1. GET /mcp and DELETE /mcp must return 405 Method Not Allowed (NOT index.html!).
	for _, m := range []string{"GET", "DELETE"} {
		w := a.doAgent(t, collabTok, m, "/mcp", nil)
		if w.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s /mcp expected 405, got %d body=%s", m, w.Code, w.Body.String())
		}
	}

	// 2. initialize handshake returns protocolVersion and dynamic instructions naming agent & folder.
	wInit := a.doAgent(t, collabTok, "POST", "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "2025-03-26"},
	})
	if wInit.Code != http.StatusOK {
		t.Fatalf("initialize failed: %d %s", wInit.Code, wInit.Body.String())
	}
	initRes := decodeJSONMap(t, wInit)["result"].(map[string]any)
	if initRes["protocolVersion"] != "2025-03-26" {
		t.Fatalf("expected echoed protocolVersion 2025-03-26, got %v", initRes["protocolVersion"])
	}
	if !strings.Contains(initRes["instructions"].(string), "cursor-agent") || !strings.Contains(initRes["instructions"].(string), "AI Playground") {
		t.Fatalf("instructions missing dynamic context: %s", initRes["instructions"])
	}

	// 3. notifications/initialized returns 202 Accepted with empty body per MCP Streamable HTTP spec.
	wNotif := a.doAgent(t, collabTok, "POST", "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	if wNotif.Code != http.StatusAccepted || wNotif.Body.Len() != 0 {
		t.Fatalf("notification expected 202 empty body, got %d len=%d", wNotif.Code, wNotif.Body.Len())
	}

	// 4. tools/list dynamically filters tools based on key scopes!
	wObsTools := a.doAgent(t, observerTok, "POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	obsTools := decodeJSONMap(t, wObsTools)["result"].(map[string]any)["tools"].([]any)
	for _, raw := range obsTools {
		name := raw.(map[string]any)["name"].(string)
		if name == "create_note" || name == "append_note" || name == "upload_file" || name == "delete_note" {
			t.Fatalf("observer must not see write/delete tool %q in tools/list", name)
		}
	}
	wColTools := a.doAgent(t, collabTok, "POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/list"})
	colTools := decodeJSONMap(t, wColTools)["result"].(map[string]any)["tools"].([]any)
	seenAppend, seenDelete := false, false
	for _, raw := range colTools {
		name := raw.(map[string]any)["name"].(string)
		if name == "append_note" {
			seenAppend = true
		}
		if name == "delete_note" {
			seenDelete = true
		}
	}
	if !seenAppend || seenDelete {
		t.Fatalf("collaborator tools mismatch: seenAppend=%v seenDelete=%v", seenAppend, seenDelete)
	}

	// 5. tools/call: append_note (create_if_missing), upload_file (PNG image), read_file (ImageContent block).
	wCall1 := a.doAgent(t, collabTok, "POST", "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "append_note",
			"arguments": map[string]any{
				"title":             "MCP Handoff",
				"content":           "Initialized via MCP!",
				"create_if_missing": true,
			},
		},
	})
	call1Res := decodeJSONMap(t, wCall1)["result"].(map[string]any)
	if call1Res["isError"] != false {
		t.Fatalf("append_note MCP failed: %v", call1Res)
	}

	// Upload a 1x1 PNG image via MCP upload_file and auto-attach to "MCP Handoff".
	tinyPNG := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d}
	wUp := a.doAgent(t, collabTok, "POST", "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "upload_file",
			"arguments": map[string]any{
				"filename":        "diagram.png",
				"content_base64":  base64.StdEncoding.EncodeToString(tinyPNG),
				"attach_to_title": "MCP Handoff",
			},
		},
	})
	upRes := decodeJSONMap(t, wUp)["result"].(map[string]any)
	if upRes["isError"] != false {
		t.Fatalf("upload_file MCP failed: %v", upRes)
	}
	var upPayload map[string]any
	_ = json.Unmarshal([]byte(upRes["content"].([]any)[0].(map[string]any)["text"].(string)), &upPayload)
	imgID := upPayload["file"].(map[string]any)["id"].(string)

	// Observer reads the uploaded PNG via MCP read_file -> receives both metadata text and MCP ImageContent block!
	wImg := a.doAgent(t, observerTok, "POST", "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "read_file",
			"arguments": map[string]any{"id": imgID},
		},
	})
	imgRes := decodeJSONMap(t, wImg)["result"].(map[string]any)
	blocks := imgRes["content"].([]any)
	if len(blocks) != 2 || blocks[1].(map[string]any)["type"] != "image" || blocks[1].(map[string]any)["mimeType"] != "image/png" {
		t.Fatalf("expected text + image MCP content blocks, got %v", blocks)
	}

	// Observer trying to call append_note directly -> returns structured MCP tool isError=true (INSUFFICIENT_SCOPE).
	wDenied := a.doAgent(t, observerTok, "POST", "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      7,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "append_note",
			"arguments": map[string]any{"title": "MCP Handoff", "content": "nope"},
		},
	})
	deniedRes := decodeJSONMap(t, wDenied)["result"].(map[string]any)
	if deniedRes["isError"] != true || !strings.Contains(deniedRes["content"].([]any)[0].(map[string]any)["text"].(string), "INSUFFICIENT_SCOPE") {
		t.Fatalf("expected MCP tool error INSUFFICIENT_SCOPE, got %v", deniedRes)
	}
}
