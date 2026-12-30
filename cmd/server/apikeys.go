package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	apiKeyPrefix        = "ln_ag_"
	apiKeyTokenLen      = len(apiKeyPrefix) + 43 // 49 chars: prefix + 32-byte base64url
	maxActiveAPIKeys    = 25
	keyAuthCacheTTL     = 15 * time.Second
	keyLastUsedDebounce = 5 * time.Minute
	idempotencyTTL      = 24 * time.Hour
)

const (
	scopeNotesRead   = "notes:read"
	scopeNotesWrite  = "notes:write"
	scopeNotesDelete = "notes:delete"
	scopeFilesRead   = "files:read"
	scopeFilesWrite  = "files:write"
)

var validAgentScopes = map[string]bool{
	scopeNotesRead:   true,
	scopeNotesWrite:  true,
	scopeNotesDelete: true,
	scopeFilesRead:   true,
	scopeFilesWrite:  true,
}

type agentPrincipal struct {
	User      user
	KeyID     string
	KeyName   string
	Prefix    string
	ScopeMode string // "folder" or "all"
	FolderID  string
	Scopes    map[string]bool
	ExpiresAt *int64
}

func (p agentPrincipal) hasScope(scope string) bool {
	return p.Scopes[scope]
}

func (p agentPrincipal) actorName() string {
	return "agent:" + p.KeyName
}

func (p agentPrincipal) sortedScopes() []string {
	out := make([]string, 0, len(p.Scopes))
	for s := range p.Scopes {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

type agentKeyCtx struct{}

func agentFromCtx(ctx context.Context) (agentPrincipal, bool) {
	p, ok := ctx.Value(agentKeyCtx{}).(agentPrincipal)
	return p, ok
}

/* ----------------------------------------------------------- token utils */

func generateAPIKey() (raw, prefix, hash string) {
	raw = apiKeyPrefix + randomToken()
	prefix = raw[:12]
	hash = hashAPIKey(raw)
	return raw, prefix, hash
}

func hashAPIKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func isValidAPIKeyFormat(s string) bool {
	if len(s) != apiKeyTokenLen || !strings.HasPrefix(s, apiKeyPrefix) {
		return false
	}
	return isShareToken(s[len(apiKeyPrefix):])
}

func parseBearerToken(r *http.Request) (string, bool) {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) < 8 || !strings.EqualFold(auth[:7], "Bearer ") {
		return "", false
	}
	tok := strings.TrimSpace(auth[7:])
	if tok == "" {
		return "", false
	}
	return tok, true
}

func presetScopes(preset string) ([]string, bool) {
	switch strings.ToLower(strings.TrimSpace(preset)) {
	case "collaborator":
		return []string{scopeFilesRead, scopeFilesWrite, scopeNotesRead, scopeNotesWrite}, true
	case "observer", "readonly", "read-only":
		return []string{scopeFilesRead, scopeNotesRead}, true
	case "manager", "full":
		return []string{scopeFilesRead, scopeFilesWrite, scopeNotesDelete, scopeNotesRead, scopeNotesWrite}, true
	default:
		return nil, false
	}
}

func normalizeScopes(in []string) ([]string, string, error) {
	seen := map[string]bool{}
	for _, raw := range in {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if !validAgentScopes[s] {
			return nil, "", fmt.Errorf("scope tidak valid: %s", s)
		}
		seen[s] = true
	}
	if len(seen) == 0 {
		return nil, "", errors.New("minimal 1 scope harus dipilih")
	}
	list := make([]string, 0, len(seen))
	for s := range seen {
		list = append(list, s)
	}
	sort.Strings(list)
	return list, strings.Join(list, ","), nil
}

func parseScopeCSV(csv string) map[string]bool {
	out := map[string]bool{}
	for _, part := range strings.Split(csv, ",") {
		p := strings.TrimSpace(part)
		if validAgentScopes[p] {
			out[p] = true
		}
	}
	return out
}

/* ----------------------------------------------------------- auth cache */

type cachedAgentAuth struct {
	principal  agentPrincipal
	tokenHash  string
	cachedAt   time.Time
	lastUsedAt int64
}

type keyAuthCache struct {
	mu      sync.RWMutex
	byHash  map[string]*cachedAgentAuth
	byKeyID map[string]string
}

func newKeyAuthCache() *keyAuthCache {
	return &keyAuthCache{
		byHash:  map[string]*cachedAgentAuth{},
		byKeyID: map[string]string{},
	}
}

func (c *keyAuthCache) get(hash string, now time.Time) (*cachedAgentAuth, bool) {
	c.mu.RLock()
	entry, ok := c.byHash[hash]
	c.mu.RUnlock()
	if !ok {
		return nil, false
	}
	if now.Sub(entry.cachedAt) > keyAuthCacheTTL {
		c.mu.Lock()
		if cur, exists := c.byHash[hash]; exists && cur == entry {
			delete(c.byHash, hash)
			delete(c.byKeyID, entry.principal.KeyID)
		}
		c.mu.Unlock()
		return nil, false
	}
	return entry, true
}

func (c *keyAuthCache) set(hash string, entry *cachedAgentAuth) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.byHash[hash] = entry
	c.byKeyID[entry.principal.KeyID] = hash
}

