package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	mcpProtocolLatest = "2025-06-18"
	mcpMaxBodyBytes   = 6 << 20 // covers up to 4 MiB base64 file upload + JSON framing
)

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type mcpToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations,omitempty"`
}

func writeMCPRPC(w http.ResponseWriter, resp mcpResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

func mcpToolSuccess(data any) map[string]any {
	b, _ := json.MarshalIndent(data, "", "  ")
	return map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": string(b)},
		},
		"isError": false,
	}
}

func mcpToolError(err error) map[string]any {
	payload := map[string]any{"error": map[string]any{"code": "INTERNAL_ERROR", "message": err.Error()}}
	var ae *agentErr
	if errors.As(err, &ae) {
		eobj := map[string]any{"code": ae.code, "message": ae.msg}
		for k, v := range ae.details {
			eobj[k] = v
		}
		payload["error"] = eobj
	}
	b, _ := json.MarshalIndent(payload, "", "  ")
	return map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": string(b)},
		},
		"isError": true,
	}
}

func negotiateMCPVersion(clientVer string) string {
	switch strings.TrimSpace(clientVer) {
	case "2025-06-18", "2025-03-26", "2024-11-05":
		return strings.TrimSpace(clientVer)
	default:
		return mcpProtocolLatest
	}
}

func (a *application) buildMCPInstructions(ctx context.Context, p agentPrincipal) string {
	scopeDesc := "All unlocked folders"
	if p.ScopeMode == "folder" {
		var folderName string
		if err := a.db.QueryRowContext(ctx, "SELECT name FROM folders WHERE user_id=? AND id=?", p.User.ID, p.FolderID).Scan(&folderName); err == nil && folderName != "" {
			scopeDesc = fmt.Sprintf("Sandboxed to folder %q (folder_id=%s)", folderName, p.FolderID)
		} else {
			scopeDesc = fmt.Sprintf("Sandboxed to folder_id=%s", p.FolderID)
		}
	}
	return fmt.Sprintf(
		"Connected to LiteNotes Shared AI Playground as agent %q (%s). "+
			"Notes default to Markdown (format='md') and can be addressed by id or exact title. "+
			"Multi-agent rules: prefer append_note for shared logs/messages (atomic, supports create_if_missing), "+
			"use patch_note for surgical edits, and always pass expected_revision on update_note to avoid overwriting other agents. "+
			"Use list_notes with since_revision to poll new changes efficiently. "+
			"Uploaded files return embed_markdown (![filename](attach:<id>)) which renders inline in LiteNotes.",
		p.KeyName, scopeDesc,
	)
}

