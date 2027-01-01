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

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ----------------------------------------------------------------------------
// OpenAI streaming schema (chat.completion.chunk) parsing
// ----------------------------------------------------------------------------

// openaiToolCall is one (possibly partial) OpenAI tool-call delta. OpenAI
// streams tool calls as incremental fragments keyed by Index; fragments with
// the same Index are merged (arguments concatenated) — mirroring
// mergeToolCallDeltas in internal/router/stream.go.
type openaiToolCall struct {
	Index     int
	ID        string
	Name      string
	Arguments string
}

// openaiChunk is one parsed OpenAI streaming payload, normalized for
// translation into ACP session updates.
type openaiChunk struct {
	// Done is set for the terminal "[DONE]" sentinel.
	Done bool
	// Content is the assistant text delta (choices[].delta.content).
	Content string
	// Reasoning is the extended-thinking delta (choices[].delta.reasoning),
	// emitted by o-series models and thinking proxies.
	Reasoning string
	// ToolCalls are the tool-call deltas (choices[].delta.tool_calls).
	ToolCalls []openaiToolCall
	// FinishReason is the non-empty finish_reason of the turn, if any.
	FinishReason string
}

// parseOpenAIChunk parses one SSE data payload from an OpenAI-format stream:
// either a chat.completion.chunk JSON object (as emitted by internal/router's
// streaming proxy and by OpenAI-schema agents like pkg/go/openai-reference) or
// the terminal "[DONE]" sentinel. It returns ok=false when the payload is not
// an OpenAI chunk (e.g. ACP-format event data), so callers can fall through.
func parseOpenAIChunk(data string) (openaiChunk, bool) {
	if strings.TrimSpace(data) == "[DONE]" {
		return openaiChunk{Done: true}, true
	}
	var chunk struct {
		Choices []struct {
			Index int `json:"index"`
			Delta struct {
				Role      string `json:"role"`
				Content   string `json:"content"`
				Reasoning string `json:"reasoning"`
				ToolCalls []struct {
					Index    int    `json:"index"`
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(data), &chunk); err != nil || len(chunk.Choices) == 0 {
		return openaiChunk{}, false
	}
	var out openaiChunk
	for _, choice := range chunk.Choices {
		out.Content += choice.Delta.Content
		out.Reasoning += choice.Delta.Reasoning
		for _, tc := range choice.Delta.ToolCalls {
			out.ToolCalls = append(out.ToolCalls, openaiToolCall{
				Index:     tc.Index,
				ID:        tc.ID,
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			})
		}
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			out.FinishReason = *choice.FinishReason
		}
	}
	return out, true
}

// sseField splits an SSE line into its field name and value per the SSE spec:
// "field: value" or "field:value" (a single optional space after the colon is
// part of the separator, not the value). ok=false for lines without a colon.
func sseField(line string) (field, value string, ok bool) {
	before, after, ok0 := strings.Cut(line, ":")
	if !ok0 {
		return "", "", false
	}
	return before, strings.TrimPrefix(after, " "), true
}

// sseDataPayload returns the payload of an SSE "data:" line (with or without
// the optional space). ok=false for non-data lines.
func sseDataPayload(line string) (string, bool) {
	if field, value, ok := sseField(line); ok && field == "data" {
		return value, true
	}
	return "", false
}

// extractOpenAIStreamText extracts the human-readable assistant text and
// reasoning from run output that carries a raw OpenAI SSE stream — "data:"
// lines of chat.completion.chunk payloads terminated by "data: [DONE]". This
// is the shape OpenAI-schema agents (pkg/go/openai-reference) and the
// model-router proxy leave in run output. ok=false when no OpenAI chunks are
// found (plain-text output passes through untouched). When a stream is
// detected only the chunk-extracted content is returned: agents commonly
// interleave duplicate plain-text log lines with the SSE frames.
func extractOpenAIStreamText(output string) (text, reasoning string, ok bool) {
	var content, thinking strings.Builder
	chunks := 0
	for line := range strings.SplitSeq(output, "\n") {
		data, isData := sseDataPayload(line)
		if !isData {
			continue
		}
		chunk, isChunk := parseOpenAIChunk(data)
		if !isChunk {
			continue
		}
		chunks++
		content.WriteString(chunk.Content)
		thinking.WriteString(chunk.Reasoning)
	}
	if chunks == 0 {
		return "", "", false
	}
	return content.String(), thinking.String(), true
}

// This file holds the ACP JSON-RPC wire types that Zed (and other ACP clients)
// send over stdio, the conversions between ACP content blocks and agent-orca's
// ACPMessage part model, and the Client methods that hit agent-orca's ACP HTTP
// surface for run status / event streaming / cancellation.
//
// The ACP protocol types here mirror https://agentclientprotocol.com/protocol/v1/.
// Capability blocks are kept loose (json.RawMessage where the spec is still
// evolving) so a small mismatch doesn't prevent the core prompt flow, which is
// stable.

// ACP run-status string constants — mirrors the server's ACPRunStatus enum
// (internal/apiserver/acp_api.go). Used by the bridge to interpret poll results.
const (
	acpStatusCreated    = "created" //nolint:unused
	acpStatusInProgress = "in-progress"
	acpStatusAwaiting   = "awaiting"
	acpStatusCancelling = "cancelling" //nolint:unused
	acpStatusCancelled  = "cancelled"
	acpStatusCompleted  = "completed"
	acpStatusFailed     = "failed"
)

// ACP JSON-RPC protocol version string used in every message envelope.
const acpJSONRPCVersion = "2.0"

// ACP stop-reason constants returned in session/prompt (PromptResponse)
// results. Per the ACP spec
// (https://agentclientprotocol.com/protocol/v1/prompt-turn#stop-reasons)
// the stopReason field MUST be one of the StopReason enum:
//
//	end_turn | max_tokens | max_turn_requests | refusal | cancelled
//
// agent-orca run statuses that have no direct StopReason equivalent —
// "awaiting" (waiting for the user, e.g. via _clarify) and "failed" — are
// mapped to end_turn. The awaiting state is surfaced to the client via an
// elicitation/create request (see acpMethodElicitationCreate) so the agent can
// ask the user for input and resume, rather than emitting a non-spec
// sessionUpdate value.
const (
	acpStopReasonEndTurn    = "end_turn"
	acpStopReasonUserCancel = "cancelled"

	// The remaining spec values are never produced by the bridge today; they
	// are listed so normalizeStopReason accepts the complete enum.
	acpStopReasonMaxTokens       = "max_tokens"
	acpStopReasonMaxTurnRequests = "max_turn_requests"
	acpStopReasonRefusal         = "refusal"

	// acpPendingAwaiting is an internal sentinel returned by streamRunEvents
	// to signal that the run entered the "awaiting" state.
	// awaitCompletion handles it by asking the user via elicitation/create, then
	// loops. It is never serialized as a stopReason.
	acpPendingAwaiting = "__acp_pending_awaiting__"
)

// ACP JSON-RPC notification method names.
const (
	acpMethodSessionUpdate     = "session/update"
	acpMethodElicitationCreate = "elicitation/create"
)

// ACP v1 agent→client filesystem methods (the fs/* surface the bridge
// forwards to the editor; issue #34). acpMethodFSList is an agent-orca relay
// extension answered by the bridge itself — ACP v1 has no directory-listing
// method to forward to the editor.
const (
	acpMethodFSRead  = "fs/read_text_file"
	acpMethodFSWrite = "fs/write_text_file"
	acpMethodFSList  = "fs/list_dir"
)

// ACP sessionUpdate values emitted by the bridge (see
// https://agentclientprotocol.com/protocol/v1/session-updates).
const (
	acpUpdateMessageChunk = "agent_message_chunk"
	acpUpdateThoughtChunk = "agent_thought_chunk"
	acpUpdatePlan         = "plan"
	acpUpdateToolCall     = "tool_call"
	acpUpdateToolCallUpd  = "tool_call_update"
)

// ACP plan-entry statuses (per the ACP spec) and the priority the bridge uses
// for its run-lifecycle plan entries.
const (
	acpPlanPending    = "pending"
	acpPlanInProgress = "in_progress"
	acpPlanCompleted  = "completed"
	acpPlanPriority   = "medium"
)

// ACP tool-call statuses (per the ACP spec).
const (
	acpToolStatusPending    = "pending"
	acpToolStatusInProgress = "in_progress"
	acpToolStatusFailed     = "failed"
	acpToolStatusCompleted  = "completed"
)

// ACP tool-call kinds (per the ACP spec: "read" | "edit" | "delete" |
// "move" | "search" | "execute" | "think" | "fetch" | "other"). The bridge
// maps the fs tools onto the matching kinds so editors render them properly
// (Zed shows a diff panel for "edit").
const (
	acpToolKindRead    = "read"
	acpToolKindEdit    = "edit"
	acpToolKindFetch   = "fetch"
	acpToolKindOther   = "other"
	acpToolKindExecute = "execute"
)

// ----------------------------------------------------------------------------
// ACP JSON-RPC content blocks (client -> server)
// ----------------------------------------------------------------------------

// acpContentBlock is one element of a session/prompt "prompt" array.
type acpContentBlock struct {
	Type     string `json:"type"` // "text" | "image" | "audio" | "resource_link" | "resource"
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"` // base64 for image/audio
	URI      string `json:"uri,omitempty"`  // content_url / resource uri
	MimeType string `json:"mimeType,omitempty"`
}

// acpPromptParams is the params of a session/prompt request.
type acpPromptParams struct {
	SessionID string            `json:"sessionId"`
	Prompt    []acpContentBlock `json:"prompt"`
}

// acpPromptResponse is the result of a session/prompt request.
type acpPromptResponse struct {
	StopReason string `json:"stopReason"`
}

// acpSessionNewParams is the params of a session/new request. Cwd is the
// workspace directory the editor opened the session in — for ACP v1 it is a
// required field; the bridge uses it as the primary filesystem root for the
// fs/* relay (issue #34).
type acpSessionNewParams struct {
	SessionID    string `json:"sessionId,omitempty"`
	Instructions string `json:"instructions,omitempty"`
	Cwd          string `json:"cwd,omitempty"`
}

// acpSessionNewResponse is the result of a session/new request.
type acpSessionNewResponse struct {
	SessionID string `json:"sessionId"`
	// A routed bridge offers the thread's choice of agent, in both forms.
	ConfigOptions []acpConfigOption `json:"configOptions,omitempty"`
	Modes         *acpModeState     `json:"modes,omitempty"`
}

// acpInitializeParams is the params of an initialize request.
type acpInitializeParams struct {
	ProtocolVersion    uint16          `json:"protocolVersion"`
	ClientInfo         json.RawMessage `json:"clientInfo,omitempty"`
	ClientCapabilities json.RawMessage `json:"clientCapabilities,omitempty"`
}

// acpInitializeResponse negotiates the connection and advertises capabilities.
// Field names follow ACP v1 (agentCapabilities / agentInfo / authMethods).
// ProtocolVersion is a uint16 per the ACP spec — a single integer identifying a
// MAJOR protocol version (currently 1), NOT a semver string.
type acpInitializeResponse struct {
	ProtocolVersion   uint16            `json:"protocolVersion"`
	AgentCapabilities acpAgentCaps      `json:"agentCapabilities"`
	AgentInfo         acpImplementation `json:"agentInfo,omitempty"`
	AuthMethods       []any             `json:"authMethods,omitempty"` // empty => pre-authenticated
}

type acpAgentCaps struct {
	LoadSession         bool           `json:"loadSession"`
	PromptCapabilities  acpPromptCaps  `json:"promptCapabilities"`
	MCPCapabilities     acpMCPCaps     `json:"mcpCapabilities"`
	FS                  acpFSCaps      `json:"fs"`
	SessionCapabilities map[string]any `json:"sessionCapabilities"`
	Auth                map[string]any `json:"auth"`
}

type acpPromptCaps struct {
	Image           bool `json:"image"`
	Audio           bool `json:"audio"`
	EmbeddedContext bool `json:"embeddedContext"`
}

type acpMCPCaps struct {
	HTTP bool `json:"http"`
	SSE  bool `json:"sse"`
}

type acpImplementation struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// acpUpdateParams is a server->client session/update notification. Update is
// either an acpUpdate (message/thought/plan updates) or an acpToolCallUpdate.
type acpUpdateParams struct {
	SessionID string `json:"sessionId"`
	Update    any    `json:"update"`
}

type acpUpdate struct {
	SessionUpdate string           `json:"sessionUpdate"` // "plan" | "agent_message_chunk" | "tool_call" | ...
	MessageID     string           `json:"messageId,omitempty"`
	Content       *acpContentBlock `json:"content,omitempty"`
	PlanEntries   []acpPlanEntry   `json:"entries,omitempty"` // used when SessionUpdate == "plan"
}

// acpPlanEntry struct {
type acpPlanEntry struct {
	Content  string `json:"content"`
	Priority string `json:"priority,omitempty"` // "low" | "medium" | "high"
	Status   string `json:"status,omitempty"`   // "pending" | "in_progress" | "completed"
}

// acpToolCallUpdate is the session/update payload for the "tool_call" and
// "tool_call_update" sessionUpdate values. Tool calls carry a distinct shape
// from message chunks: a toolCallId, title, kind, status and a content-block
// array rather than a single content block.
// acpToolCallContent is one entry of a tool call's content list (ACP v1
// ToolCallContent: discriminated by "type" — "content" wraps a ContentBlock,
// "diff" and "terminal" carry their own payloads). A bare ContentBlock
// ("type":"text") in this list is rejected by strict clients (Zed) with
// "unknown variant" and silently dropped.
type acpToolCallContent struct {
	Type    string           `json:"type"`
	Content *acpContentBlock `json:"content,omitempty"`
	// diff variant (issue #40): the before/after of a file edit the tool call
	// performed. OldText omitted means the file is created by this call (full
	// add); NewText carries the complete new content.
	Path    string  `json:"path,omitempty"`
	OldText *string `json:"oldText,omitempty"`
	NewText string  `json:"newText,omitempty"`
	// terminal variant: an editor terminal whose output the entry shows.
	TerminalID string `json:"terminalId,omitempty"`
}

type acpToolCallUpdate struct {
	SessionUpdate string               `json:"sessionUpdate"` // "tool_call" | "tool_call_update"
	ToolCallID    string               `json:"toolCallId"`
	Title         string               `json:"title,omitempty"`
	Kind          string               `json:"kind,omitempty"`   // "command" | "fetch" | "other"
	Status        string               `json:"status,omitempty"` // "pending" | "in_progress" | "completed"
	Content       []acpToolCallContent `json:"content,omitempty"`
}

// ----------------------------------------------------------------------------
// Elicitation types (agent -> client request for structured user input)
// ----------------------------------------------------------------------------

// acpElicitParams is the params of an elicitation/create request sent to the
// client to ask the user for input (ACP spec: CreateElicitationRequest "form"
// variant). SessionID is required by the spec's session scope — form-mode
// elicitations without it are rejected by strict clients (Zed) with -32602.
type acpElicitParams struct {
	SessionID       string         `json:"sessionId"`
	Message         string         `json:"message"`
	Mode            string         `json:"mode"` // "form"
	RequestedSchema map[string]any `json:"requestedSchema"`
}

// acpElicitResponse is the client's response to elicitation/create (ACP spec:
// CreateElicitationResponse with action accept|decline|cancel).
type acpElicitResponse struct {
	Action  string         `json:"action"`            // "accept" | "decline" | "cancel"
	Content map[string]any `json:"content,omitempty"` // form field values
}

// --- ACP agent→client filesystem methods (relayed from agent pods, #34) ---

// acpFSCaps is the fs block of the agent capabilities advertised in the
// initialize response (ACP v1 FilesystemCapability).
type acpFSCaps struct {
	ReadTextFile  bool `json:"readTextFile"`
	WriteTextFile bool `json:"writeTextFile"`
}

// acpFSReadParams mirrors ACP v1 ReadTextFileRequest.
type acpFSReadParams struct {
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
	Line      *int   `json:"line,omitempty"`
	Limit     *int   `json:"limit,omitempty"`
}

// acpFSWriteParams mirrors ACP v1 WriteTextFileRequest.
type acpFSWriteParams struct {
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
	Content   string `json:"content"`
}

// acpFSReadResult mirrors ACP v1 ReadTextFileResult.
type acpFSReadResult struct {
	Content string `json:"content"`
}

// --- filesystem relay wire types (mirror internal/acpfs) ---

// acpfsRelayRequest is one pending fs request as served by the ACP API.
type acpfsRelayRequest struct {
	ID        string          `json:"id"`
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params"`
	CreatedAt string          `json:"createdAt"`
}

// acpfsRelayError mirrors the JSON-RPC error the client returned.
type acpfsRelayError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// acpfsRelayResponse is the bridge's answer for one fs request: at most one of
// Result and Error is set (both empty is a valid null result for writes).
type acpfsRelayResponse struct {
	Result json.RawMessage  `json:"result,omitempty"`
	Error  *acpfsRelayError `json:"error,omitempty"`
}

// ----------------------------------------------------------------------------
// agent-orca server-mirror types (for GET /runs/{id})
// ----------------------------------------------------------------------------

// acpAwaitRequest mirrors the server's await_request field for awaiting runs.
type acpAwaitRequest struct {
	Question string `json:"question,omitempty"`
}

// acpRun mirrors internal/apiserver.ACPRun for the GET /runs/{run_id} response.
type acpRun struct {
	AgentName          string           `json:"agent_name"`
	SessionID          string           `json:"session_id,omitempty"`
	RunID              string           `json:"run_id"`
	Status             string           `json:"status"`
	AwaitRequest       *acpAwaitRequest `json:"await_request,omitempty"`
	Output             []ACPMessage     `json:"output,omitempty"`
	Error              *acpErr          `json:"error,omitempty"`
	CreatedAt          string           `json:"created_at"`
	FinishedAt         string           `json:"finished_at,omitempty"`
	ContinuationRunRef string           `json:"continuationRunRef,omitempty"`
	HandoffTarget      string           `json:"handoff_target,omitempty"`
	SuccessorRunID     string           `json:"successor_run_id,omitempty"`
}

type acpErr struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ----------------------------------------------------------------------------
// Conversions
// ----------------------------------------------------------------------------

// toAgentOrcaInput converts ACP prompt content blocks into agent-orca's input
// message model: a single user message whose parts carry content_type + content.
func toAgentOrcaInput(blocks []acpContentBlock) []ACPMessage {
	if len(blocks) == 0 {
		return []ACPMessage{{Role: "user", Parts: []ACPMessagePart{{ContentType: "text/plain", Content: ""}}}}
	}
	parts := make([]ACPMessagePart, 0, len(blocks))
	for _, b := range blocks {
		ct := b.MimeType
		if ct == "" {
			ct = "text/plain"
		}
		switch b.Type {
		case "image", "audio", "resource", "resource_link":
			// Best-effort: pass content/url through. agent-orca collapses parts to
			// text for the model-router, so non-text blocks arrive as a string.
			parts = append(parts, ACPMessagePart{ContentType: ct, Content: b.Data, ContentURL: b.URI})
		default: // "text" or unknown -> treat as text
			parts = append(parts, ACPMessagePart{ContentType: "text/plain", Content: b.Text})
		}
	}
	return []ACPMessage{{Role: "user", Parts: parts}}
}

// ----------------------------------------------------------------------------
// Client methods: GET /runs/{id}, SSE stream, and cancel
// ----------------------------------------------------------------------------

// GetACPRun fetches a run's current status (and output, once terminal).
func (c *Client) GetACPRun(ctx context.Context, runID string) (acpRun, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/runs/%s", strings.TrimRight(c.ACP, "/"), url.PathEscape(runID)), nil)
	if err != nil {
		return acpRun{}, err
	}
	req.Header.Set("Accept", "application/json")
	c.tokenAuth(req)

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return acpRun{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var run acpRun
	if err := decodeJSON(resp, &run, http.StatusOK); err != nil {
		return acpRun{}, err
	}
	return run, nil
}

// StreamRunEvents streams the live ACP run events as SSE. Only valid while the
// run is in the "in-progress" phase (the server returns JSON otherwise, and
// 503s when no state store is configured). Mirrors StreamTask's scanner.
//
// The parser handles both framings the run endpoint can produce: typed ACP
// events ("event: message.part" + "data: {...}") and raw OpenAI-schema streams
// (bare "data: {...}" chat.completion.chunk lines terminated by "data: [DONE]"),
// which carry no event name — those surface as Event{Type: ""} and are
// translated by the bridge's OpenAI chunk handling (handleOpenAIChunk).
func (c *Client) StreamRunEvents(ctx context.Context, runID string) (<-chan Event, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/runs/%s", strings.TrimRight(c.ACP, "/"), url.PathEscape(runID)), nil)
	if err != nil {
		return nil, err
	}
	c.tokenAuth(req)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Connection", "keep-alive")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("stream run events failed (HTTP %d)", resp.StatusCode)
	}

	// // The server streams SSE only for runs in the "running" phase.
	// // For completed/failed/awaiting runs it returns JSON; detect that
	// // and return an error so the caller can fall back to polling.
	// if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
	// 	_ = resp.Body.Close()
	// }

	ch := make(chan Event)
	go func() {
		defer close(ch)
		defer func() { _ = resp.Body.Close() }()
		scanner := bufio.NewScanner(resp.Body)
		// Initial capacity: 1 MB (1<<20 = 1,048,576 bytes)
		// Maximum size: 8 MB (8<<20 = 8,388,608 bytes)
		scanner.Buffer(make([]byte, 0, 1<<20), 8<<20)

		var typ string
		var dataLines []string
		send := func() {
			if typ == "" && len(dataLines) == 0 {
				return
			}
			ch <- Event{Type: typ, Data: strings.Join(dataLines, "\n")}
		}
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				// End of event — flush the accumulated event to the channel.
				send()
				typ, dataLines = "", nil
				continue
			}
			if field, value, ok := sseField(line); ok {
				switch field {
				case "event":
					typ = value
				case "data":
					dataLines = append(dataLines, value)
				}
			}
		}
		// Flush a trailing event if the stream ended without a blank line.
		send()
	}()
	return ch, nil
}

