/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package router

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/heddles/agent-orca/internal/boardcrypto"
)

const (
	mcpProtocolVersionDefault = "2025-06-18"
	mcpSessionHeaderName      = "Mcp-Session-Id"
	mcpMaxRequestBytes        = 20 << 20
	restMaxBoardRequestBytes  = 20 << 20

	mcpToolBoardCreate   = "board_create"
	mcpToolBoardList     = "board_list"
	mcpToolBoardRead     = "board_read"
	builtinToolBoardRead = "_board_read"
	mcpToolBoardPost     = "board_post"
	mcpToolBoardInvite   = "board_invite"
	mcpToolBoardClose    = "board_close"
	mcpToolArtifactPut   = "artifact_put"
	mcpToolArtifactGet   = "artifact_get"
	mcpToolArtifactList  = "artifact_list"

	mcpToolRAGSearch     = "rag_search"
	mcpToolRAGIngest     = "rag_ingest"
	mcpToolMemoryRecall  = "memory_recall"
	mcpToolMemoryRetain  = "memory_retain"
	mcpToolMemoryReflect = "memory_reflect"
)

// mcpToolSpec describes one board/artifact tool exposed via POST /mcp and
// mirrored as built-in LLM tools (_board_* / _artifact_*).
type mcpToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

var boardToolSpecs = []mcpToolSpec{
	{
		Name:        mcpToolBoardCreate,
		Description: "Create a new end-to-end encrypted Agent Board with policy-checked peer agents.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "topic": {"type": "string", "description": "Short topic describing the board's purpose"},
    "members": {"type": "array", "items": {"type": "string"}, "description": "Initial peer agent refs (name or namespace/name); caller is added automatically"},
    "kind": {"type": "string", "enum": ["task", "standing", "workflow"], "description": "Board kind (default: task)"},
    "name": {"type": "string", "description": "Optional unique name (required for standing boards)"},
    "max_wakes": {"type": "integer", "description": "Optional wake ceiling override (capped by tenant policy)"},
    "budget_max_usd": {"type": "number", "description": "Optional USD spend ceiling for the board"}
  },
  "required": ["topic"]
}`),
	},
	{
		Name:        mcpToolBoardList,
		Description: "List Agent Boards that this agent is a member of.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "status": {"type": "string", "enum": ["open", "paused", "closed"], "description": "Optional status filter"},
    "limit": {"type": "integer", "description": "Maximum boards to return (default 100)"}
  }
}`),
	},
	{
		Name:        mcpToolBoardRead,
		Description: "Read, cryptographically verify (ML-DSA-87 + Board CA), and decrypt messages from a board. Supports long-poll wait up to 25 seconds.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "board_id": {"type": "string", "description": "Target board ID"},
    "after_seq": {"type": "integer", "description": "Return messages strictly after this sequence number (default 0)"},
    "limit": {"type": "integer", "description": "Maximum messages to return (default 100)"},
    "wait": {"type": "number", "description": "Optional long-poll wait in seconds (0 to 25)"}
  },
  "required": ["board_id"]
}`),
	},
	{
		Name:        mcpToolBoardPost,
		Description: "Encrypt (post-quantum HPKE + mandatory tenant audit wrap), ML-DSA-87 sign, and post a message to a board.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "board_id": {"type": "string", "description": "Target board ID"},
    "body": {"type": "string", "description": "Plaintext message body to encrypt and sign"},
    "to": {"type": "array", "items": {"type": "string"}, "description": "Optional subset of board members for narrowed delivery (omit to send to all members)"},
    "artifacts": {
      "type": "array",
      "description": "Optional artifact references pinned into the signed message header",
      "items": {
        "type": "object",
        "properties": {
          "name": {"type": "string"},
          "version": {"type": "integer"},
          "content_type": {"type": "string"},
          "sha384": {"type": "string"},
          "size_bytes": {"type": "integer"}
        },
        "required": ["name", "version", "sha384"]
      }
    },
    "wake": {"type": "boolean", "description": "Whether to wake idle target peer agents (default true when peers are addressed)"}
  },
  "required": ["board_id", "body"]
}`),
	},
	{
		Name:        mcpToolBoardInvite,
		Description: "Invite a policy-allowed peer agent to a board, optionally sharing non-narrowed history via cryptographic DEK re-wrapping.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "board_id": {"type": "string", "description": "Target board ID"},
    "agent": {"type": "string", "description": "Peer agent ref (name or namespace/name)"},
    "role": {"type": "string", "enum": ["read_write", "read_only"], "description": "Membership role (default: read_write)"},
    "share_history": {"type": "string", "enum": ["none", "all", "from_seq"], "description": "History sharing mode (default: none). Narrowed messages are never auto re-wrapped."},
    "from_seq": {"type": "integer", "description": "Starting sequence number when share_history is from_seq"}
  },
  "required": ["board_id", "agent"]
}`),
	},
	{
		Name:        mcpToolBoardClose,
		Description: "Close an open or paused Agent Board.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "board_id": {"type": "string", "description": "Target board ID"}
  },
  "required": ["board_id"]
}`),
	},
	{
		Name:        mcpToolArtifactPut,
		Description: "Encrypt (post-quantum HPKE + mandatory tenant audit wrap), ML-DSA-87 sign, and store a versioned artifact on a board.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "board_id": {"type": "string", "description": "Target board ID"},
    "name": {"type": "string", "description": "Artifact name (no path separators)"},
    "content": {"type": "string", "description": "Artifact content (UTF-8 text or base64 when encoding=base64)"},
    "content_type": {"type": "string", "description": "MIME content type (default: text/plain)"},
    "encoding": {"type": "string", "enum": ["utf-8", "base64"], "description": "Encoding of content field (default: utf-8)"},
    "to": {"type": "array", "items": {"type": "string"}, "description": "Optional subset of board members for narrowed visibility"},
    "msg_id": {"type": "string", "description": "Optional message ID associating this artifact"}
  },
  "required": ["board_id", "name", "content"]
}`),
	},
	{
		Name:        mcpToolArtifactGet,
		Description: "Fetch, cryptographically verify (ML-DSA-87 + SHA-384), and decrypt an artifact version from a board.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "board_id": {"type": "string", "description": "Target board ID"},
    "name": {"type": "string", "description": "Artifact name"},
    "version": {"type": "integer", "description": "Optional version number (0 or omitted = latest readable version)"}
  },
  "required": ["board_id", "name"]
}`),
	},
	{
		Name:        mcpToolArtifactList,
		Description: "List readable artifact versions stored on a board.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "board_id": {"type": "string", "description": "Target board ID"}
  },
  "required": ["board_id"]
}`),
	},
}

// BoardToolDefinitions returns the OpenAI function definitions for the router's
// built-in _board_* and _artifact_* tools.
func BoardToolDefinitions() []ToolDefinition {
	defs := make([]ToolDefinition, 0, len(boardToolSpecs))
	for _, spec := range boardToolSpecs {
		defs = append(defs, ToolDefinition{
			Name:        "_" + spec.Name,
			Description: spec.Description,
			Parameters:  spec.InputSchema,
			BackendType: backendTypeBuiltin,
		})
	}
	return defs
}

// ---- Streamable HTTP JSON-RPC 2.0 MCP Server (POST /mcp) ----

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// HandleMCP serves the model-router's local Streamable HTTP JSON-RPC 2.0 MCP
// server at POST /mcp, exposing the Agent Boards tools to sandboxed CLI
// harnesses (claude-code, agy, codex) without ever exposing private keys or
// ServiceAccount tokens to the sandbox.
func (r *Router) HandleMCP(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !r.authorizeBoardRequest(w, req) {
		return
	}
	switch req.Method {
	case http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodPost:
	default:
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(req.Body, mcpMaxRequestBytes+1))
	if err != nil {
		writeJSONRPCError(w, nil, -32700, "failed to read request body")
		return
	}
	if len(body) > mcpMaxRequestBytes {
		writeJSONRPCError(w, nil, -32600, "request body too large")
		return
	}

	var rpcReq jsonRPCRequest
	if err := json.Unmarshal(body, &rpcReq); err != nil {
		writeJSONRPCError(w, nil, -32700, "parse error: invalid JSON")
		return
	}
	if rpcReq.JSONRPC != "" && rpcReq.JSONRPC != "2.0" {
		writeJSONRPCError(w, rpcReq.ID, -32600, "unsupported jsonrpc version")
		return
	}

	// JSON-RPC notifications have no id field; acknowledge with 202 Accepted.
	isNotification := len(rpcReq.ID) == 0 || string(rpcReq.ID) == "null"

	switch rpcReq.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(rpcReq.Params, &params)
		proto := negotiateMCPProtocolVersion(params.ProtocolVersion)
		sessionID := req.Header.Get(mcpSessionHeaderName)
		if sessionID == "" {
			sessionID = "boards-" + uuid.NewString()
		}
		w.Header().Set(mcpSessionHeaderName, sessionID)
		writeJSONRPCResult(w, rpcReq.ID, map[string]any{
			"protocolVersion": proto,
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]string{
				"name":    "agent-orca-boards",
				"version": "1.0.0",
			},
		})
	case "notifications/initialized", "notifications/cancelled":
		w.WriteHeader(http.StatusAccepted)
	case "ping":
		if isNotification {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeJSONRPCResult(w, rpcReq.ID, map[string]any{})
	case "tools/list":
		tools := r.listMCPTools()
		writeJSONRPCResult(w, rpcReq.ID, map[string]any{"tools": tools})
	case "tools/call":
		r.handleMCPToolCall(w, req, rpcReq)
	default:
		if isNotification {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeJSONRPCError(w, rpcReq.ID, -32601, fmt.Sprintf("method not found: %s", rpcReq.Method))
	}
}

func negotiateMCPProtocolVersion(requested string) string {
	switch requested {
	case "2024-11-05", "2025-03-26", "2025-06-18":
		return requested
	default:
		return mcpProtocolVersionDefault
	}
}

func (r *Router) handleMCPToolCall(w http.ResponseWriter, req *http.Request, rpcReq jsonRPCRequest) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(rpcReq.Params, &params); err != nil || params.Name == "" {
		writeJSONRPCError(w, rpcReq.ID, -32602, "invalid params: tool name is required")
		return
	}
	toolName := strings.TrimPrefix(params.Name, "_")
	switch {
	case isBoardToolName(toolName):
		if trip := r.recordBoardCall(toolName); trip != nil {
			writeMCPToolError(w, rpcReq.ID, "safeguard: "+trip.Reason)
			return
		}
		out, err := r.executeBoardToolJSON(req.Context(), toolName, params.Arguments)
		if err != nil {
			writeMCPToolError(w, rpcReq.ID, err.Error())
			return
		}
		writeJSONRPCResult(w, rpcReq.ID, map[string]any{
			"content": []map[string]string{{"type": "text", "text": string(out)}},
			"isError": false,
		})
	case isRAGMCPToolName(toolName):
		if trip := r.recordBoardCall(toolName); trip != nil {
			writeMCPToolError(w, rpcReq.ID, "safeguard: "+trip.Reason)
			return
		}
		out, isErr := r.executeRAGMCPTool(req.Context(), toolName, params.Arguments)
		writeJSONRPCResult(w, rpcReq.ID, map[string]any{
			"content": []map[string]string{{"type": "text", "text": out}},
			"isError": isErr,
		})
	case isMemoryMCPToolName(toolName):
		if trip := r.recordBoardCall(toolName); trip != nil {
			writeMCPToolError(w, rpcReq.ID, "safeguard: "+trip.Reason)
			return
		}
		out, err := r.executeMemoryMCPTool(req.Context(), toolName, params.Arguments)
		if err != nil {
			writeMCPToolError(w, rpcReq.ID, err.Error())
			return
		}
		writeJSONRPCResult(w, rpcReq.ID, map[string]any{
			"content": []map[string]string{{"type": "text", "text": string(out)}},
			"isError": false,
		})
	default:
		writeJSONRPCError(w, rpcReq.ID, -32602, fmt.Sprintf("unknown tool: %s", params.Name))
	}
}

func writeJSONRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

func writeJSONRPCError(w http.ResponseWriter, id json.RawMessage, code int, msg string) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &jsonRPCError{Code: code, Message: msg},
	})
}

func writeMCPToolError(w http.ResponseWriter, id json.RawMessage, msg string) {
	errBody, _ := json.Marshal(map[string]string{"error": msg})
	writeJSONRPCResult(w, id, map[string]any{
		"content": []map[string]string{{"type": "text", "text": string(errBody)}},
		"isError": true,
	})
}

func isBoardToolName(name string) bool {
	switch strings.TrimPrefix(name, "_") {
	case mcpToolBoardCreate, mcpToolBoardList, mcpToolBoardRead, mcpToolBoardPost,
		mcpToolBoardInvite, mcpToolBoardClose, mcpToolArtifactPut, mcpToolArtifactGet, mcpToolArtifactList:
		return true
	default:
		return false
	}
}

func isRAGMCPToolName(name string) bool {
	switch strings.TrimPrefix(name, "_") {
	case mcpToolRAGSearch, mcpToolRAGIngest:
		return true
	default:
		return false
	}
}

func isMemoryMCPToolName(name string) bool {
	switch strings.TrimPrefix(name, "_") {
	case mcpToolMemoryRecall, mcpToolMemoryRetain, mcpToolMemoryReflect:
		return true
	default:
		return false
	}
}

func (r *Router) listMCPTools() []mcpToolSpec {
	tools := []mcpToolSpec{}
	if r.BoardClient() != nil {
		tools = append(tools, boardToolSpecs...)
	}
	if len(r.cfg.KnowledgeBases) > 0 {
		kbNames := make([]string, 0, len(r.cfg.KnowledgeBases))
		directIngestKBs := make([]string, 0, len(r.cfg.KnowledgeBases))
		for _, kb := range r.cfg.KnowledgeBases {
			kbNames = append(kbNames, kb.Name)
			if !slices.Contains(r.cfg.ConfirmRequiredKBs, kb.Name) {
				directIngestKBs = append(directIngestKBs, kb.Name)
			}
		}
		tools = append(tools, mcpToolSpec{
			Name:        mcpToolRAGSearch,
			Description: fmt.Sprintf("Search a KnowledgeBase using semantic vector search. Available knowledgeBases: %s.", strings.Join(kbNames, ", ")),
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "knowledgeBase": {"type": "string", "description": "Name of the KnowledgeBase to search"},
    "query": {"type": "string", "description": "Natural-language search query"},
    "topK": {"type": "integer", "description": "Number of chunks to return (default 5)"}
  },
  "required": ["knowledgeBase", "query"]
}`),
		})
		if len(directIngestKBs) > 0 {
			tools = append(tools, mcpToolSpec{
				Name:        mcpToolRAGIngest,
				Description: fmt.Sprintf("Ingest new documents into a KnowledgeBase (chunk, embed, upsert). Writable knowledgeBases: %s.", strings.Join(directIngestKBs, ", ")),
				InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "knowledgeBase": {"type": "string", "description": "Name of the KnowledgeBase to ingest into"},
    "documents": {
      "type": "array",
      "description": "Documents to ingest",
      "items": {
        "type": "object",
        "properties": {
          "id": {"type": "string", "description": "Optional stable document ID"},
          "content": {"type": "string", "description": "Document text content"},
          "metadata": {"type": "object", "additionalProperties": {"type": "string"}}
        },
        "required": ["content"]
      }
    }
  },
  "required": ["knowledgeBase", "documents"]
}`),
			})
		}
	}
	if r.cfg.Hindsight.Enabled && r.cfg.Hindsight.URL != "" {
		tools = append(tools,
			mcpToolSpec{
				Name:        mcpToolMemoryRecall,
				Description: "Recall relevant memories from this agent's scoped Hindsight memory bank.",
				InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "query": {"type": "string", "description": "Query describing what memories to recall"},
    "max_tokens": {"type": "integer", "description": "Optional max token budget for recalled memories"},
    "budget": {"type": "integer", "description": "Optional max number of memories to return (capped at 20)"}
  },
  "required": ["query"]
}`),
			},
			mcpToolSpec{
				Name:        mcpToolMemoryRetain,
				Description: "Store a high-signal fact, decision, or lesson into this agent's scoped Hindsight memory bank.",
				InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "content": {"type": "string", "description": "Memory text to retain (capped at 16 KiB)"},
    "context": {"type": "string", "description": "Optional short context label for the retained memory"}
  },
  "required": ["content"]
}`),
			},
			mcpToolSpec{
				Name:        mcpToolMemoryReflect,
				Description: "Synthesize a contextual answer from this agent's Hindsight memory bank (facts, experiences, observations, mental models).",
				InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "query": {"type": "string", "description": "Question to synthesize from memory"},
    "budget": {"type": "string", "enum": ["low", "mid", "high"], "description": "Optional reflection reasoning budget"},
    "max_tokens": {"type": "integer", "description": "Optional maximum response tokens"}
  },
  "required": ["query"]
}`),
			},
		)
	}
	return tools
}