func (a *application) mcpToolsForPrincipal(p agentPrincipal) []mcpToolDef {
	tools := make([]mcpToolDef, 0, 13)
	if p.hasScope(scopeNotesRead) {
		tools = append(tools,
			mcpToolDef{
				Name:        "workspace_info",
				Description: "Inspect this agent's identity, sandbox scope, accessible folders, latest_revision cursor, and attachment quota.",
				InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
				Annotations: map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true},
			},
			mcpToolDef{
				Name:        "list_notes",
				Description: "List or search notes in the accessible workspace. Returns metadata, 240-char preview, revision, and latest_revision. Supports since_revision for fast delta polling.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"folder_id":       map[string]any{"type": "string", "description": "Optional folder UUID filter (ignored/enforced if key is folder-sandboxed)."},
						"query":           map[string]any{"type": "string", "description": "Case-insensitive text search across note titles and contents."},
						"since_revision":  map[string]any{"type": "integer", "description": "Only return notes with revision > since_revision for delta polling."},
						"include_deleted": map[string]any{"type": "boolean", "description": "When since_revision > 0, include notes moved to Trash so watchers notice deletions."},
						"pinned_only":     map[string]any{"type": "boolean"},
						"limit":           map[string]any{"type": "integer", "description": "Max notes to return (default 50, max 200)."},
					},
				},
				Annotations: map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true},
			},
			mcpToolDef{
				Name:        "read_note",
				Description: "Read a note's full content, revision, embedded attachment metadata, and recent edit actors. Address by id or exact title.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id":           map[string]any{"type": "string", "description": "Note UUID."},
						"title":        map[string]any{"type": "string", "description": "Exact (or case-insensitive) note title if id is not provided."},
						"folder_id":    map[string]any{"type": "string", "description": "Optional folder UUID to disambiguate title lookup."},
						"offset_chars": map[string]any{"type": "integer", "description": "Optional character offset for very long notes."},
						"max_chars":    map[string]any{"type": "integer", "description": "Optional max characters to read."},
					},
				},
				Annotations: map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true},
			},
		)
	}

	if p.hasScope(scopeNotesWrite) {
		if p.ScopeMode == "all" {
			tools = append(tools, mcpToolDef{
				Name:        "create_folder",
				Description: "Create a new folder in the workspace (available only for all-folder keys).",
				InputSchema: map[string]any{
					"type":     "object",
					"required": []string{"name"},
					"properties": map[string]any{
						"name": map[string]any{"type": "string", "description": "Folder name (max 80 chars)."},
					},
				},
				Annotations: map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": false},
			})
		}
		tools = append(tools,
			mcpToolDef{
				Name:        "create_note",
				Description: "Create a new note (defaults to Markdown). Supports if_title_exists ('error', 'return_existing', 'create_duplicate') and idempotency_key.",
				InputSchema: map[string]any{
					"type":     "object",
					"required": []string{"title"},
					"properties": map[string]any{
						"title":           map[string]any{"type": "string"},
						"content":         map[string]any{"type": "string"},
						"folder_id":       map[string]any{"type": "string"},
						"format":          map[string]any{"type": "string", "enum": []string{"md", "text"}},
						"is_pinned":       map[string]any{"type": "boolean"},
						"if_title_exists": map[string]any{"type": "string", "enum": []string{"error", "return_existing", "create_duplicate"}},
						"idempotency_key": map[string]any{"type": "string"},
					},
				},
				Annotations: map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": false},
			},
			mcpToolDef{
				Name:        "append_note",
				Description: "Atomically append a block of text to a shared note without read-modify-write races. Ideal for agent handoffs, logs, and messages. Supports create_if_missing when addressing by title.",
				InputSchema: map[string]any{
					"type":     "object",
					"required": []string{"content"},
					"properties": map[string]any{
						"id":                map[string]any{"type": "string", "description": "Note UUID (provide id or title)."},
						"title":             map[string]any{"type": "string", "description": "Note title (provide id or title)."},
						"folder_id":         map[string]any{"type": "string"},
						"content":           map[string]any{"type": "string", "description": "Text/Markdown to append."},
						"stamp_author":      map[string]any{"type": "boolean", "description": "Prepend a divider and agent timestamp header (default true)."},
						"create_if_missing": map[string]any{"type": "boolean", "description": "If addressing by title and note does not exist, create it automatically."},
						"format":            map[string]any{"type": "string", "enum": []string{"md", "text"}},
						"idempotency_key":   map[string]any{"type": "string"},
					},
				},
				Annotations: map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": false},
			},
			mcpToolDef{
				Name:        "patch_note",
				Description: "Surgically replace exact text inside a note using optimistic locking (expected_revision). Saves tokens and prevents accidental truncation.",
				InputSchema: map[string]any{
					"type":     "object",
					"required": []string{"old_text", "new_text", "expected_revision"},
					"properties": map[string]any{
						"id":                map[string]any{"type": "string"},
						"title":             map[string]any{"type": "string"},
						"folder_id":         map[string]any{"type": "string"},
						"old_text":          map[string]any{"type": "string", "description": "Exact text snippet to find."},
						"new_text":          map[string]any{"type": "string", "description": "Replacement text."},
						"replace_all":       map[string]any{"type": "boolean", "description": "Replace every occurrence instead of requiring a unique match."},
						"expected_revision": map[string]any{"type": "integer", "description": "Last known revision from read_note (returns REVISION_CONFLICT if stale)."},
						"idempotency_key":   map[string]any{"type": "string"},
					},
				},
				Annotations: map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": false},
			},
			mcpToolDef{
				Name:        "update_note",
				Description: "Replace note fields (title, content, is_pinned, format, folder_id). Requires expected_revision unless force=true to prevent silent overwrites.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id":                map[string]any{"type": "string"},
						"lookup_title":      map[string]any{"type": "string", "description": "Existing title to locate the note if id is omitted."},
						"title":             map[string]any{"type": "string"},
						"content":           map[string]any{"type": "string"},
						"folder_id":         map[string]any{"type": "string"},
						"is_pinned":         map[string]any{"type": "boolean"},
						"format":            map[string]any{"type": "string", "enum": []string{"md", "text"}},
						"expected_revision": map[string]any{"type": "integer"},
						"force":             map[string]any{"type": "boolean", "description": "Skip expected_revision check (use with caution)."},
					},
				},
				Annotations: map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": false},
			},
		)
	}

	if p.hasScope(scopeNotesDelete) {
		tools = append(tools, mcpToolDef{
			Name:        "delete_note",
			Description: "Move a note to Trash (soft-delete; recoverable by the owner in LiteNotes).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":                map[string]any{"type": "string"},
					"title":             map[string]any{"type": "string"},
					"expected_revision": map[string]any{"type": "integer"},
				},
			},
			Annotations: map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": false},
		})
	}

	if a.attachEnabled {
		if p.hasScope(scopeFilesRead) {
			tools = append(tools,
				mcpToolDef{
					Name:        "list_files",
					Description: "List accessible file attachments in the sandbox along with embed_markdown strings and storage quota.",
					InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
					Annotations: map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true},
				},
				mcpToolDef{
					Name:        "read_file",
					Description: "Read an accessible file attachment. Returns UTF-8 text (with offset_bytes/max_bytes pagination) for text/code/JSON/CSV files, or image/base64 content for binaries.",
					InputSchema: map[string]any{
						"type":     "object",
						"required": []string{"id"},
						"properties": map[string]any{
							"id":           map[string]any{"type": "string", "description": "Attachment UUID."},
							"offset_bytes": map[string]any{"type": "integer", "description": "Byte offset for large text files."},
							"max_bytes":    map[string]any{"type": "integer", "description": "Max bytes to read (default 262144, max 4194304)."},
						},
					},
					Annotations: map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true},
				},
			)
		}
		if p.hasScope(scopeFilesWrite) {
			tools = append(tools, mcpToolDef{
				Name:        "upload_file",
				Description: "Upload a file (via UTF-8 text or content_base64 up to 4 MiB) and optionally attach it directly to a note.",
				InputSchema: map[string]any{
					"type":     "object",
					"required": []string{"filename"},
					"properties": map[string]any{
						"filename":          map[string]any{"type": "string", "description": "Filename with supported extension (e.g. report.json, chart.png, data.csv, script.py, notes.md)."},
						"text":              map[string]any{"type": "string", "description": "UTF-8 file content (for text, code, JSON, CSV, Markdown)."},
						"content_base64":    map[string]any{"type": "string", "description": "Base64-encoded bytes (for images, PDF, zip, binary files)."},
						"folder_id":         map[string]any{"type": "string"},
						"attach_to_note_id": map[string]any{"type": "string", "description": "Optional note UUID to automatically append the file embed link."},
						"attach_to_title":   map[string]any{"type": "string", "description": "Optional note title to automatically append the file embed link."},
						"attach_comment":    map[string]any{"type": "string", "description": "Optional short note/caption appended above the file embed."},
						"idempotency_key":   map[string]any{"type": "string"},
					},
				},
				Annotations: map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": false},
			})
		}
		if p.hasScope(scopeFilesWrite) && p.hasScope(scopeNotesDelete) {
			tools = append(tools, mcpToolDef{
				Name:        "delete_file",
				Description: "Soft-delete an accessible file attachment within the sandbox.",
				InputSchema: map[string]any{
					"type":     "object",
					"required": []string{"id"},
					"properties": map[string]any{
						"id": map[string]any{"type": "string", "description": "Attachment UUID."},
					},
				},
				Annotations: map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": false},
			})
		}
	}
	return tools
}