// CancelACPRun cancels a run via POST /runs/{run_id}/cancel.
func (c *Client) CancelACPRun(ctx context.Context, runID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/runs/%s/cancel", strings.TrimRight(c.ACP, "/"), url.PathEscape(runID)), nil)
	if err != nil {
		return err
	}
	c.tokenAuth(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("cancel run %q failed (HTTP %d)", runID, resp.StatusCode)
	}
	return nil
}

// ResumeRun resumes an awaiting run by answering the human input request via
// POST /runs/{run_id} with an await_resume.answer body. The ACP server creates
// a continuation run and returns its ID; the caller should poll the returned
// run ID going forward. Returns the continuation run ID (empty if none was
// returned by the server).
func (c *Client) ResumeRun( //nolint:revive
	ctx context.Context, runID, answer string, caps *ACPRunClientCapabilities,
) (continuationRunID string, err error) {
	body, err := json.Marshal(map[string]any{
		"await_resume": map[string]any{"answer": answer},
		// The continuation is a new run: say again what this bridge can do.
		"client_capabilities": caps,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/runs/%s", strings.TrimRight(c.ACP, "/"), url.PathEscape(runID)), bodyReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	c.tokenAuth(req)

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxJSONBodyBytes))
		var acpErr struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(respBody, &acpErr)
		detail := strings.TrimSpace(string(respBody))
		if acpErr.Code != "" || acpErr.Message != "" {
			detail = fmt.Sprintf("[%s] %s", acpErr.Code, acpErr.Message)
		}
		return "", fmt.Errorf("resume run %q failed (HTTP %d): %s", runID, resp.StatusCode, detail)
	}
	var out acpRun
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("decoding resume response: %w", err)
	}
	return out.ContinuationRunRef, nil
}