func (r *Router) executeRAGMCPTool(ctx context.Context, toolName string, rawArgs json.RawMessage) (string, bool) {
	if len(r.cfg.KnowledgeBases) == 0 {
		return `{"error": "no knowledgeBases configured for this agent"}`, true
	}
	switch toolName {
	case mcpToolRAGSearch:
		var p struct {
			KnowledgeBase      string `json:"knowledgeBase"`
			KnowledgeBaseSnake string `json:"knowledge_base"`
			Query              string `json:"query"`
			TopK               int    `json:"topK"`
			TopKSnake          int    `json:"top_k"`
		}
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return fmt.Sprintf(`{"error": "invalid arguments: %v"}`, err), true
		}
		kb := p.KnowledgeBase
		if kb == "" {
			kb = p.KnowledgeBaseSnake
		}
		topK := p.TopK
		if topK <= 0 {
			topK = p.TopKSnake
		}
		norm, _ := json.Marshal(map[string]any{
			"knowledgeBase": kb,
			"query":         p.Query,
			"topK":          topK,
		})
		res := r.executeRAGSearch(ctx, string(norm))
		return res, isErrorResult(res)
	case mcpToolRAGIngest:
		var p struct {
			KnowledgeBase      string          `json:"knowledgeBase"`
			KnowledgeBaseSnake string          `json:"knowledge_base"`
			Documents          json.RawMessage `json:"documents"`
		}
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return fmt.Sprintf(`{"error": "invalid arguments: %v"}`, err), true
		}
		kb := p.KnowledgeBase
		if kb == "" {
			kb = p.KnowledgeBaseSnake
		}
		if slices.Contains(r.cfg.ConfirmRequiredKBs, kb) {
			return fmt.Sprintf(`{"error": "knowledgeBase %q requires user-confirmed fix ingestion; direct rag_ingest is disabled"}`, kb), true
		}
		norm, _ := json.Marshal(map[string]any{
			"knowledgeBase": kb,
			"documents":     p.Documents,
		})
		res := r.executeRAGIngest(ctx, string(norm))
		return res, isErrorResult(res)
	default:
		return fmt.Sprintf(`{"error": "unknown RAG tool %q"}`, toolName), true
	}
}