func (c *keyAuthCache) invalidateKey(keyID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if hash, ok := c.byKeyID[keyID]; ok {
		delete(c.byHash, hash)
		delete(c.byKeyID, keyID)
	}
}

func (c *keyAuthCache) markLastUsed(hash string, nowMS int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.byHash[hash]
	if !ok {
		return false
	}
	if nowMS-entry.lastUsedAt < int64(keyLastUsedDebounce/time.Millisecond) {
		return false
	}
	entry.lastUsedAt = nowMS
	return true
}

/* ----------------------------------------------------- agent middleware */

func (a *application) authenticateAgent(ctx context.Context, rawToken string) (agentPrincipal, int, string, string) {
	if !isValidAPIKeyFormat(rawToken) {
		return agentPrincipal{}, http.StatusUnauthorized, "UNAUTHENTICATED", "API key tidak valid"
	}
	hash := hashAPIKey(rawToken)
	now := time.Now()
	nowMS := now.UnixMilli()

	var entry *cachedAgentAuth
	if cached, ok := a.keyCache.get(hash, now); ok {
		entry = cached
	} else {
		var (
			keyID, userID, keyName, prefix, storedHash, scopeMode, folderID, scopesCSV string
			expiresAt, lastUsedAt, revokedAt                                           sql.NullInt64
			email, userName                                                            string
			pic                                                                        sql.NullString
		)
		err := a.db.QueryRowContext(ctx, `
			SELECT k.id, k.user_id, k.name, k.token_prefix, k.token_hash, k.scope_mode, k.folder_id, k.scopes,
			       k.expires_at, k.last_used_at, k.revoked_at,
			       u.email, u.name, u.picture_url
			FROM api_keys k
			JOIN users u ON u.id = k.user_id
			WHERE k.token_hash = ?`, hash).Scan(
			&keyID, &userID, &keyName, &prefix, &storedHash, &scopeMode, &folderID, &scopesCSV,
			&expiresAt, &lastUsedAt, &revokedAt,
			&email, &userName, &pic,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return agentPrincipal{}, http.StatusUnauthorized, "UNAUTHENTICATED", "API key tidak valid"
		}
		if err != nil {
			return agentPrincipal{}, http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia"
		}
		if subtle.ConstantTimeCompare([]byte(storedHash), []byte(hash)) != 1 {
			return agentPrincipal{}, http.StatusUnauthorized, "UNAUTHENTICATED", "API key tidak valid"
		}
		if revokedAt.Valid {
			return agentPrincipal{}, http.StatusUnauthorized, "KEY_REVOKED", "API key sudah dicabut"
		}
		u := user{ID: userID, Email: email, Name: userName}
		if pic.Valid {
			u.PictureURL = &pic.String
		}
		p := agentPrincipal{
			User:      u,
			KeyID:     keyID,
			KeyName:   keyName,
			Prefix:    prefix,
			ScopeMode: scopeMode,
			FolderID:  folderID,
			Scopes:    parseScopeCSV(scopesCSV),
		}
		if expiresAt.Valid {
			exp := expiresAt.Int64
			p.ExpiresAt = &exp
		}
		entry = &cachedAgentAuth{
			principal:  p,
			tokenHash:  hash,
			cachedAt:   now,
			lastUsedAt: lastUsedAt.Int64,
		}
		a.keyCache.set(hash, entry)
	}

	p := entry.principal
	if p.ExpiresAt != nil && nowMS >= *p.ExpiresAt {
		a.keyCache.invalidateKey(p.KeyID)
		return agentPrincipal{}, http.StatusUnauthorized, "KEY_EXPIRED", "API key sudah kedaluwarsa"
	}

	// Fail-closed folder sandbox check: if the sandbox folder was deleted,
	// refuse immediately instead of ever widening access to other folders.
	if p.ScopeMode == "folder" {
		if p.FolderID == "" {
			return agentPrincipal{}, http.StatusForbidden, "FOLDER_SANDBOX_DELETED", "folder sandbox tidak tersedia"
		}
		var exists int
		err := a.db.QueryRowContext(ctx, "SELECT 1 FROM folders WHERE user_id=? AND id=?", p.User.ID, p.FolderID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return agentPrincipal{}, http.StatusForbidden, "FOLDER_SANDBOX_DELETED", "folder sandbox key ini sudah dihapus"
		}
		if err != nil {
			return agentPrincipal{}, http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database tidak tersedia"
		}
	}

	if a.keyCache.markLastUsed(hash, nowMS) {
		keyID := p.KeyID
		go func() {
			tctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, _ = a.db.ExecContext(tctx, "UPDATE api_keys SET last_used_at=? WHERE id=? AND (last_used_at IS NULL OR last_used_at<?)", nowMS, keyID, nowMS)
		}()
	}

	return p, http.StatusOK, "", ""
}