// --- Client methods for the filesystem relay (issue #34) ---

// ListFSPending fetches the pending fs/* requests of one run from the ACP API
// (GET /runs/{id}/fs/pending), long-polling up to `wait`. A HTTP 501 means the
// operator deployment has no filesystem relay (feature disabled); 404 means
// the run does not exist (expired or not owned by this tenant). Both surface
// as *fsRelayError so callers can distinguish them from transient failures.
func (c *Client) ListFSPending(ctx context.Context, runID string, wait time.Duration) ([]acpfsRelayRequest, error) { //nolint:lll
	u := fmt.Sprintf("%s/runs/%s/fs/pending?wait=%g", strings.TrimRight(c.ACP, "/"),
		url.PathEscape(runID), wait.Seconds())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	c.tokenAuth(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
		// fall through to decode
	case http.StatusNotImplemented, http.StatusNotFound:
		return nil, &fsRelayError{status: resp.StatusCode, msg: "fs relay unavailable or run not found"}
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxJSONBodyBytes))
		return nil, fmt.Errorf("list fs pending failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body))) //nolint:lll
	}
	var out struct {
		Requests []acpfsRelayRequest `json:"requests"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decoding fs pending list: %w", err)
	}
	return out.Requests, nil
}

// RespondFSPending posts the bridge's answer for one fs request via
// POST /runs/{id}/fs/pending/{request_id}/response.
func (c *Client) RespondFSPending(ctx context.Context, runID, requestID string, resp acpfsRelayResponse) error {
	body, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	u := fmt.Sprintf("%s/runs/%s/fs/pending/%s/response", strings.TrimRight(c.ACP, "/"),
		url.PathEscape(runID), url.PathEscape(requestID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bodyReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c.tokenAuth(req)
	httpResp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = httpResp.Body.Close() }()
	if httpResp.StatusCode != http.StatusNoContent {
		respBody, _ := io.ReadAll(io.LimitReader(httpResp.Body, maxJSONBodyBytes))
		var acpErr struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(respBody, &acpErr)
		detail := strings.TrimSpace(string(respBody))
		if acpErr.Code != "" || acpErr.Message != "" {
			detail = fmt.Sprintf("[%s] %s", acpErr.Code, acpErr.Message)
		}
		if httpResp.StatusCode == http.StatusNotFound {
			return &fsRelayError{status: 404, msg: "fs request expired: " + detail}
		}
		return fmt.Errorf("respond fs request failed (HTTP %d): %s", httpResp.StatusCode, detail)
	}
	return nil
}