func (r *Router) executeMemoryMCPTool(ctx context.Context, toolName string, rawArgs json.RawMessage) ([]byte, error) {
	if !r.cfg.Hindsight.Enabled || r.cfg.Hindsight.URL == "" {
		return nil, errors.New("hindsight memory is not enabled for this agent")
	}
	switch toolName {
	case mcpToolMemoryRecall:
		return r.executeMemoryRecallMCP(ctx, rawArgs)
	case mcpToolMemoryRetain:
		return r.executeMemoryRetainMCP(ctx, rawArgs)
	case mcpToolMemoryReflect:
		return r.executeMemoryReflectMCP(ctx, rawArgs)
	default:
		return nil, fmt.Errorf("unknown memory tool %q", toolName)
	}
}

func (r *Router) executeMemoryRecallMCP(ctx context.Context, rawArgs json.RawMessage) ([]byte, error) {
	var p struct {
		Query          string `json:"query"`
		MaxTokens      int32  `json:"maxTokens"`
		MaxTokensSnake int32  `json:"max_tokens"`
		Budget         int    `json:"budget"`
	}
	if err := json.Unmarshal(rawArgs, &p); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if strings.TrimSpace(p.Query) == "" {
		return nil, errors.New("query is required")
	}
	maxTokens := p.MaxTokens
	if maxTokens <= 0 {
		maxTokens = p.MaxTokensSnake
	}
	if maxTokens <= 0 {
		maxTokens = int32(r.cfg.Hindsight.RecallMaxTokens)
	}
	budget := p.Budget
	if budget <= 0 {
		budget = r.cfg.Hindsight.RecallBudget
	}
	if budget > 20 {
		budget = 20
	}
	recallCtx, cancel := context.WithTimeout(ctx, r.hindsightRecallTimeout())
	defer cancel()
	bankID := r.hindsightBankID()
	texts, elapsed, outcome, err := newMemoryClient(r.cfg.Hindsight).Recall(recallCtx, bankID, p.Query, maxTokens, budget)
	if r.cfg.TenantID != "" && (err != nil || len(texts) == 0) && recallCtx.Err() == nil {
		if ltexts, lelapsed, loutcome, lerr := newMemoryClient(r.cfg.Hindsight).Recall(recallCtx, r.legacyHindsightBankID(), p.Query, maxTokens, budget); lerr == nil && len(ltexts) > 0 {
			texts, elapsed, outcome, err = ltexts, elapsed+lelapsed, loutcome, nil
		}
	}
	r.metrics.RecordHindsightOp(hindsightOpRecall, hindsightBoundaryMCP, outcome, elapsed)
	if err != nil {
		r.emitHindsightTraceEventDetail(hindsightOpRecall, bankID, hindsightBoundaryMCP, "", outcome, elapsed, 0, err.Error())
		return nil, err
	}
	sanitized := make([]string, 0, len(texts))
	for _, t := range texts {
		sanitized = append(sanitized, stripInjectionPatterns(t))
	}
	r.emitHindsightTraceEventDetail(hindsightOpRecall, bankID, hindsightBoundaryMCP, "", outcome, elapsed, len(sanitized), "")
	return json.Marshal(map[string]any{
		"bankId": bankID,
		"items":  sanitized,
		"count":  len(sanitized),
	})
}