func (a *application) handleMCPMethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Allow", "POST, OPTIONS")
	jsonError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "endpoint MCP ini stateless; gunakan POST /mcp dengan JSON-RPC 2.0")
}

func (a *application) handleMCP(w http.ResponseWriter, r *http.Request) {
	p, _ := agentFromCtx(r.Context())
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		jsonError(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "Content-Type harus application/json")
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, mcpMaxBodyBytes+1))
	if err != nil {
		jsonError(w, http.StatusBadRequest, "BAD_REQUEST", "gagal membaca body request")
		return
	}
	if len(rawBody) > mcpMaxBodyBytes {
		jsonError(w, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "payload MCP melebihi batas 6 MB")
		return
	}
	trimmed := bytes.TrimSpace(rawBody)
	if len(trimmed) == 0 {
		writeMCPRPC(w, mcpResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &mcpRPCError{Code: -32700, Message: "empty request body"}})
		return
	}

	// Reject JSON-RPC batch arrays cleanly or handle single object.
	if trimmed[0] == '[' {
		var batch []mcpRequest
		if err := json.Unmarshal(trimmed, &batch); err != nil || len(batch) == 0 || len(batch) > 20 {
			writeMCPRPC(w, mcpResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &mcpRPCError{Code: -32600, Message: "invalid JSON-RPC batch (1..20 requests)"}})
			return
		}
		responses := make([]mcpResponse, 0, len(batch))
		for _, req := range batch {
			if resp, ok := a.dispatchMCPRequest(w, r, p, req); ok {
				responses = append(responses, resp)
			}
		}
		if len(responses) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(responses)
		return
	}

	var req mcpRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		writeMCPRPC(w, mcpResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &mcpRPCError{Code: -32700, Message: "parse error"}})
		return
	}
	resp, hasResp := a.dispatchMCPRequest(w, r, p, req)
	if !hasResp {
		// Per MCP Streamable HTTP spec, notifications receive 202 Accepted with empty body.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeMCPRPC(w, resp)
}