// withAgentAuth authenticates Bearer-only agent endpoints. Browser session cookies
// are deliberately ignored here so cross-origin calls carry zero CSRF risk.
func (a *application) withAgentAuth(keyLim, userLim *limiter, requiredScopes []string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rawToken, ok := parseBearerToken(r)
		if !ok {
			if allowed, wait := a.agentAuthFailLimit.allow(a.clientIP(r)); !allowed {
				w.Header().Set("Retry-After", fmt.Sprintf("%d", int(wait.Seconds())+1))
				jsonError(w, http.StatusTooManyRequests, "RATE_LIMITED", "terlalu banyak percobaan autentikasi gagal")
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="LiteNotes Agent"`)
			jsonError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "header Authorization: Bearer <api_key> diperlukan")
			return
		}
		p, status, code, msg := a.authenticateAgent(r.Context(), rawToken)
		if status != http.StatusOK {
			if status == http.StatusUnauthorized {
				if allowed, wait := a.agentAuthFailLimit.allow(a.clientIP(r)); !allowed {
					w.Header().Set("Retry-After", fmt.Sprintf("%d", int(wait.Seconds())+1))
					jsonError(w, http.StatusTooManyRequests, "RATE_LIMITED", "terlalu banyak percobaan autentikasi gagal")
					return
				}
				w.Header().Set("WWW-Authenticate", `Bearer realm="LiteNotes Agent"`)
			}
			jsonError(w, status, code, msg)
			return
		}
		recordMeta(w, "agent_key", p.Prefix)
		for _, s := range requiredScopes {
			if !p.hasScope(s) {
				jsonError(w, http.StatusForbidden, "INSUFFICIENT_SCOPE", "API key tidak memiliki izin "+s)
				return
			}
		}
		if keyLim != nil {
			if allowed, wait := keyLim.allow(p.KeyID); !allowed {
				w.Header().Set("Retry-After", fmt.Sprintf("%d", int(wait.Seconds())+1))
				jsonError(w, http.StatusTooManyRequests, "RATE_LIMITED", "batas permintaan API key tercapai, coba lagi sebentar")
				return
			}
		}
		if userLim != nil {
			if allowed, wait := userLim.allow(p.User.ID); !allowed {
				w.Header().Set("Retry-After", fmt.Sprintf("%d", int(wait.Seconds())+1))
				jsonError(w, http.StatusTooManyRequests, "RATE_LIMITED", "batas permintaan agent akun tercapai, coba lagi sebentar")
				return
			}
		}
		next(w, r.WithContext(context.WithValue(r.Context(), agentKeyCtx{}, p)))
	}
}

/* ------------------------------------------- cookie-only key management */

type apiKeyJSON struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	TokenPrefix   string   `json:"token_prefix"`
	ScopeMode     string   `json:"scope_mode"`
	FolderID      string   `json:"folder_id"`
	FolderName    string   `json:"folder_name,omitempty"`
	FolderDeleted bool     `json:"folder_deleted,omitempty"`
	Scopes        []string `json:"scopes"`
	CreatedAt     int64    `json:"created_at"`
	ExpiresAt     *int64   `json:"expires_at"`
	LastUsedAt    *int64   `json:"last_used_at"`
	RevokedAt     *int64   `json:"revoked_at"`
}

func (a *application) listAPIKeys(w http.ResponseWriter, r *http.Request) {
	u := r.Context().Value(userKey{}).(user)
	rows, err := a.db.QueryContext(r.Context(), `
		SELECT k.id, k.name, k.token_prefix, k.scope_mode, k.folder_id, COALESCE(f.name, ''),
		       k.scopes, k.created_at, k.expires_at, k.last_used_at, k.revoked_at
		FROM api_keys k
		LEFT JOIN folders f ON f.user_id = k.user_id AND f.id = k.folder_id
		WHERE k.user_id = ?
		ORDER BY (k.revoked_at IS NOT NULL) ASC, k.created_at DESC
		LIMIT 100`, u.ID)
	if err != nil {
		jsonError(w, 503, "DATABASE_UNAVAILABLE", "database tidak tersedia")
		return
	}
	defer rows.Close()

	keys := make([]apiKeyJSON, 0)
	for rows.Next() {
		var item apiKeyJSON
		var scopesCSV string
		var expiresAt, lastUsedAt, revokedAt sql.NullInt64
		if err := rows.Scan(&item.ID, &item.Name, &item.TokenPrefix, &item.ScopeMode, &item.FolderID, &item.FolderName, &scopesCSV, &item.CreatedAt, &expiresAt, &lastUsedAt, &revokedAt); err != nil {
			jsonError(w, 500, "INTERNAL_ERROR", "gagal membaca API key")
			return
		}
		for s := range parseScopeCSV(scopesCSV) {
			item.Scopes = append(item.Scopes, s)
		}
		sort.Strings(item.Scopes)
		if expiresAt.Valid {
			v := expiresAt.Int64
			item.ExpiresAt = &v
		}
		if lastUsedAt.Valid {
			v := lastUsedAt.Int64
			item.LastUsedAt = &v
		}
		if revokedAt.Valid {
			v := revokedAt.Int64
			item.RevokedAt = &v
		}
		if item.ScopeMode == "folder" && item.FolderName == "" {
			item.FolderDeleted = true
		}
		keys = append(keys, item)
	}
	if err := rows.Err(); err != nil {
		jsonError(w, 500, "INTERNAL_ERROR", "gagal membaca API key")
		return
	}
	jsonOK(w, map[string]any{
		"keys":          keys,
		"mcp_url":       strings.TrimRight(a.cfg.AppOrigin, "/") + "/mcp",
		"rest_base_url": strings.TrimRight(a.cfg.AppOrigin, "/") + "/api/v1/agent",
		"server_time":   time.Now().UnixMilli(),
	})
}

func (a *application) createAPIKey(w http.ResponseWriter, r *http.Request) {
	u := r.Context().Value(userKey{}).(user)
	var in struct {
		Name             string   `json:"name"`
		Preset           string   `json:"preset"`
		Scopes           []string `json:"scopes"`
		ScopeMode        string   `json:"scope_mode"`
		FolderID         string   `json:"folder_id"`
		CreateFolderName string   `json:"create_folder_name"`
		ExpiresInDays    *int     `json:"expires_in_days"`
	}
	if err := decodeJSON(r, &in, 8192); err != nil {
		jsonError(w, 400, "BAD_JSON", "request tidak valid")
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || len([]rune(name)) > 64 {
		jsonError(w, 400, "VALIDATION_ERROR", "nama agent key wajib diisi (maksimal 64 karakter)")
		return
	}

	rawScopes := in.Scopes
	if len(rawScopes) == 0 {
		preset := in.Preset
		if preset == "" {
			preset = "collaborator"
		}
		var ok bool
		rawScopes, ok = presetScopes(preset)
		if !ok {
			jsonError(w, 400, "VALIDATION_ERROR", "preset harus collaborator, observer, atau manager")
			return
		}
	}
	scopesList, scopesCSV, err := normalizeScopes(rawScopes)
	if err != nil {
		jsonError(w, 400, "VALIDATION_ERROR", err.Error())
		return
	}

	scopeMode := strings.TrimSpace(in.ScopeMode)
	if scopeMode == "" {
		scopeMode = "folder"
	}
	if scopeMode != "folder" && scopeMode != "all" {
		jsonError(w, 400, "VALIDATION_ERROR", "scope_mode harus folder atau all")
		return
	}

	expDays := 90
	if in.ExpiresInDays != nil {
		expDays = *in.ExpiresInDays
	}
	if expDays < 0 || expDays > 3650 {
		jsonError(w, 400, "VALIDATION_ERROR", "expires_in_days harus antara 0 (tanpa batas) hingga 3650 hari")
		return
	}

	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		jsonError(w, 503, "DATABASE_UNAVAILABLE", "database tidak tersedia")
		return
	}
	defer tx.Rollback()

	now := time.Now().UnixMilli()
	var activeCount int
	if err := tx.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM api_keys WHERE user_id=? AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at>?)", u.ID, now).Scan(&activeCount); err != nil {
		jsonError(w, 500, "INTERNAL_ERROR", "gagal memeriksa jumlah key")
		return
	}
	if activeCount >= maxActiveAPIKeys {
		jsonError(w, 409, "KEY_LIMIT_REACHED", fmt.Sprintf("maksimal %d API key aktif per akun", maxActiveAPIKeys))
		return
	}

	folderID := strings.TrimSpace(in.FolderID)
	folderName := ""
	createdFolder := (*folder)(nil)

	if scopeMode == "folder" {
		if folderID != "" {
			err = tx.QueryRowContext(r.Context(), "SELECT name FROM folders WHERE user_id=? AND id=?", u.ID, folderID).Scan(&folderName)
			if errors.Is(err, sql.ErrNoRows) {
				jsonError(w, 404, "NOT_FOUND", "folder sandbox tidak ditemukan")
				return
			}
			if err != nil {
				jsonError(w, 500, "INTERNAL_ERROR", "gagal memeriksa folder")
				return
			}
		} else if fname := strings.TrimSpace(in.CreateFolderName); fname != "" {
			if len([]rune(fname)) > 80 {
				jsonError(w, 400, "VALIDATION_ERROR", "nama folder maksimal 80 karakter")
				return
			}
			// Reuse an existing folder with the same name (case-insensitive) if present.
			err = tx.QueryRowContext(r.Context(), "SELECT id, name FROM folders WHERE user_id=? AND LOWER(name)=LOWER(?) LIMIT 1", u.ID, fname).Scan(&folderID, &folderName)
			if errors.Is(err, sql.ErrNoRows) {
				folderID = uuid()
				folderName = fname
				if _, err = tx.ExecContext(r.Context(), "INSERT INTO folders(user_id,id,name,created_at,updated_at) VALUES(?,?,?,?,?)", u.ID, folderID, folderName, now, now); err != nil {
					jsonError(w, 500, "INTERNAL_ERROR", "gagal membuat folder sandbox")
					return
				}
				f := folder{ID: folderID, Name: folderName, CreatedAt: now, UpdatedAt: now}
				createdFolder = &f
			} else if err != nil {
				jsonError(w, 500, "INTERNAL_ERROR", "gagal memeriksa folder sandbox")
				return
			}
		} else {
			jsonError(w, 400, "VALIDATION_ERROR", "pilih folder sandbox atau isi create_folder_name")
			return
		}
	} else {
		folderID = ""
	}

	var expiresAt *int64
	if expDays > 0 {
		exp := now + int64(expDays)*24*60*60*1000
		expiresAt = &exp
	}

	keyID := uuid()
	rawToken, prefix, tokenHash := generateAPIKey()
	if _, err := tx.ExecContext(r.Context(), `
		INSERT INTO api_keys(id,user_id,name,token_prefix,token_hash,scope_mode,folder_id,scopes,created_at,expires_at)
		VALUES(?,?,?,?,?,?,?,?,?,?)`,
		keyID, u.ID, name, prefix, tokenHash, scopeMode, folderID, scopesCSV, now, expiresAt); err != nil {
		jsonError(w, 500, "INTERNAL_ERROR", "gagal menyimpan API key")
		return
	}
	if err := tx.Commit(); err != nil {
		jsonError(w, 503, "DATABASE_UNAVAILABLE", "database tidak tersedia")
		return
	}

	resp := map[string]any{
		"key": apiKeyJSON{
			ID:          keyID,
			Name:        name,
			TokenPrefix: prefix,
			ScopeMode:   scopeMode,
			FolderID:    folderID,
			FolderName:  folderName,
			Scopes:      scopesList,
			CreatedAt:   now,
			ExpiresAt:   expiresAt,
		},
		"token":         rawToken,
		"mcp_url":       strings.TrimRight(a.cfg.AppOrigin, "/") + "/mcp",
		"rest_base_url": strings.TrimRight(a.cfg.AppOrigin, "/") + "/api/v1/agent",
		"server_time":   now,
	}
	if createdFolder != nil {
		resp["created_folder"] = createdFolder
	}
	jsonOK(w, resp)
}

func (a *application) revokeAPIKey(w http.ResponseWriter, r *http.Request) {
	u := r.Context().Value(userKey{}).(user)
	id := r.PathValue("id")
	now := time.Now().UnixMilli()
	res, err := a.db.ExecContext(r.Context(), "UPDATE api_keys SET revoked_at=? WHERE user_id=? AND id=? AND revoked_at IS NULL", now, u.ID, id)
	if err != nil {
		jsonError(w, 500, "INTERNAL_ERROR", "gagal mencabut API key")
		return
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		// Check whether the key exists and is already revoked (idempotent).
		var exists int
		if err := a.db.QueryRowContext(r.Context(), "SELECT 1 FROM api_keys WHERE user_id=? AND id=?", u.ID, id).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
			jsonError(w, 404, "NOT_FOUND", "API key tidak ditemukan")
			return
		}
	}
	a.keyCache.invalidateKey(id)
	jsonOK(w, map[string]any{"ok": true, "revoked_at": now, "server_time": now})
}