func (r *Router) executeMemoryRetainMCP(ctx context.Context, rawArgs json.RawMessage) ([]byte, error) {
	var p struct {
		Content string `json:"content"`
		Context string `json:"context"`
	}
	if err := json.Unmarshal(rawArgs, &p); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if strings.TrimSpace(p.Content) == "" {
		return nil, errors.New("content is required")
	}
	bankID := r.hindsightRetainBankID()
	seq := r.hindsightMCPSeq.Add(1)
	retainCtx, cancel := context.WithTimeout(ctx, r.hindsightRetainTimeout())
	defer cancel()

	_, _ = r.ensureHindsightBankOnceForID(retainCtx, bankID)
	req := r.buildRetainRequest(r.cfg.RunName, bankID, hindsightBoundaryMCP, seq, p.Content)
	if strings.TrimSpace(p.Context) != "" {
		req.Context = strings.TrimSpace(p.Context)
	}
	docID, elapsed, outcome, err := newMemoryClient(r.cfg.Hindsight).Retain(retainCtx, req)
	r.metrics.RecordHindsightOp(hindsightOpRetain, hindsightBoundaryMCP, outcome, elapsed)
	if err != nil {
		r.emitHindsightTraceEventDetail(hindsightOpRetain, bankID, hindsightBoundaryMCP, docID, outcome, elapsed, 0, err.Error())
		if ob := r.hindsightOutbox(); ob != nil {
			if queued, qErr := ob.Enqueue(ctx, r.cfg.Hindsight.URL, req, err); qErr == nil && queued {
				return json.Marshal(map[string]any{
					"bankId":     bankID,
					"documentId": req.DocumentID,
					"status":     "queued",
				})
			}
		}
		return nil, err
	}
	r.emitHindsightTraceEventDetail(hindsightOpRetain, bankID, hindsightBoundaryMCP, docID, outcome, elapsed, 1, "")
	return json.Marshal(map[string]any{
		"bankId":     bankID,
		"documentId": docID,
		"status":     "retained",
	})
}

func (r *Router) executeMemoryReflectMCP(ctx context.Context, rawArgs json.RawMessage) ([]byte, error) {
	var p struct {
		Query          string `json:"query"`
		Budget         string `json:"budget"`
		MaxTokens      int32  `json:"maxTokens"`
		MaxTokensSnake int32  `json:"max_tokens"`
	}
	if err := json.Unmarshal(rawArgs, &p); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if strings.TrimSpace(p.Query) == "" {
		return nil, errors.New("query is required")
	}
	maxTokens := p.MaxTokens
	if maxTokens <= 0 {
		maxTokens = p.MaxTokensSnake
	}
	bankID, text, err := r.hindsightReflect(ctx, p.Query, p.Budget, maxTokens)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{
		"bankId": bankID,
		"text":   text,
	})
}

// ---- Shared board operation dispatch (used by MCP + built-in LLM tools) ----

// flexShareHistory accepts either a string ("none", "all", "from_seq") or a
// JSON boolean (true -> "all", false -> "none").
type flexShareHistory string