func isMCPNotification(req mcpRequest) bool {
	if len(req.ID) == 0 || string(bytes.TrimSpace(req.ID)) == "null" {
		return true
	}
	return strings.HasPrefix(req.Method, "notifications/")
}

func (a *application) dispatchMCPRequest(w http.ResponseWriter, r *http.Request, p agentPrincipal, req mcpRequest) (mcpResponse, bool) {
	recordMeta(w, "mcp_method", req.Method)
	if req.JSONRPC != "2.0" || req.Method == "" {
		if isMCPNotification(req) {
			return mcpResponse{}, false
		}
		id := req.ID
		if len(id) == 0 {
			id = json.RawMessage("null")
		}
		return mcpResponse{JSONRPC: "2.0", ID: id, Error: &mcpRPCError{Code: -32600, Message: "invalid JSON-RPC 2.0 request"}}, true
	}
	if isMCPNotification(req) {
		return mcpResponse{}, false
	}

	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params, &params)
		}
		ver := negotiateMCPVersion(params.ProtocolVersion)
		return mcpResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": ver,
				"capabilities": map[string]any{
					"tools": map[string]any{"listChanged": false},
				},
				"serverInfo": map[string]any{
					"name":    "litenotes-playground",
					"version": buildVersion(),
				},
				"instructions": a.buildMCPInstructions(r.Context(), p),
			},
		}, true

	case "ping":
		return mcpResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}, true

	case "tools/list":
		return mcpResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": a.mcpToolsForPrincipal(p),
			},
		}, true

	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Name == "" {
			return mcpResponse{JSONRPC: "2.0", ID: req.ID, Error: &mcpRPCError{Code: -32602, Message: "invalid tools/call params"}}, true
		}
		recordMeta(w, "mcp_tool", params.Name)
		res := a.executeMCPTool(r.Context(), p, params.Name, params.Arguments)
		return mcpResponse{JSONRPC: "2.0", ID: req.ID, Result: res}, true

	default:
		return mcpResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &mcpRPCError{Code: -32601, Message: "method not found: " + req.Method},
		}, true
	}
}