func (f *flexShareHistory) UnmarshalJSON(data []byte) error {
	var b bool
	if err := json.Unmarshal(data, &b); err == nil {
		if b {
			*f = boardShareHistoryAll
		} else {
			*f = boardShareHistoryNone
		}
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return fmt.Errorf("share_history must be a string or boolean")
	}
	*f = flexShareHistory(s)
	return nil
}

func (r *Router) executeBoardToolJSON(ctx context.Context, toolName string, rawArgs json.RawMessage) ([]byte, error) {
	bc := r.BoardClient()
	if bc == nil {
		return nil, errors.New("agent boards are not configured on this model-router")
	}
	if len(rawArgs) == 0 {
		rawArgs = json.RawMessage(`{}`)
	}

	var res any
	var err error
	switch strings.TrimPrefix(toolName, "_") {
	case mcpToolBoardCreate:
		res, err = execToolBoardCreate(ctx, bc, rawArgs)
	case mcpToolBoardList:
		res, err = execToolBoardList(ctx, bc, rawArgs)
	case mcpToolBoardRead:
		res, err = execToolBoardRead(ctx, bc, rawArgs)
	case mcpToolBoardPost:
		res, err = execToolBoardPost(ctx, bc, rawArgs)
	case mcpToolBoardInvite:
		res, err = execToolBoardInvite(ctx, bc, rawArgs)
	case mcpToolBoardClose:
		res, err = execToolBoardClose(ctx, bc, rawArgs)
	case mcpToolArtifactPut:
		res, err = execToolArtifactPut(ctx, bc, rawArgs)
	case mcpToolArtifactGet:
		res, err = execToolArtifactGet(ctx, bc, rawArgs)
	case mcpToolArtifactList:
		res, err = execToolArtifactList(ctx, bc, rawArgs)
	default:
		return nil, fmt.Errorf("unknown board tool %q", toolName)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(res)
}

func execToolBoardCreate(ctx context.Context, bc *BoardClient, rawArgs json.RawMessage) (any, error) {
	var p struct {
		Name           string   `json:"name"`
		Topic          string   `json:"topic"`
		Kind           string   `json:"kind"`
		Members        []string `json:"members"`
		MaxWakesSnake  int32    `json:"max_wakes"`
		MaxWakesCamel  int32    `json:"maxWakes"`
		BudgetMaxSnake float64  `json:"budget_max_usd"`
		BudgetMaxCamel float64  `json:"budgetMaxUsd"`
	}
	if err := json.Unmarshal(rawArgs, &p); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	maxWakes := p.MaxWakesSnake
	if maxWakes == 0 {
		maxWakes = p.MaxWakesCamel
	}
	budgetMax := p.BudgetMaxSnake
	if budgetMax == 0 {
		budgetMax = p.BudgetMaxCamel
	}
	return bc.CreateBoard(ctx, BoardCreateRequest{
		Name:         p.Name,
		Topic:        p.Topic,
		Kind:         p.Kind,
		Members:      p.Members,
		MaxWakes:     maxWakes,
		BudgetMaxUSD: budgetMax,
	})
}

func execToolBoardList(ctx context.Context, bc *BoardClient, rawArgs json.RawMessage) (any, error) {
	var p struct {
		Status string `json:"status"`
		Limit  int    `json:"limit"`
	}
	if err := json.Unmarshal(rawArgs, &p); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	boards, err := bc.ListBoards(ctx, p.Status, p.Limit)
	if err != nil {
		return nil, err
	}
	return map[string]any{"boards": boards}, nil
}

func execToolBoardRead(ctx context.Context, bc *BoardClient, rawArgs json.RawMessage) (any, error) {
	var p struct {
		BoardIDSnake  string  `json:"board_id"`
		BoardIDCamel  string  `json:"boardId"`
		AfterSeqSnake int64   `json:"after_seq"`
		AfterSeqCamel int64   `json:"afterSeq"`
		Limit         int     `json:"limit"`
		Wait          float64 `json:"wait"`
	}
	if err := json.Unmarshal(rawArgs, &p); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	afterSeq := p.AfterSeqSnake
	if afterSeq == 0 {
		afterSeq = p.AfterSeqCamel
	}
	return bc.ReadMessages(ctx, BoardReadRequest{
		BoardID:     firstNonEmpty(p.BoardIDSnake, p.BoardIDCamel),
		AfterSeq:    afterSeq,
		Limit:       p.Limit,
		WaitSeconds: p.Wait,
	})
}

func execToolBoardPost(ctx context.Context, bc *BoardClient, rawArgs json.RawMessage) (any, error) {
	var p struct {
		BoardIDSnake string                    `json:"board_id"`
		BoardIDCamel string                    `json:"boardId"`
		Body         string                    `json:"body"`
		Content      string                    `json:"content"`
		To           []string                  `json:"to"`
		Artifacts    []boardcrypto.ArtifactRef `json:"artifacts"`
		Wake         *bool                     `json:"wake"`
	}
	if err := json.Unmarshal(rawArgs, &p); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	return bc.PostMessage(ctx, BoardPostRequest{
		BoardID:   firstNonEmpty(p.BoardIDSnake, p.BoardIDCamel),
		Body:      firstNonEmpty(p.Body, p.Content),
		To:        p.To,
		Artifacts: p.Artifacts,
		Wake:      p.Wake,
	})
}

func execToolBoardInvite(ctx context.Context, bc *BoardClient, rawArgs json.RawMessage) (any, error) {
	var p struct {
		BoardIDSnake      string           `json:"board_id"`
		BoardIDCamel      string           `json:"boardId"`
		Agent             string           `json:"agent"`
		Role              string           `json:"role"`
		ShareHistorySnake flexShareHistory `json:"share_history"`
		ShareHistoryCamel flexShareHistory `json:"shareHistory"`
		FromSeqSnake      int64            `json:"from_seq"`
		FromSeqCamel      int64            `json:"fromSeq"`
	}
	if err := json.Unmarshal(rawArgs, &p); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	fromSeq := p.FromSeqSnake
	if fromSeq == 0 {
		fromSeq = p.FromSeqCamel
	}
	return bc.InviteMember(ctx, BoardInviteRequest{
		BoardID:      firstNonEmpty(p.BoardIDSnake, p.BoardIDCamel),
		Agent:        p.Agent,
		Role:         p.Role,
		ShareHistory: firstNonEmpty(string(p.ShareHistorySnake), string(p.ShareHistoryCamel)),
		FromSeq:      fromSeq,
	})
}

func execToolBoardClose(ctx context.Context, bc *BoardClient, rawArgs json.RawMessage) (any, error) {
	var p struct {
		BoardIDSnake string `json:"board_id"`
		BoardIDCamel string `json:"boardId"`
	}
	if err := json.Unmarshal(rawArgs, &p); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	return bc.CloseBoard(ctx, firstNonEmpty(p.BoardIDSnake, p.BoardIDCamel))
}

func execToolArtifactPut(ctx context.Context, bc *BoardClient, rawArgs json.RawMessage) (any, error) {
	var p struct {
		BoardIDSnake     string   `json:"board_id"`
		BoardIDCamel     string   `json:"boardId"`
		Name             string   `json:"name"`
		Content          string   `json:"content"`
		ContentTypeSnake string   `json:"content_type"`
		ContentTypeCamel string   `json:"contentType"`
		Encoding         string   `json:"encoding"`
		To               []string `json:"to"`
		MsgIDSnake       string   `json:"msg_id"`
		MsgIDCamel       string   `json:"msgId"`
	}
	if err := json.Unmarshal(rawArgs, &p); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	contentBytes, err := decodeArtifactContent(p.Content, p.Encoding)
	if err != nil {
		return nil, err
	}
	return bc.PutArtifact(ctx, ArtifactPutRequest{
		BoardID:     firstNonEmpty(p.BoardIDSnake, p.BoardIDCamel),
		Name:        p.Name,
		Content:     contentBytes,
		ContentType: firstNonEmpty(p.ContentTypeSnake, p.ContentTypeCamel),
		To:          p.To,
		MsgID:       firstNonEmpty(p.MsgIDSnake, p.MsgIDCamel),
	})
}

func execToolArtifactGet(ctx context.Context, bc *BoardClient, rawArgs json.RawMessage) (any, error) {
	var p struct {
		BoardIDSnake string `json:"board_id"`
		BoardIDCamel string `json:"boardId"`
		Name         string `json:"name"`
		Version      int32  `json:"version"`
	}
	if err := json.Unmarshal(rawArgs, &p); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	return bc.GetArtifact(ctx, firstNonEmpty(p.BoardIDSnake, p.BoardIDCamel), p.Name, p.Version)
}

func execToolArtifactList(ctx context.Context, bc *BoardClient, rawArgs json.RawMessage) (any, error) {
	var p struct {
		BoardIDSnake string `json:"board_id"`
		BoardIDCamel string `json:"boardId"`
	}
	if err := json.Unmarshal(rawArgs, &p); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	boardID := firstNonEmpty(p.BoardIDSnake, p.BoardIDCamel)
	arts, err := bc.ListArtifacts(ctx, boardID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"boardId": boardID, "artifacts": arts}, nil
}

func decodeArtifactContent(content, encoding string) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", boardEncodingUTF8, "utf8", "text":
		return []byte(content), nil
	case boardEncodingBase64:
		b, err := base64.StdEncoding.DecodeString(content)
		if err != nil {
			return nil, fmt.Errorf("decoding base64 artifact content: %w", err)
		}
		return b, nil
	default:
		return nil, fmt.Errorf("unsupported artifact encoding %q (use utf-8 or base64)", encoding)
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// ---- Built-in LLM tool dispatch helpers (called from Router.dispatchToolCall) ----

func (r *Router) executeBoardBuiltin(ctx context.Context, toolName, args string) string {
	cleanName := strings.TrimPrefix(toolName, "_")
	if trip := r.recordBoardCall(cleanName); trip != nil {
		out, _ := json.Marshal(map[string]string{"error": "safeguard: " + trip.Reason})
		return string(out)
	}
	out, err := r.executeBoardToolJSON(ctx, cleanName, json.RawMessage(args))
	if err != nil {
		errJSON, _ := json.Marshal(map[string]string{"error": err.Error()})
		return string(errJSON)
	}
	return string(out)
}

// executeBoardRead runs _board_read on a dedicated deadline derived from the
// requested long-poll wait (up to 25s + buffer), exempting it from the shorter
// generic toolTimeout.
func (r *Router) executeBoardRead(ctx context.Context, args string) string {
	var p struct {
		Wait float64 `json:"wait"`
	}
	_ = json.Unmarshal([]byte(args), &p)

	waitSec := p.Wait
	if waitSec < 0 {
		waitSec = 0
	}
	if waitSec > boardMaxWaitSeconds {
		waitSec = boardMaxWaitSeconds
	}
	deadline := max(time.Duration(waitSec*float64(time.Second))+boardLongPollBuffer, boardDefaultHTTPTimeout)
	readCtx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	return r.executeBoardBuiltin(readCtx, mcpToolBoardRead, args)
}

// ---- /v1/boards/* REST Facade for sandboxed harnesses & scripts ----

// HandleBoards serves the plaintext-facing /v1/boards/* REST facade on :8080.
// All cryptography (ML-DSA-87 signing, HPKE wrapping with mandatory active
// tenant audit key, signature/cert verification, DEK re-wrapping) runs inside
// model-router's BoardClient; private keys and SA tokens never leave this sidecar.
func (r *Router) HandleBoards(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !r.authorizeBoardRequest(w, req) {
		return
	}
	bc := r.BoardClient()
	if bc == nil {
		writeRESTBoardError(w, http.StatusServiceUnavailable, "agent boards are not configured")
		return
	}

	trimmed := strings.TrimPrefix(req.URL.Path, "/v1/boards")
	trimmed = strings.TrimPrefix(trimmed, "/")
	if trimmed == "" {
		switch req.Method {
		case http.MethodPost:
			r.restCreateBoard(w, req, bc)
		case http.MethodGet:
			r.restListBoards(w, req, bc)
		default:
			writeRESTBoardError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}

	parts := strings.Split(trimmed, "/")
	boardID := parts[0]
	if boardID == "" {
		writeRESTBoardError(w, http.StatusBadRequest, "board ID is required")
		return
	}
	if len(parts) == 1 {
		if req.Method == http.MethodGet {
			r.restGetBoard(w, req, bc, boardID)
			return
		}
		writeRESTBoardError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	switch parts[1] {
	case "messages":
		if len(parts) != 2 {
			writeRESTBoardError(w, http.StatusNotFound, "not found")
			return
		}
		switch req.Method {
		case http.MethodGet:
			r.restReadMessages(w, req, bc, boardID)
		case http.MethodPost:
			r.restPostMessage(w, req, bc, boardID)
		default:
			writeRESTBoardError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	case "invite":
		if len(parts) == 2 && req.Method == http.MethodPost {
			r.restInviteMember(w, req, bc, boardID)
			return
		}
		writeRESTBoardError(w, http.StatusNotFound, "not found")
	case "close":
		if len(parts) == 2 && req.Method == http.MethodPost {
			r.restCloseBoard(w, req, bc, boardID)
			return
		}
		writeRESTBoardError(w, http.StatusNotFound, "not found")
	case "artifacts":
		r.restHandleArtifacts(w, req, bc, boardID, parts[2:])
	default:
		writeRESTBoardError(w, http.StatusNotFound, "not found")
	}
}

func (r *Router) checkRESTBoardSafeguard(w http.ResponseWriter, op string) bool {
	if trip := r.recordBoardCall(op); trip != nil {
		writeRESTBoardError(w, http.StatusGone, "run halted by safeguard: "+trip.Reason)
		return false
	}
	return true
}

func (r *Router) restCreateBoard(w http.ResponseWriter, req *http.Request, bc *BoardClient) {
	if !r.checkRESTBoardSafeguard(w, mcpToolBoardCreate) {
		return
	}
	raw, err := readRESTBody(req)
	if err != nil {
		writeRESTBoardError(w, http.StatusBadRequest, err.Error())
		return
	}
	var p struct {
		Name           string   `json:"name"`
		Topic          string   `json:"topic"`
		Kind           string   `json:"kind"`
		Members        []string `json:"members"`
		MaxWakesSnake  int32    `json:"max_wakes"`
		MaxWakesCamel  int32    `json:"maxWakes"`
		BudgetMaxSnake float64  `json:"budget_max_usd"`
		BudgetMaxCamel float64  `json:"budgetMaxUsd"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		writeRESTBoardError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	maxWakes := p.MaxWakesCamel
	if maxWakes == 0 {
		maxWakes = p.MaxWakesSnake
	}
	budgetMax := p.BudgetMaxCamel
	if budgetMax == 0 {
		budgetMax = p.BudgetMaxSnake
	}
	out, err := bc.CreateBoard(req.Context(), BoardCreateRequest{
		Name:         p.Name,
		Topic:        p.Topic,
		Kind:         p.Kind,
		Members:      p.Members,
		MaxWakes:     maxWakes,
		BudgetMaxUSD: budgetMax,
	})
	if err != nil {
		writeBoardClientErr(w, err)
		return
	}
	writeRESTBoardJSON(w, http.StatusCreated, out)
}

func (r *Router) restListBoards(w http.ResponseWriter, req *http.Request, bc *BoardClient) {
	if !r.checkRESTBoardSafeguard(w, mcpToolBoardList) {
		return
	}
	limit := 0
	if raw := req.URL.Query().Get("limit"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			writeRESTBoardError(w, http.StatusBadRequest, "invalid limit")
			return
		}
		limit = v
	}
	boards, err := bc.ListBoards(req.Context(), req.URL.Query().Get("status"), limit)
	if err != nil {
		writeBoardClientErr(w, err)
		return
	}
	writeRESTBoardJSON(w, http.StatusOK, map[string]any{"boards": boards})
}

func (r *Router) restGetBoard(w http.ResponseWriter, req *http.Request, bc *BoardClient, boardID string) {
	if !r.checkRESTBoardSafeguard(w, "board_get") {
		return
	}
	out, err := bc.GetBoard(req.Context(), boardID)
	if err != nil {
		writeBoardClientErr(w, err)
		return
	}
	writeRESTBoardJSON(w, http.StatusOK, out)
}

func (r *Router) restReadMessages(w http.ResponseWriter, req *http.Request, bc *BoardClient, boardID string) {
	if !r.checkRESTBoardSafeguard(w, mcpToolBoardRead) {
		return
	}
	var afterSeq int64
	if raw := req.URL.Query().Get("after_seq"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			writeRESTBoardError(w, http.StatusBadRequest, "invalid after_seq")
			return
		}
		afterSeq = v
	}
	var limit int
	if raw := req.URL.Query().Get("limit"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			writeRESTBoardError(w, http.StatusBadRequest, "invalid limit")
			return
		}
		limit = v
	}
	var waitSec float64
	if raw := req.URL.Query().Get("wait"); raw != "" {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || v < 0 {
			writeRESTBoardError(w, http.StatusBadRequest, "invalid wait")
			return
		}
		waitSec = v
	}
	out, err := bc.ReadMessages(req.Context(), BoardReadRequest{
		BoardID:     boardID,
		AfterSeq:    afterSeq,
		Limit:       limit,
		WaitSeconds: waitSec,
	})
	if err != nil {
		writeBoardClientErr(w, err)
		return
	}
	writeRESTBoardJSON(w, http.StatusOK, out)
}

func (r *Router) restPostMessage(w http.ResponseWriter, req *http.Request, bc *BoardClient, boardID string) {
	if !r.checkRESTBoardSafeguard(w, mcpToolBoardPost) {
		return
	}
	raw, err := readRESTBody(req)
	if err != nil {
		writeRESTBoardError(w, http.StatusBadRequest, err.Error())
		return
	}
	var p struct {
		Body      string                    `json:"body"`
		Content   string                    `json:"content"`
		To        []string                  `json:"to"`
		Artifacts []boardcrypto.ArtifactRef `json:"artifacts"`
		Wake      *bool                     `json:"wake"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		writeRESTBoardError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	body := p.Body
	if body == "" {
		body = p.Content
	}
	out, err := bc.PostMessage(req.Context(), BoardPostRequest{
		BoardID:   boardID,
		Body:      body,
		To:        p.To,
		Artifacts: p.Artifacts,
		Wake:      p.Wake,
	})
	if err != nil {
		writeBoardClientErr(w, err)
		return
	}
	writeRESTBoardJSON(w, http.StatusCreated, out)
}

func (r *Router) restInviteMember(w http.ResponseWriter, req *http.Request, bc *BoardClient, boardID string) {
	if !r.checkRESTBoardSafeguard(w, mcpToolBoardInvite) {
		return
	}
	raw, err := readRESTBody(req)
	if err != nil {
		writeRESTBoardError(w, http.StatusBadRequest, err.Error())
		return
	}
	var p struct {
		Agent             string           `json:"agent"`
		Role              string           `json:"role"`
		ShareHistorySnake flexShareHistory `json:"share_history"`
		ShareHistoryCamel flexShareHistory `json:"shareHistory"`
		FromSeqSnake      int64            `json:"from_seq"`
		FromSeqCamel      int64            `json:"fromSeq"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		writeRESTBoardError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	shareHistory := string(p.ShareHistoryCamel)
	if shareHistory == "" {
		shareHistory = string(p.ShareHistorySnake)
	}
	fromSeq := p.FromSeqCamel
	if fromSeq == 0 {
		fromSeq = p.FromSeqSnake
	}
	out, err := bc.InviteMember(req.Context(), BoardInviteRequest{
		BoardID:      boardID,
		Agent:        p.Agent,
		Role:         p.Role,
		ShareHistory: shareHistory,
		FromSeq:      fromSeq,
	})
	if err != nil {
		writeBoardClientErr(w, err)
		return
	}
	writeRESTBoardJSON(w, http.StatusOK, out)
}

func (r *Router) restCloseBoard(w http.ResponseWriter, req *http.Request, bc *BoardClient, boardID string) {
	if !r.checkRESTBoardSafeguard(w, mcpToolBoardClose) {
		return
	}
	out, err := bc.CloseBoard(req.Context(), boardID)
	if err != nil {
		writeBoardClientErr(w, err)
		return
	}
	writeRESTBoardJSON(w, http.StatusOK, out)
}

func (r *Router) restHandleArtifacts(w http.ResponseWriter, req *http.Request, bc *BoardClient, boardID string, tail []string) {
	switch len(tail) {
	case 0:
		switch req.Method {
		case http.MethodGet:
			if !r.checkRESTBoardSafeguard(w, mcpToolArtifactList) {
				return
			}
			arts, err := bc.ListArtifacts(req.Context(), boardID)
			if err != nil {
				writeBoardClientErr(w, err)
				return
			}
			writeRESTBoardJSON(w, http.StatusOK, map[string]any{"boardId": boardID, "artifacts": arts})
		case http.MethodPost:
			if !r.checkRESTBoardSafeguard(w, mcpToolArtifactPut) {
				return
			}
			raw, err := readRESTBody(req)
			if err != nil {
				writeRESTBoardError(w, http.StatusBadRequest, err.Error())
				return
			}
			var p struct {
				Name             string   `json:"name"`
				Content          string   `json:"content"`
				ContentTypeSnake string   `json:"content_type"`
				ContentTypeCamel string   `json:"contentType"`
				Encoding         string   `json:"encoding"`
				To               []string `json:"to"`
				MsgIDSnake       string   `json:"msg_id"`
				MsgIDCamel       string   `json:"msgId"`
			}
			if err := json.Unmarshal(raw, &p); err != nil {
				writeRESTBoardError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
				return
			}
			contentBytes, decErr := decodeArtifactContent(p.Content, p.Encoding)
			if decErr != nil {
				writeRESTBoardError(w, http.StatusBadRequest, decErr.Error())
				return
			}
			out, err := bc.PutArtifact(req.Context(), ArtifactPutRequest{
				BoardID:     boardID,
				Name:        p.Name,
				Content:     contentBytes,
				ContentType: firstNonEmpty(p.ContentTypeCamel, p.ContentTypeSnake),
				To:          p.To,
				MsgID:       firstNonEmpty(p.MsgIDCamel, p.MsgIDSnake),
			})
			if err != nil {
				writeBoardClientErr(w, err)
				return
			}
			writeRESTBoardJSON(w, http.StatusCreated, out)
		default:
			writeRESTBoardError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	case 1:
		if tail[0] == "" || req.Method != http.MethodGet {
			writeRESTBoardError(w, http.StatusNotFound, "not found")
			return
		}
		if !r.checkRESTBoardSafeguard(w, mcpToolArtifactGet) {
			return
		}
		var ver int32
		if raw := req.URL.Query().Get("version"); raw != "" {
			v, err := strconv.ParseInt(raw, 10, 32)
			if err != nil || v < 0 {
				writeRESTBoardError(w, http.StatusBadRequest, "invalid version")
				return
			}
			ver = int32(v)
		}
		out, err := bc.GetArtifact(req.Context(), boardID, tail[0], ver)
		if err != nil {
			writeBoardClientErr(w, err)
			return
		}
		writeRESTBoardJSON(w, http.StatusOK, out)
	default:
		writeRESTBoardError(w, http.StatusNotFound, "not found")
	}
}

func readRESTBody(req *http.Request) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(req.Body, restMaxBoardRequestBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading request body: %w", err)
	}
	if len(data) > restMaxBoardRequestBytes {
		return nil, errors.New("request body too large")
	}
	return data, nil
}

func writeRESTBoardJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeRESTBoardError(w http.ResponseWriter, status int, msg string) {
	writeRESTBoardJSON(w, status, map[string]string{"error": msg})
}

func writeBoardClientErr(w http.ResponseWriter, err error) {
	var apiErr *BoardAPIError
	if errors.As(err, &apiErr) {
		writeRESTBoardError(w, apiErr.StatusCode, apiErr.Message)
		return
	}
	if errors.Is(err, boardcrypto.ErrVerifyFailed) {
		writeRESTBoardError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeRESTBoardError(w, http.StatusBadRequest, err.Error())
}

// authorizeBoardRequest admits a request to /mcp or /v1/boards only with a
// bearer the operator confirms is this run's agent's: the router's Service is
// reachable over the network, and these routes act with the agent's board keys.
func (r *Router) authorizeBoardRequest(w http.ResponseWriter, req *http.Request) bool {
	if r.cfg == nil || r.cfg.AgentSAName == "" {
		return true // local dev: no agent identity to check against
	}
	token := ExtractBearerToken(req)
	if token == "" {
		unauthorizedBoardRequest(w)
		return false
	}
	bc := r.BoardClient()
	if bc == nil {
		return true // boards are off: the handlers expose nothing
	}
	err := bc.VerifyCaller(req.Context(), token)
	if err == nil {
		return true
	}
	var apiErr *BoardAPIError
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case http.StatusUnauthorized:
			unauthorizedBoardRequest(w)
			return false
		case http.StatusForbidden:
			http.Error(w, apiErr.Message, http.StatusForbidden)
			return false
		}
	}
	slog.Warn("could not verify a board caller with the operator", "run", r.cfg.RunName, "err", err)
	http.Error(w, "agent boards are unavailable", http.StatusServiceUnavailable)
	return false
}

func unauthorizedBoardRequest(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="agentorca-router"`)
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}