func (a *application) checkMCPWriteLimit(p agentPrincipal, keyLim, userLim *limiter) error {
	if keyLim != nil {
		if ok, _ := keyLim.allow(p.KeyID); !ok {
			return newAgentErr(http.StatusTooManyRequests, "RATE_LIMITED", "batas permintaan API key tercapai, coba lagi sebentar")
		}
	}
	if userLim != nil {
		if ok, _ := userLim.allow(p.User.ID); !ok {
			return newAgentErr(http.StatusTooManyRequests, "RATE_LIMITED", "batas permintaan akun tercapai, coba lagi sebentar")
		}
	}
	return nil
}

func unmarshalToolArgs(raw json.RawMessage, dst any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", "argumen tool tidak valid: "+err.Error())
	}
	return nil
}

func (a *application) executeMCPTool(ctx context.Context, p agentPrincipal, name string, args json.RawMessage) map[string]any {
	requireScope := func(scopes ...string) error {
		for _, s := range scopes {
			if !p.hasScope(s) {
				return newAgentErr(http.StatusForbidden, "INSUFFICIENT_SCOPE", "API key tidak memiliki izin "+s)
			}
		}
		return nil
	}

	switch name {
	case "workspace_info":
		if err := requireScope(scopeNotesRead); err != nil {
			return mcpToolError(err)
		}
		out, err := a.agentWorkspaceInfo(ctx, p)
		if err != nil {
			return mcpToolError(err)
		}
		return mcpToolSuccess(out)

	case "create_folder":
		if err := requireScope(scopeNotesWrite); err != nil {
			return mcpToolError(err)
		}
		if err := a.checkMCPWriteLimit(p, a.agentWriteLimit, a.agentUserWriteLimit); err != nil {
			return mcpToolError(err)
		}
		var in struct {
			Name string `json:"name"`
		}
		if err := unmarshalToolArgs(args, &in); err != nil {
			return mcpToolError(err)
		}
		out, err := a.agentCreateFolder(ctx, p, in.Name)
		if err != nil {
			return mcpToolError(err)
		}
		return mcpToolSuccess(out)

	case "list_notes":
		if err := requireScope(scopeNotesRead); err != nil {
			return mcpToolError(err)
		}
		var in struct {
			FolderID       string `json:"folder_id"`
			Query          string `json:"query"`
			SinceRevision  int64  `json:"since_revision"`
			IncludeDeleted bool   `json:"include_deleted"`
			PinnedOnly     bool   `json:"pinned_only"`
			Limit          int    `json:"limit"`
		}
		if err := unmarshalToolArgs(args, &in); err != nil {
			return mcpToolError(err)
		}
		out, err := a.agentListNotes(ctx, p, agentListNotesInput{
			FolderID:       in.FolderID,
			Query:          in.Query,
			SinceRevision:  in.SinceRevision,
			IncludeDeleted: in.IncludeDeleted,
			PinnedOnly:     in.PinnedOnly,
			Limit:          in.Limit,
		})
		if err != nil {
			return mcpToolError(err)
		}
		return mcpToolSuccess(out)

	case "read_note":
		if err := requireScope(scopeNotesRead); err != nil {
			return mcpToolError(err)
		}
		var in struct {
			ID          string `json:"id"`
			Title       string `json:"title"`
			FolderID    string `json:"folder_id"`
			OffsetChars int    `json:"offset_chars"`
			MaxChars    int    `json:"max_chars"`
		}
		if err := unmarshalToolArgs(args, &in); err != nil {
			return mcpToolError(err)
		}
		out, err := a.agentReadNote(ctx, p, agentReadNoteInput{
			ID:          in.ID,
			Title:       in.Title,
			FolderID:    in.FolderID,
			OffsetChars: in.OffsetChars,
			MaxChars:    in.MaxChars,
		})
		if err != nil {
			return mcpToolError(err)
		}
		return mcpToolSuccess(out)

	case "create_note":
		if err := requireScope(scopeNotesWrite); err != nil {
			return mcpToolError(err)
		}
		if err := a.checkMCPWriteLimit(p, a.agentWriteLimit, a.agentUserWriteLimit); err != nil {
			return mcpToolError(err)
		}
		var in agentCreateNoteInput
		if err := unmarshalToolArgs(args, &in); err != nil {
			return mcpToolError(err)
		}
		out, err := a.agentCreateNote(ctx, p, in)
		if err != nil {
			return mcpToolError(err)
		}
		return mcpToolSuccess(out)

	case "append_note":
		if err := requireScope(scopeNotesWrite); err != nil {
			return mcpToolError(err)
		}
		if err := a.checkMCPWriteLimit(p, a.agentWriteLimit, a.agentUserWriteLimit); err != nil {
			return mcpToolError(err)
		}
		var in agentAppendNoteInput
		if err := unmarshalToolArgs(args, &in); err != nil {
			return mcpToolError(err)
		}
		out, err := a.agentAppendNote(ctx, p, in)
		if err != nil {
			return mcpToolError(err)
		}
		return mcpToolSuccess(out)

	case "patch_note":
		if err := requireScope(scopeNotesWrite); err != nil {
			return mcpToolError(err)
		}
		if err := a.checkMCPWriteLimit(p, a.agentWriteLimit, a.agentUserWriteLimit); err != nil {
			return mcpToolError(err)
		}
		var in agentPatchNoteInput
		if err := unmarshalToolArgs(args, &in); err != nil {
			return mcpToolError(err)
		}
		out, err := a.agentPatchNote(ctx, p, in)
		if err != nil {
			return mcpToolError(err)
		}
		return mcpToolSuccess(out)

	case "update_note":
		if err := requireScope(scopeNotesWrite); err != nil {
			return mcpToolError(err)
		}
		if err := a.checkMCPWriteLimit(p, a.agentWriteLimit, a.agentUserWriteLimit); err != nil {
			return mcpToolError(err)
		}
		var in agentUpdateNoteInput
		if err := unmarshalToolArgs(args, &in); err != nil {
			return mcpToolError(err)
		}
		out, err := a.agentUpdateNote(ctx, p, in)
		if err != nil {
			return mcpToolError(err)
		}
		return mcpToolSuccess(out)

	case "delete_note":
		if err := requireScope(scopeNotesDelete); err != nil {
			return mcpToolError(err)
		}
		if err := a.checkMCPWriteLimit(p, a.agentWriteLimit, a.agentUserWriteLimit); err != nil {
			return mcpToolError(err)
		}
		var in struct {
			ID               string `json:"id"`
			Title            string `json:"title"`
			ExpectedRevision int64  `json:"expected_revision"`
		}
		if err := unmarshalToolArgs(args, &in); err != nil {
			return mcpToolError(err)
		}
		out, err := a.agentDeleteNote(ctx, p, in.ID, in.Title, in.ExpectedRevision)
		if err != nil {
			return mcpToolError(err)
		}
		return mcpToolSuccess(out)

	case "list_files":
		if err := requireScope(scopeFilesRead); err != nil {
			return mcpToolError(err)
		}
		out, err := a.agentListFiles(ctx, p)
		if err != nil {
			return mcpToolError(err)
		}
		return mcpToolSuccess(out)

	case "upload_file":
		if err := requireScope(scopeFilesWrite); err != nil {
			return mcpToolError(err)
		}
		if err := a.checkMCPWriteLimit(p, a.agentUploadLimit, a.agentUserUploadLimit); err != nil {
			return mcpToolError(err)
		}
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
		if err := unmarshalToolArgs(args, &in); err != nil {
			return mcpToolError(err)
		}
		var data []byte
		if in.ContentBase64 != "" {
			var err error
			data, err = base64.StdEncoding.DecodeString(in.ContentBase64)
			if err != nil {
				return mcpToolError(newAgentErr(http.StatusBadRequest, "VALIDATION_ERROR", "content_base64 tidak valid"))
			}
		} else {
			data = []byte(in.Text)
		}
		if int64(len(data)) > agentMaxMCPUploadBytes {
			return mcpToolError(newAgentErr(http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "upload via MCP dibatasi maksimal 4 MB; gunakan REST POST /api/v1/agent/files untuk file hingga 10 MB"))
		}
		out, err := a.agentUploadFile(ctx, p, agentUploadFileInput{
			Filename:       in.Filename,
			FolderID:       in.FolderID,
			Body:           bytes.NewReader(data),
			SizeBytes:      int64(len(data)),
			AttachToNoteID: in.AttachToNoteID,
			AttachToTitle:  in.AttachToTitle,
			AttachComment:  in.AttachComment,
			IdempotencyKey: in.IdempotencyKey,
		})
		if err != nil {
			return mcpToolError(err)
		}
		return mcpToolSuccess(out)

	case "read_file":
		if err := requireScope(scopeFilesRead); err != nil {
			return mcpToolError(err)
		}
		var in struct {
			ID          string `json:"id"`
			OffsetBytes int64  `json:"offset_bytes"`
			MaxBytes    int64  `json:"max_bytes"`
		}
		if err := unmarshalToolArgs(args, &in); err != nil {
			return mcpToolError(err)
		}
		res, err := a.agentReadFile(ctx, p, in.ID, in.OffsetBytes, in.MaxBytes)
		if err != nil {
			return mcpToolError(err)
		}
		meta := map[string]any{
			"id":             res.Meta.ID,
			"filename":       res.Meta.Filename,
			"content_type":   res.Meta.ContentType,
			"size_bytes":     res.Meta.SizeBytes,
			"kind":           res.Meta.Kind,
			"folder_id":      res.FolderID,
			"is_text":        res.IsText,
			"offset_bytes":   res.OffsetBytes,
			"total_bytes":    res.TotalBytes,
			"truncated":      res.Truncated,
			"embed_markdown": fmt.Sprintf("![%s](attach:%s)", res.Meta.Filename, res.Meta.ID),
		}
		if res.IsText {
			meta["text"] = res.Text
			return mcpToolSuccess(meta)
		}
		// For images <= 2 MiB, return native MCP ImageContent alongside metadata.
		if res.Meta.Kind == "image" && !res.Truncated && len(res.RawBytes) <= 2<<20 {
			metaJSON, _ := json.MarshalIndent(meta, "", "  ")
			return map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": string(metaJSON)},
					{"type": "image", "mimeType": res.Meta.ContentType, "data": base64.StdEncoding.EncodeToString(res.RawBytes)},
				},
				"isError": false,
			}
		}
		meta["content_base64"] = base64.StdEncoding.EncodeToString(res.RawBytes)
		return mcpToolSuccess(meta)

	case "delete_file":
		if err := requireScope(scopeFilesWrite, scopeNotesDelete); err != nil {
			return mcpToolError(err)
		}
		if err := a.checkMCPWriteLimit(p, a.agentWriteLimit, a.agentUserWriteLimit); err != nil {
			return mcpToolError(err)
		}
		var in struct {
			ID string `json:"id"`
		}
		if err := unmarshalToolArgs(args, &in); err != nil {
			return mcpToolError(err)
		}
		out, err := a.agentDeleteFile(ctx, p, in.ID)
		if err != nil {
			return mcpToolError(err)
		}
		return mcpToolSuccess(out)

	default:
		return mcpToolError(newAgentErr(http.StatusNotFound, "UNKNOWN_TOOL", "tool tidak dikenal: "+name))
	}
}
