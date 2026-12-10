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
	"bytes"
	"context"
	"crypto/hpke"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/heddles/agent-orca/internal/boardcrypto"
	"github.com/heddles/agent-orca/internal/redact"
)

const (
	boardRunHeader           = "X-AgentOrca-Run"
	boardAPIPath             = "/boards"
	boardDefaultHTTPTimeout  = 30 * time.Second
	boardMaxWaitSeconds      = 25.0
	boardLongPollBuffer      = 15 * time.Second
	boardMaxResponseBytes    = 24 << 20
	boardCertRefreshMargin   = 2 * time.Minute
	boardRewrapPageSize      = 500
	boardDefaultContentType  = "text/plain"
	boardEncodingUTF8        = "utf-8"
	boardEncodingBase64      = "base64"
	boardShareHistoryNone    = "none"
	boardShareHistoryAll     = "all"
	boardShareHistoryFromSeq = "from_seq"
)

// BoardAPIError is returned when the operator :8082 boards API responds with a
// non-2xx status. It carries the HTTP status code so REST/MCP layers can map it
// accurately without leaking credentials.
type BoardAPIError struct {
	StatusCode int
	Message    string
}

func (e *BoardAPIError) Error() string {
	return fmt.Sprintf("board API HTTP %d: %s", e.StatusCode, e.Message)
}

// BoardClient is the model-router's cryptographic client for the operator :8082
// Agent Boards API. It holds the run's ephemeral ML-DSA-87 signing key, the
// Board CA public key, and cached agent KEM private keys strictly in memory.
//
// SECURITY INVARIANT: Private keys, SA tokens, and raw BoardClient key material
// must NEVER be returned by MCP/REST responses or logged.
type BoardClient struct {
	operatorAPIURL string
	saTokenFile    string
	httpClient     *http.Client
	now            func() time.Time

	mu          sync.Mutex
	runName     string
	signingKey  *boardcrypto.SigningKey
	senderCert  *boardcrypto.BoardIdentityCert
	caKeyID     string
	caPub       []byte
	selfKEMCert *boardcrypto.BoardIdentityCert
	auditCert   *boardcrypto.BoardIdentityCert
	kemPrivKeys map[int32]cachedKEMKey
	senderSeq   uint64
	// callers remembers bearers the operator recently accepted, keyed by
	// SHA-256 of run name and token, with the time the answer expires.
	callers map[[sha256.Size]byte]time.Time
}

// callerCacheTTL bounds how long an accepted bearer skips re-verification. The
// operator still authorizes every board operation itself.
const callerCacheTTL = time.Minute

type cachedKEMKey struct {
	key  hpke.PrivateKey
	cert *boardcrypto.BoardIdentityCert
}

// NewBoardClient constructs a cryptographic BoardClient targeting operatorAPIURL
// using the projected ServiceAccount token at saTokenFile for runName.
func NewBoardClient(operatorAPIURL, saTokenFile, runName string) *BoardClient {
	return &BoardClient{
		operatorAPIURL: strings.TrimRight(operatorAPIURL, "/"),
		saTokenFile:    saTokenFile,
		httpClient:     &http.Client{},
		now:            time.Now,
		runName:        runName,
		kemPrivKeys:    make(map[int32]cachedKEMKey),
	}
}

// VerifyCaller asks the operator whether bearer belongs to the current run's
// agent and that agent may use boards. A refusal is a *BoardAPIError. The
// router cannot check this itself: it holds no Kubernetes API credential.
func (c *BoardClient) VerifyCaller(ctx context.Context, bearer string) error {
	c.mu.Lock()
	key := sha256.Sum256([]byte(c.runName + "\x00" + bearer))
	expires, ok := c.callers[key]
	c.mu.Unlock()
	if ok && c.now().Before(expires) {
		return nil
	}
	if err := c.doJSONAs(ctx, bearer, http.MethodGet, "/identity/caller", nil, nil, 10*time.Second); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if c.callers == nil {
		c.callers = make(map[[sha256.Size]byte]time.Time)
	}
	// Tokens rotate, so drop expired entries rather than growing forever.
	for k, exp := range c.callers {
		if !now.Before(exp) {
			delete(c.callers, k)
		}
	}
	c.callers[key] = now.Add(callerCacheTTL)
	return nil
}

// ResetForRun binds the client to a new runName (e.g. on warm-pod ClaimRun) and
// discards the previous run's ephemeral ML-DSA-87 signing key and identity cert.
func (c *BoardClient) ResetForRun(runName string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runName == runName && c.senderCert != nil {
		return
	}
	c.runName = runName
	c.signingKey = nil
	c.senderCert = nil
	c.senderSeq = 0
}

// ---- :8082 wire types (unexported so raw envelopes stay internal) ----

type boardWireKey struct {
	RecipientID string `json:"recipientId"`
	KEMID       uint16 `json:"kemId"`
	KeyVersion  int32  `json:"keyVersion"`
	WrappedDEK  []byte `json:"wrappedDek"`
}

type boardWireEnvelope struct {
	Header      []byte         `json:"header"`
	Ciphertext  []byte         `json:"ciphertext"`
	WrappedKeys []boardWireKey `json:"wrappedKeys"`
	Signature   []byte         `json:"signature"`
	SenderCert  []byte         `json:"senderCert"`
}

type boardWireCert struct {
	Version int32  `json:"version"`
	KEMID   uint16 `json:"kemId"`
	Cert    []byte `json:"cert"`
}

type boardWireMessage struct {
	Seq         int64             `json:"seq"`
	MsgID       string            `json:"msgId"`
	SenderType  string            `json:"senderType"`
	SenderID    string            `json:"senderId"`
	SenderRunID string            `json:"senderRunId,omitempty"`
	IsNarrowed  bool              `json:"isNarrowed"`
	CreatedAt   time.Time         `json:"createdAt"`
	Envelope    boardWireEnvelope `json:"envelope"`
	Rewrapped   *boardWireKey     `json:"rewrapped,omitempty"`
	MyKey       boardWireKey      `json:"myKey"`
}

type boardWireArtifact struct {
	BoardID         string            `json:"boardId"`
	Name            string            `json:"name"`
	Version         int32             `json:"version"`
	ContentType     string            `json:"contentType"`
	SizeBytes       int64             `json:"sizeBytes"`
	PlaintextSHA384 string            `json:"plaintextSha384"`
	IsNarrowed      bool              `json:"isNarrowed"`
	MsgID           string            `json:"msgId,omitempty"`
	CreatedAt       time.Time         `json:"createdAt"`
	Envelope        boardWireEnvelope `json:"envelope"`
	Rewrapped       *boardWireKey     `json:"rewrapped,omitempty"`
	MyKey           boardWireKey      `json:"myKey"`
}

type boardWireRewrapGrant struct {
	TenantID     string    `json:"tenantId"`
	BoardID      string    `json:"boardId"`
	TargetID     string    `json:"targetId"`
	MsgIDs       []string  `json:"msgIds"`
	ArtifactRefs []string  `json:"artifactRefs"`
	KeysSHA384   string    `json:"keysSha384"`
	Timestamp    time.Time `json:"timestamp"`
	SenderCert   []byte    `json:"senderCert"`
	Signature    []byte    `json:"signature"`
}

type boardWireArtifactRewrap struct {
	Name    string       `json:"name"`
	Version int32        `json:"version"`
	Key     boardWireKey `json:"key"`
}

func fromCryptoEnvelope(env *boardcrypto.Envelope) boardWireEnvelope {
	keys := make([]boardWireKey, len(env.WrappedKeys))
	for i, k := range env.WrappedKeys {
		keys[i] = boardWireKey{
			RecipientID: k.RecipientID,
			KEMID:       k.KEMID,
			KeyVersion:  k.KeyVersion,
			WrappedDEK:  k.WrappedDEK,
		}
	}
	return boardWireEnvelope{
		Header:      env.HeaderBytes,
		Ciphertext:  env.Ciphertext,
		WrappedKeys: keys,
		Signature:   env.Signature,
		SenderCert:  env.SenderCert.Encode(),
	}
}

func (w boardWireEnvelope) toCryptoEnvelope() (*boardcrypto.Envelope, error) {
	cert, err := boardcrypto.DecodeCert(w.SenderCert)
	if err != nil {
		return nil, fmt.Errorf("decoding sender cert: %w", err)
	}
	keys := make([]boardcrypto.WrappedKey, len(w.WrappedKeys))
	for i, k := range w.WrappedKeys {
		keys[i] = boardcrypto.WrappedKey{
			RecipientID: k.RecipientID,
			KEMID:       k.KEMID,
			KeyVersion:  k.KeyVersion,
			WrappedDEK:  k.WrappedDEK,
		}
	}
	return &boardcrypto.Envelope{
		HeaderBytes: w.Header,
		Ciphertext:  w.Ciphertext,
		WrappedKeys: keys,
		Signature:   w.Signature,
		SenderCert:  cert,
	}, nil
}

func (k *boardWireKey) toCryptoKey() *boardcrypto.WrappedKey {
	if k == nil {
		return nil
	}
	return &boardcrypto.WrappedKey{
		RecipientID: k.RecipientID,
		KEMID:       k.KEMID,
		KeyVersion:  k.KeyVersion,
		WrappedDEK:  k.WrappedDEK,
	}
}

// ---- Public domain types returned to MCP, REST, and built-in tools ----

// BoardMemberInfo describes one member on a board.
type BoardMemberInfo struct {
	Agent       string    `json:"agent"`
	Namespace   string    `json:"namespace"`
	AgentName   string    `json:"agentName"`
	Role        string    `json:"role"`
	AddedBy     string    `json:"addedBy"`
	LastReadSeq int64     `json:"lastReadSeq"`
	JoinedAt    time.Time `json:"joinedAt"`
}

// BoardInfo describes board metadata and optional member list.
type BoardInfo struct {
	ID                string            `json:"id"`
	TenantID          string            `json:"tenantId"`
	Namespace         string            `json:"namespace"`
	Name              string            `json:"name,omitempty"`
	Topic             string            `json:"topic"`
	Kind              string            `json:"kind"`
	RootRunID         string            `json:"rootRunId,omitempty"`
	WorkflowName      string            `json:"workflowName,omitempty"`
	CreatedByType     string            `json:"createdByType"`
	CreatedByID       string            `json:"createdById"`
	Status            string            `json:"status"`
	MaxWakes          int32             `json:"maxWakes"`
	WakeCount         int32             `json:"wakeCount"`
	BudgetMaxUSD      float64           `json:"budgetMaxUsd,omitempty"`
	SpentUSD          float64           `json:"spentUsd,omitempty"`
	IdleSandboxTTLSec int32             `json:"idleSandboxTtlSec"`
	NextSeq           int64             `json:"nextSeq"`
	CreatedAt         time.Time         `json:"createdAt"`
	UpdatedAt         time.Time         `json:"updatedAt"`
	ClosedAt          *time.Time        `json:"closedAt,omitempty"`
	Members           []BoardMemberInfo `json:"members,omitempty"`
}

// BoardCreateRequest creates a new board.
type BoardCreateRequest struct {
	Name         string   `json:"name,omitempty"`
	Topic        string   `json:"topic"`
	Kind         string   `json:"kind,omitempty"`
	Members      []string `json:"members,omitempty"`
	MaxWakes     int32    `json:"maxWakes,omitempty"`
	BudgetMaxUSD float64  `json:"budgetMaxUsd,omitempty"`
}

// BoardPostRequest seals and posts a message to a board.
type BoardPostRequest struct {
	BoardID   string                    `json:"boardId"`
	Body      string                    `json:"body"`
	To        []string                  `json:"to,omitempty"`
	Artifacts []boardcrypto.ArtifactRef `json:"artifacts,omitempty"`
	Wake      *bool                     `json:"wake,omitempty"`
}

// BoardPostResponse is returned by PostMessage.
type BoardPostResponse struct {
	BoardID string `json:"boardId"`
	Seq     int64  `json:"seq"`
	MsgID   string `json:"msgId"`
}

// BoardReadRequest queries readable messages from a board.
type BoardReadRequest struct {
	BoardID     string  `json:"boardId"`
	AfterSeq    int64   `json:"afterSeq,omitempty"`
	Limit       int     `json:"limit,omitempty"`
	WaitSeconds float64 `json:"wait,omitempty"`
}

// DecryptedMessage is a verified, decrypted board message.
type DecryptedMessage struct {
	Seq         int64                     `json:"seq"`
	MsgID       string                    `json:"msgId"`
	SenderType  string                    `json:"senderType"`
	SenderID    string                    `json:"senderId"`
	SenderRunID string                    `json:"senderRunId,omitempty"`
	Body        string                    `json:"body"`
	Artifacts   []boardcrypto.ArtifactRef `json:"artifacts,omitempty"`
	IsNarrowed  bool                      `json:"isNarrowed"`
	Recipients  []string                  `json:"recipients,omitempty"`
	Verified    bool                      `json:"verified"`
	CreatedAt   time.Time                 `json:"createdAt"`
}

// BoardReadResponse is returned by ReadMessages.
type BoardReadResponse struct {
	BoardID  string             `json:"boardId"`
	Messages []DecryptedMessage `json:"messages"`
	MaxSeq   int64              `json:"maxSeq"`
}

// BoardInviteRequest invites an agent to a board with optional history re-wrap.
type BoardInviteRequest struct {
	BoardID      string `json:"boardId"`
	Agent        string `json:"agent"`
	Role         string `json:"role,omitempty"`
	ShareHistory string `json:"shareHistory,omitempty"` // "none" (default), "all", "from_seq"
	FromSeq      int64  `json:"fromSeq,omitempty"`
}

// BoardInviteResponse is returned by InviteMember.
type BoardInviteResponse struct {
	BoardID            string `json:"boardId"`
	Agent              string `json:"agent"`
	Role               string `json:"role"`
	RewrappedMessages  int    `json:"rewrappedMessages"`
	RewrappedArtifacts int    `json:"rewrappedArtifacts"`
}

// BoardCloseResponse is returned by CloseBoard.
type BoardCloseResponse struct {
	BoardID string `json:"boardId"`
	Status  string `json:"status"`
}

// ArtifactPutRequest seals and uploads a versioned board artifact.
type ArtifactPutRequest struct {
	BoardID     string   `json:"boardId"`
	Name        string   `json:"name"`
	Content     []byte   `json:"-"`
	ContentType string   `json:"contentType,omitempty"`
	To          []string `json:"to,omitempty"`
	MsgID       string   `json:"msgId,omitempty"`
}

// ArtifactPutResponse is returned by PutArtifact.
type ArtifactPutResponse struct {
	BoardID         string `json:"boardId"`
	Name            string `json:"name"`
	Version         int32  `json:"version"`
	ContentType     string `json:"contentType"`
	SizeBytes       int64  `json:"sizeBytes"`
	PlaintextSHA384 string `json:"plaintextSha384"`
}

// ArtifactMeta describes a readable artifact version.
type ArtifactMeta struct {
	Name            string    `json:"name"`
	Version         int32     `json:"version"`
	ContentType     string    `json:"contentType"`
	SizeBytes       int64     `json:"sizeBytes"`
	PlaintextSHA384 string    `json:"plaintextSha384"`
	IsNarrowed      bool      `json:"isNarrowed"`
	MsgID           string    `json:"msgId,omitempty"`
	CreatedAt       time.Time `json:"createdAt"`
}

// DecryptedArtifact is a verified, decrypted board artifact version.
type DecryptedArtifact struct {
	BoardID         string    `json:"boardId"`
	Name            string    `json:"name"`
	Version         int32     `json:"version"`
	ContentType     string    `json:"contentType"`
	SizeBytes       int64     `json:"sizeBytes"`
	PlaintextSHA384 string    `json:"plaintextSha384"`
	IsNarrowed      bool      `json:"isNarrowed"`
	MsgID           string    `json:"msgId,omitempty"`
	SenderType      string    `json:"senderType"`
	SenderID        string    `json:"senderId"`
	Content         string    `json:"content"`
	Encoding        string    `json:"encoding"` // "utf-8" or "base64"
	Verified        bool      `json:"verified"`
	CreatedAt       time.Time `json:"createdAt"`
	RawBytes        []byte    `json:"-"`
}

// ---- HTTP transport & identity bootstrap ----

func (c *BoardClient) readSAToken() (string, error) {
	if c.saTokenFile == "" {
		return "", errors.New("board client has no SA token file configured")
	}
	b, err := os.ReadFile(c.saTokenFile)
	if err != nil {
		return "", fmt.Errorf("reading SA token: %w", err)
	}
	tok := strings.TrimSpace(string(b))
	clear(b)
	if tok == "" {
		return "", errors.New("SA token file is empty")
	}
	redact.Register(tok)
	return tok, nil
}

func (c *BoardClient) doJSON(ctx context.Context, method, path string, reqBody any, respOut any, timeout time.Duration) error {
	saToken, err := c.readSAToken()
	if err != nil {
		return err
	}
	return c.doJSONAs(ctx, saToken, method, path, reqBody, respOut, timeout)
}

// doJSONAs is doJSON authenticating with the given bearer.
func (c *BoardClient) doJSONAs(ctx context.Context, bearer, method, path string, reqBody any, respOut any, timeout time.Duration) error {
	if c.operatorAPIURL == "" {
		return errors.New("board client has no operator API URL configured")
	}
	c.mu.Lock()
	runName := c.runName
	c.mu.Unlock()
	if runName == "" {
		return errors.New("board client has no active run name")
	}
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshaling request: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}

	reqCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			reqCtx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
	}

	req, err := http.NewRequestWithContext(reqCtx, method, c.operatorAPIURL+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set(boardRunHeader, runName)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, boardMaxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("reading board API response: %w", err)
	}
	if len(data) > boardMaxResponseBytes {
		return errors.New("board API response too large")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(redact.String(string(data)))
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return &BoardAPIError{StatusCode: resp.StatusCode, Message: msg}
	}
	if respOut != nil && len(data) > 0 {
		if err := json.Unmarshal(data, respOut); err != nil {
			return fmt.Errorf("decoding board API response: %w", err)
		}
	}
	return nil
}

type boardIdentitySnapshot struct {
	signingKey  *boardcrypto.SigningKey
	senderCert  *boardcrypto.BoardIdentityCert
	caPub       []byte
	selfKEMCert *boardcrypto.BoardIdentityCert
	auditCert   *boardcrypto.BoardIdentityCert
}

func (id boardIdentitySnapshot) selfAgentRef() string {
	return id.senderCert.Namespace + "/" + id.senderCert.AgentName
}

// ensureIdentity returns the cached ephemeral signing key, Board CA public key,
// agent identity cert, self KEM cert, and tenant audit cert, bootstrapping via
// POST /identity/cert when absent or close to expiry.
func (c *BoardClient) ensureIdentity(ctx context.Context) (boardIdentitySnapshot, error) {
	now := c.now().UTC()
	c.mu.Lock()
	if c.signingKey != nil && c.senderCert != nil && len(c.caPub) > 0 &&
		now.Before(c.senderCert.NotAfter.Add(-boardCertRefreshMargin)) {
		snap := boardIdentitySnapshot{
			signingKey:  c.signingKey,
			senderCert:  c.senderCert,
			caPub:       append([]byte(nil), c.caPub...),
			selfKEMCert: c.selfKEMCert,
			auditCert:   c.auditCert,
		}
		c.mu.Unlock()
		return snap, nil
	}
	c.mu.Unlock()

	sk, err := boardcrypto.GenerateSigningKey()
	if err != nil {
		return boardIdentitySnapshot{}, fmt.Errorf("generating ephemeral ML-DSA-87 key: %w", err)
	}

	var resp struct {
		CAKeyID     string        `json:"caKeyId"`
		CAPublicKey []byte        `json:"caPublicKey"`
		Cert        []byte        `json:"cert"`
		KEM         boardWireCert `json:"kem"`
		Audit       boardWireCert `json:"audit"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/identity/cert", map[string]any{
		"publicKey": sk.PublicKey(),
	}, &resp, boardDefaultHTTPTimeout); err != nil {
		return boardIdentitySnapshot{}, fmt.Errorf("bootstrapping board identity: %w", err)
	}
	if err := boardcrypto.ValidateVerifyKey(resp.CAPublicKey); err != nil {
		return boardIdentitySnapshot{}, fmt.Errorf("invalid Board CA public key: %w", err)
	}
	senderCert, err := boardcrypto.DecodeCert(resp.Cert)
	if err != nil {
		return boardIdentitySnapshot{}, fmt.Errorf("decoding agent identity cert: %w", err)
	}
	if err := boardcrypto.VerifyCert(resp.CAPublicKey, senderCert, now); err != nil {
		return boardIdentitySnapshot{}, fmt.Errorf("verifying agent identity cert: %w", err)
	}
	if senderCert.PrincipalType != boardcrypto.PrincipalAgent {
		return boardIdentitySnapshot{}, fmt.Errorf("unexpected agent cert principal type %q", senderCert.PrincipalType)
	}
	if !bytes.Equal(senderCert.PublicKey, sk.PublicKey()) {
		return boardIdentitySnapshot{}, errors.New("issued agent cert public key does not match ephemeral key")
	}

	selfKEMCert, err := decodeAndVerifyKEMCert(resp.CAPublicKey, resp.KEM.Cert, boardcrypto.PrincipalKEMAgent, senderCert.TenantID, now)
	if err != nil {
		return boardIdentitySnapshot{}, fmt.Errorf("verifying self KEM cert: %w", err)
	}
	auditCert, err := decodeAndVerifyKEMCert(resp.CAPublicKey, resp.Audit.Cert, boardcrypto.PrincipalKEMAudit, senderCert.TenantID, now)
	if err != nil {
		return boardIdentitySnapshot{}, fmt.Errorf("verifying tenant audit cert: %w", err)
	}

	c.mu.Lock()
	c.signingKey = sk
	c.senderCert = senderCert
	c.caKeyID = resp.CAKeyID
	c.caPub = append([]byte(nil), resp.CAPublicKey...)
	c.selfKEMCert = selfKEMCert
	c.auditCert = auditCert
	snap := boardIdentitySnapshot{
		signingKey:  c.signingKey,
		senderCert:  c.senderCert,
		caPub:       append([]byte(nil), c.caPub...),
		selfKEMCert: c.selfKEMCert,
		auditCert:   c.auditCert,
	}
	c.mu.Unlock()
	return snap, nil
}

func decodeAndVerifyKEMCert(caPub, raw []byte, wantType, wantTenant string, now time.Time) (*boardcrypto.BoardIdentityCert, error) {
	cert, err := boardcrypto.DecodeCert(raw)
	if err != nil {
		return nil, err
	}
	if err := boardcrypto.VerifyCert(caPub, cert, now); err != nil {
		return nil, err
	}
	if cert.PrincipalType != wantType {
		return nil, fmt.Errorf("cert principal type %q, want %q", cert.PrincipalType, wantType)
	}
	if cert.TenantID != wantTenant {
		return nil, fmt.Errorf("cert tenant %q, want %q", cert.TenantID, wantTenant)
	}
	return cert, nil
}

// kemPrivateKey returns the cached agent KEM private key for version (0 = active),
// fetching historical versions on demand from GET /identity/kem-key?version=<v>.
func (c *BoardClient) kemPrivateKey(ctx context.Context, id boardIdentitySnapshot, version int32) (hpke.PrivateKey, *boardcrypto.BoardIdentityCert, error) {
	if version > 0 {
		c.mu.Lock()
		cached, ok := c.kemPrivKeys[version]
		c.mu.Unlock()
		if ok {
			return cached.key, cached.cert, nil
		}
	}

	path := "/identity/kem-key"
	if version > 0 {
		path += "?version=" + strconv.FormatInt(int64(version), 10)
	}
	var resp struct {
		Version    int32  `json:"version"`
		KEMID      uint16 `json:"kemId"`
		PrivateKey []byte `json:"privateKey"`
		Cert       []byte `json:"cert"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp, boardDefaultHTTPTimeout); err != nil {
		return nil, nil, fmt.Errorf("fetching agent KEM key v%d: %w", version, err)
	}
	defer clear(resp.PrivateKey)

	cert, err := boardcrypto.DecodeCert(resp.Cert)
	if err != nil {
		return nil, nil, fmt.Errorf("decoding agent KEM cert v%d: %w", resp.Version, err)
	}
	// Historical rotated keys may have expired validity windows, so verify
	// against the Board CA signature rather than current wall-clock time.
	if err := boardcrypto.VerifyCertSignature(id.caPub, cert); err != nil {
		return nil, nil, fmt.Errorf("verifying agent KEM cert v%d: %w", resp.Version, err)
	}
	if cert.PrincipalType != boardcrypto.PrincipalKEMAgent ||
		cert.TenantID != id.senderCert.TenantID ||
		cert.Namespace != id.senderCert.Namespace ||
		cert.AgentName != id.senderCert.AgentName {
		return nil, nil, errors.New("returned KEM key cert does not match caller agent identity")
	}
	if version > 0 && cert.KeyVersion != version {
		return nil, nil, fmt.Errorf("returned KEM key version %d, want %d", cert.KeyVersion, version)
	}

	priv, err := boardcrypto.ParseKEMPrivateKey(resp.KEMID, resp.PrivateKey)
	if err != nil {
		return nil, nil, fmt.Errorf("parsing agent KEM private key v%d: %w", resp.Version, err)
	}

	c.mu.Lock()
	if c.kemPrivKeys == nil {
		c.kemPrivKeys = make(map[int32]cachedKEMKey)
	}
	c.kemPrivKeys[cert.KeyVersion] = cachedKEMKey{key: priv, cert: cert}
	c.mu.Unlock()
	return priv, cert, nil
}

// fetchPeerKeys retrieves fresh certified KEM public keys for agentRefs plus
// the tenant's active audit KEM cert from GET /identity/keys.
func (c *BoardClient) fetchPeerKeys(ctx context.Context, id boardIdentitySnapshot, agentRefs []string) (map[string]*boardcrypto.BoardIdentityCert, *boardcrypto.BoardIdentityCert, []string, error) {
	q := url.Values{}
	if len(agentRefs) > 0 {
		q.Set("agents", strings.Join(agentRefs, ","))
	}
	path := "/identity/keys"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var resp struct {
		Agents []struct {
			Agent string `json:"agent"`
			boardWireCert
		} `json:"agents"`
		Audit  boardWireCert `json:"audit"`
		Denied []string      `json:"denied,omitempty"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp, boardDefaultHTTPTimeout); err != nil {
		return nil, nil, nil, fmt.Errorf("fetching peer KEM keys: %w", err)
	}

	now := c.now().UTC()
	auditCert, err := decodeAndVerifyKEMCert(id.caPub, resp.Audit.Cert, boardcrypto.PrincipalKEMAudit, id.senderCert.TenantID, now)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("verifying active tenant audit cert: %w", err)
	}

	peers := make(map[string]*boardcrypto.BoardIdentityCert, len(resp.Agents))
	for _, a := range resp.Agents {
		cert, err := decodeAndVerifyKEMCert(id.caPub, a.Cert, boardcrypto.PrincipalKEMAgent, id.senderCert.TenantID, now)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("verifying peer %q KEM cert: %w", a.Agent, err)
		}
		peers[a.Agent] = cert
	}

	c.mu.Lock()
	c.auditCert = auditCert
	if selfCert, ok := peers[id.selfAgentRef()]; ok {
		c.selfKEMCert = selfCert
	}
	c.mu.Unlock()

	return peers, auditCert, resp.Denied, nil
}

func (c *BoardClient) nextSenderSeq() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.senderSeq++
	return c.senderSeq
}

// ---- Board Operations ----

// CreateBoard creates a new board on :8082.
func (c *BoardClient) CreateBoard(ctx context.Context, req BoardCreateRequest) (*BoardInfo, error) {
	if strings.TrimSpace(req.Topic) == "" {
		return nil, errors.New("topic is required")
	}
	var out BoardInfo
	if err := c.doJSON(ctx, http.MethodPost, boardAPIPath, req, &out, boardDefaultHTTPTimeout); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListBoards lists boards the caller is a member of.
func (c *BoardClient) ListBoards(ctx context.Context, status string, limit int) ([]BoardInfo, error) {
	q := url.Values{}
	if status != "" {
		q.Set("status", status)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	path := boardAPIPath
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var resp struct {
		Boards []BoardInfo `json:"boards"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp, boardDefaultHTTPTimeout); err != nil {
		return nil, err
	}
	if resp.Boards == nil {
		return []BoardInfo{}, nil
	}
	return resp.Boards, nil
}

// GetBoard fetches board metadata and current membership.
func (c *BoardClient) GetBoard(ctx context.Context, boardID string) (*BoardInfo, error) {
	if err := validateBoardID(boardID); err != nil {
		return nil, err
	}
	var out BoardInfo
	if err := c.doJSON(ctx, http.MethodGet, "/boards/"+url.PathEscape(boardID), nil, &out, boardDefaultHTTPTimeout); err != nil {
		return nil, err
	}
	return &out, nil
}

// CloseBoard closes an open or paused board.
func (c *BoardClient) CloseBoard(ctx context.Context, boardID string) (*BoardCloseResponse, error) {
	if err := validateBoardID(boardID); err != nil {
		return nil, err
	}
	var out BoardCloseResponse
	if err := c.doJSON(ctx, http.MethodPost, "/boards/"+url.PathEscape(boardID)+"/close", map[string]any{}, &out, boardDefaultHTTPTimeout); err != nil {
		return nil, err
	}
	return &out, nil
}

// resolveRecipients resolves the recipient KEM cert set (always including self
// and the tenant's active audit KEM cert) and reports whether the envelope is
// narrowed relative to board membership.
func (c *BoardClient) resolveRecipients(ctx context.Context, id boardIdentitySnapshot, boardID string, to []string) ([]*boardcrypto.BoardIdentityCert, bool, error) {
	board, err := c.GetBoard(ctx, boardID)
	if err != nil {
		return nil, false, err
	}
	memberSet := make(map[string]bool, len(board.Members))
	allMembers := make([]string, 0, len(board.Members))
	for _, m := range board.Members {
		ref := m.Agent
		if ref == "" && m.Namespace != "" && m.AgentName != "" {
			ref = m.Namespace + "/" + m.AgentName
		}
		if ref != "" && !memberSet[ref] {
			memberSet[ref] = true
			allMembers = append(allMembers, ref)
		}
	}

	selfRef := id.selfAgentRef()
	var targetRefs []string
	if len(to) == 0 {
		targetRefs = allMembers
	} else {
		seen := map[string]bool{selfRef: true}
		targetRefs = append(targetRefs, selfRef)
		for _, raw := range to {
			ref := normalizeAgentRef(id.senderCert.Namespace, raw)
			if ref == "" {
				continue
			}
			if !memberSet[ref] {
				return nil, false, fmt.Errorf("recipient %q is not a member of board %s", ref, boardID)
			}
			if !seen[ref] {
				seen[ref] = true
				targetRefs = append(targetRefs, ref)
			}
		}
	}

	if !memberSet[selfRef] {
		return nil, false, fmt.Errorf("caller %s is not a member of board %s", selfRef, boardID)
	}
	covered := make(map[string]bool, len(targetRefs))
	for _, ref := range targetRefs {
		covered[ref] = true
	}
	isNarrowed := false
	for ref := range memberSet {
		if !covered[ref] {
			isNarrowed = true
			break
		}
	}

	peerCerts, auditCert, denied, err := c.fetchPeerKeys(ctx, id, targetRefs)
	if err != nil {
		return nil, false, err
	}
	if len(denied) > 0 {
		return nil, false, fmt.Errorf("communication denied by policy for recipients: %s", strings.Join(denied, ", "))
	}

	recipients := make([]*boardcrypto.BoardIdentityCert, 0, len(targetRefs)+1)
	for _, ref := range targetRefs {
		cert := peerCerts[ref]
		if cert == nil {
			return nil, false, fmt.Errorf("missing KEM certificate for recipient %s", ref)
		}
		recipients = append(recipients, cert)
	}
	// MANDATORY: always include the active Tenant Audit KEM cert.
	if auditCert == nil {
		return nil, false, boardcrypto.ErrMissingAudit
	}
	recipients = append(recipients, auditCert)
	return recipients, isNarrowed, nil
}

// PostMessage encrypts, signs (ML-DSA-87), wraps to all target recipients plus
// the mandatory active Tenant Audit KEM key, and posts a message to :8082.
func (c *BoardClient) PostMessage(ctx context.Context, req BoardPostRequest) (*BoardPostResponse, error) {
	if err := validateBoardID(req.BoardID); err != nil {
		return nil, err
	}
	id, err := c.ensureIdentity(ctx)
	if err != nil {
		return nil, err
	}

	msgID := "msg-" + uuid.NewString()
	seq := c.nextSenderSeq()

	sealAndPost := func() (*BoardPostResponse, error) {
		recipients, isNarrowed, err := c.resolveRecipients(ctx, id, req.BoardID, req.To)
		if err != nil {
			return nil, err
		}
		now := c.now().UTC()
		env, err := boardcrypto.Seal(boardcrypto.SealParams{
			Header: boardcrypto.CanonicalHeader{
				Kind:       boardcrypto.KindMessage,
				TenantID:   id.senderCert.TenantID,
				BoardID:    req.BoardID,
				MsgID:      msgID,
				SenderType: boardcrypto.SenderAgent,
				SenderID:   id.selfAgentRef(),
				SenderRun:  id.senderCert.RunID,
				SenderSeq:  seq,
				IsNarrowed: isNarrowed,
				Artifacts:  req.Artifacts,
				Timestamp:  now,
			},
			Plaintext:  []byte(req.Body),
			Recipients: recipients,
			SenderCert: id.senderCert,
			SenderKey:  id.signingKey,
			CAPub:      id.caPub,
			Now:        now,
		})
		if err != nil {
			return nil, fmt.Errorf("sealing board message: %w", err)
		}
		payload := struct {
			Envelope boardWireEnvelope `json:"envelope"`
			Wake     *bool             `json:"wake,omitempty"`
		}{
			Envelope: fromCryptoEnvelope(env),
			Wake:     req.Wake,
		}
		var out BoardPostResponse
		if err := c.doJSON(ctx, http.MethodPost, "/boards/"+url.PathEscape(req.BoardID)+"/messages", payload, &out, boardDefaultHTTPTimeout); err != nil {
			return nil, err
		}
		return &out, nil
	}

	out, err := sealAndPost()
	var apiErr *BoardAPIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnprocessableEntity {
		// Retry once in case the tenant audit key rotated between fetch and post.
		return sealAndPost()
	}
	return out, err
}

// ReadMessages reads messages after AfterSeq (with optional long-poll up to 25s),
// verifies every Board CA cert, ML-DSA-87 signature, and SHA-384 plaintext
// digest, and decrypts using the matching historical or active agent KEM key.
func (c *BoardClient) ReadMessages(ctx context.Context, req BoardReadRequest) (*BoardReadResponse, error) {
	if err := validateBoardID(req.BoardID); err != nil {
		return nil, err
	}
	id, err := c.ensureIdentity(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := c.fetchRawMessages(ctx, req)
	if err != nil {
		return nil, err
	}

	msgs := make([]DecryptedMessage, 0, len(raw.Messages))
	for _, wm := range raw.Messages {
		dm, err := c.openWireMessage(ctx, id, req.BoardID, wm)
		if err != nil {
			return nil, fmt.Errorf("verifying/decrypting message %s (seq %d): %w", wm.MsgID, wm.Seq, err)
		}
		msgs = append(msgs, dm)
	}
	return &BoardReadResponse{
		BoardID:  raw.BoardID,
		Messages: msgs,
		MaxSeq:   raw.MaxSeq,
	}, nil
}

type rawMessagesResponse struct {
	BoardID  string             `json:"boardId"`
	Messages []boardWireMessage `json:"messages"`
	MaxSeq   int64              `json:"maxSeq"`
}

func (c *BoardClient) fetchRawMessages(ctx context.Context, req BoardReadRequest) (*rawMessagesResponse, error) {
	q := url.Values{}
	if req.AfterSeq > 0 {
		q.Set("after_seq", strconv.FormatInt(req.AfterSeq, 10))
	}
	if req.Limit > 0 {
		q.Set("limit", strconv.Itoa(req.Limit))
	}
	waitSec := req.WaitSeconds
	if waitSec < 0 {
		waitSec = 0
	}
	if waitSec > boardMaxWaitSeconds {
		waitSec = boardMaxWaitSeconds
	}
	if waitSec > 0 {
		q.Set("wait", strconv.FormatFloat(waitSec, 'f', -1, 64))
	}
	path := "/boards/" + url.PathEscape(req.BoardID) + "/messages"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}

	timeout := boardDefaultHTTPTimeout
	if waitSec > 0 {
		waitTimeout := time.Duration(waitSec*float64(time.Second)) + boardLongPollBuffer
		if waitTimeout > timeout {
			timeout = waitTimeout
		}
	}

	var resp rawMessagesResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp, timeout); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *BoardClient) openWireMessage(ctx context.Context, id boardIdentitySnapshot, boardID string, wm boardWireMessage) (DecryptedMessage, error) {
	env, err := wm.Envelope.toCryptoEnvelope()
	if err != nil {
		return DecryptedMessage{}, err
	}
	keyVer := wm.MyKey.KeyVersion
	if keyVer <= 0 && wm.Rewrapped != nil {
		keyVer = wm.Rewrapped.KeyVersion
	}
	privKey, kemCert, err := c.kemPrivateKey(ctx, id, keyVer)
	if err != nil {
		return DecryptedMessage{}, err
	}
	selfID, err := boardcrypto.RecipientID(kemCert)
	if err != nil {
		return DecryptedMessage{}, err
	}

	pt, hdr, err := boardcrypto.Open(env, boardcrypto.OpenParams{
		CAPub:     id.caPub,
		TenantID:  id.senderCert.TenantID,
		BoardID:   boardID,
		SelfID:    selfID,
		SelfKey:   privKey,
		Rewrapped: wm.Rewrapped.toCryptoKey(),
	})
	if err != nil {
		return DecryptedMessage{}, err
	}
	if hdr.Kind != boardcrypto.KindMessage {
		return DecryptedMessage{}, fmt.Errorf("unexpected envelope kind %q for message", hdr.Kind)
	}
	return DecryptedMessage{
		Seq:         wm.Seq,
		MsgID:       hdr.MsgID,
		SenderType:  hdr.SenderType,
		SenderID:    hdr.SenderID,
		SenderRunID: hdr.SenderRun,
		Body:        string(pt),
		Artifacts:   hdr.Artifacts,
		IsNarrowed:  hdr.IsNarrowed,
		Recipients:  hdr.Recipients,
		Verified:    true,
		CreatedAt:   wm.CreatedAt,
	}, nil
}

// PutArtifact seals and uploads a versioned board artifact, binding the
// server-assigned nextVersion into the signed header and always wrapping to the
// active Tenant Audit KEM key.
func (c *BoardClient) PutArtifact(ctx context.Context, req ArtifactPutRequest) (*ArtifactPutResponse, error) {
	if err := validateBoardID(req.BoardID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Name) == "" {
		return nil, errors.New("artifact name is required")
	}
	id, err := c.ensureIdentity(ctx)
	if err != nil {
		return nil, err
	}
	ct := req.ContentType
	if ct == "" {
		ct = boardDefaultContentType
	}

	attempt := func() (*ArtifactPutResponse, error) {
		nextVer, err := c.nextArtifactVersion(ctx, req.BoardID, req.Name)
		if err != nil {
			return nil, err
		}
		recipients, isNarrowed, err := c.resolveRecipients(ctx, id, req.BoardID, req.To)
		if err != nil {
			return nil, err
		}
		now := c.now().UTC()
		env, err := boardcrypto.Seal(boardcrypto.SealParams{
			Header: boardcrypto.CanonicalHeader{
				Kind:            boardcrypto.KindArtifact,
				TenantID:        id.senderCert.TenantID,
				BoardID:         req.BoardID,
				MsgID:           req.MsgID,
				SenderType:      boardcrypto.SenderAgent,
				SenderID:        id.selfAgentRef(),
				SenderRun:       id.senderCert.RunID,
				SenderSeq:       c.nextSenderSeq(),
				IsNarrowed:      isNarrowed,
				ArtifactName:    req.Name,
				ArtifactVersion: nextVer,
				ContentType:     ct,
				SizeBytes:       int64(len(req.Content)),
				Timestamp:       now,
			},
			Plaintext:  req.Content,
			Recipients: recipients,
			SenderCert: id.senderCert,
			SenderKey:  id.signingKey,
			CAPub:      id.caPub,
			Now:        now,
		})
		if err != nil {
			return nil, fmt.Errorf("sealing artifact %q: %w", req.Name, err)
		}
		var out ArtifactPutResponse
		err = c.doJSON(ctx, http.MethodPost, "/boards/"+url.PathEscape(req.BoardID)+"/artifacts", map[string]any{
			"envelope": fromCryptoEnvelope(env),
		}, &out, boardDefaultHTTPTimeout)
		if err != nil {
			return nil, err
		}
		return &out, nil
	}

	out, err := attempt()
	var apiErr *BoardAPIError
	if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusConflict || apiErr.StatusCode == http.StatusUnprocessableEntity) {
		return attempt()
	}
	return out, err
}

func (c *BoardClient) nextArtifactVersion(ctx context.Context, boardID, name string) (int32, error) {
	var resp struct {
		NextVersion int32 `json:"nextVersion"`
	}
	path := fmt.Sprintf("/boards/%s/artifacts/%s/next-version", url.PathEscape(boardID), url.PathEscape(name))
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp, boardDefaultHTTPTimeout); err != nil {
		return 0, err
	}
	return resp.NextVersion, nil
}

// ListArtifacts returns metadata for all artifact versions readable by the caller.
func (c *BoardClient) ListArtifacts(ctx context.Context, boardID string) ([]ArtifactMeta, error) {
	if err := validateBoardID(boardID); err != nil {
		return nil, err
	}
	var resp struct {
		Artifacts []ArtifactMeta `json:"artifacts"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/boards/"+url.PathEscape(boardID)+"/artifacts", nil, &resp, boardDefaultHTTPTimeout); err != nil {
		return nil, err
	}
	if resp.Artifacts == nil {
		return []ArtifactMeta{}, nil
	}
	return resp.Artifacts, nil
}

// GetArtifact fetches, verifies, and decrypts a readable artifact version (0 = latest).
func (c *BoardClient) GetArtifact(ctx context.Context, boardID, name string, version int32) (*DecryptedArtifact, error) {
	if err := validateBoardID(boardID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("artifact name is required")
	}
	id, err := c.ensureIdentity(ctx)
	if err != nil {
		return nil, err
	}
	wa, err := c.fetchRawArtifact(ctx, boardID, name, version)
	if err != nil {
		return nil, err
	}
	return c.openWireArtifact(ctx, id, boardID, wa)
}

func (c *BoardClient) fetchRawArtifact(ctx context.Context, boardID, name string, version int32) (*boardWireArtifact, error) {
	path := fmt.Sprintf("/boards/%s/artifacts/%s", url.PathEscape(boardID), url.PathEscape(name))
	if version > 0 {
		path += "?version=" + strconv.FormatInt(int64(version), 10)
	}
	var wa boardWireArtifact
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &wa, boardDefaultHTTPTimeout); err != nil {
		return nil, err
	}
	return &wa, nil
}

func (c *BoardClient) openWireArtifact(ctx context.Context, id boardIdentitySnapshot, boardID string, wa *boardWireArtifact) (*DecryptedArtifact, error) {
	env, err := wa.Envelope.toCryptoEnvelope()
	if err != nil {
		return nil, err
	}
	keyVer := wa.MyKey.KeyVersion
	if keyVer <= 0 && wa.Rewrapped != nil {
		keyVer = wa.Rewrapped.KeyVersion
	}
	privKey, kemCert, err := c.kemPrivateKey(ctx, id, keyVer)
	if err != nil {
		return nil, err
	}
	selfID, err := boardcrypto.RecipientID(kemCert)
	if err != nil {
		return nil, err
	}
	pt, hdr, err := boardcrypto.Open(env, boardcrypto.OpenParams{
		CAPub:     id.caPub,
		TenantID:  id.senderCert.TenantID,
		BoardID:   boardID,
		SelfID:    selfID,
		SelfKey:   privKey,
		Rewrapped: wa.Rewrapped.toCryptoKey(),
	})
	if err != nil {
		return nil, err
	}
	if hdr.Kind != boardcrypto.KindArtifact {
		return nil, fmt.Errorf("unexpected envelope kind %q for artifact", hdr.Kind)
	}
	encoding := boardEncodingUTF8
	contentStr := string(pt)
	if !utf8.Valid(pt) {
		encoding = boardEncodingBase64
		contentStr = base64.StdEncoding.EncodeToString(pt)
	}
	return &DecryptedArtifact{
		BoardID:         wa.BoardID,
		Name:            hdr.ArtifactName,
		Version:         wa.Version,
		ContentType:     hdr.ContentType,
		SizeBytes:       int64(len(pt)),
		PlaintextSHA384: hdr.PlaintextSHA384,
		IsNarrowed:      hdr.IsNarrowed,
		MsgID:           hdr.MsgID,
		SenderType:      hdr.SenderType,
		SenderID:        hdr.SenderID,
		Content:         contentStr,
		Encoding:        encoding,
		Verified:        true,
		CreatedAt:       wa.CreatedAt,
		RawBytes:        pt,
	}, nil
}

// InviteMember invites a peer to the board. When ShareHistory is "all" or
// "from_seq", it verifies and re-wraps DEKs for every readable non-narrowed
// message and artifact to the invitee's certified KEM public key, signs a
// boardcrypto.RewrapGrant with the caller's ephemeral ML-DSA-87 key, and submits
// the atomic invite request to :8082.
func (c *BoardClient) InviteMember(ctx context.Context, req BoardInviteRequest) (*BoardInviteResponse, error) {
	if err := validateBoardID(req.BoardID); err != nil {
		return nil, err
	}
	agentRef := strings.TrimSpace(req.Agent)
	if agentRef == "" {
		return nil, errors.New("agent is required")
	}
	id, err := c.ensureIdentity(ctx)
	if err != nil {
		return nil, err
	}

	mode := strings.ToLower(strings.TrimSpace(req.ShareHistory))
	if mode == "" {
		mode = boardShareHistoryNone
	}
	if mode != boardShareHistoryNone && mode != boardShareHistoryAll && mode != boardShareHistoryFromSeq {
		return nil, fmt.Errorf("share_history must be %q, %q, or %q", boardShareHistoryNone, boardShareHistoryAll, boardShareHistoryFromSeq)
	}

	payload := struct {
		Agent        string                    `json:"agent"`
		Role         string                    `json:"role,omitempty"`
		ShareHistory bool                      `json:"shareHistory"`
		Grant        *boardWireRewrapGrant     `json:"grant,omitempty"`
		MessageKeys  map[string]boardWireKey   `json:"messageKeys,omitempty"`
		ArtifactKeys []boardWireArtifactRewrap `json:"artifactKeys,omitempty"`
	}{
		Agent: agentRef,
		Role:  req.Role,
	}

	if mode != boardShareHistoryNone {
		normTarget := normalizeAgentRef(id.senderCert.Namespace, agentRef)
		peerCerts, _, denied, err := c.fetchPeerKeys(ctx, id, []string{normTarget})
		if err != nil {
			return nil, err
		}
		if len(denied) > 0 {
			return nil, fmt.Errorf("cannot invite %s: denied by board communication policy", agentRef)
		}
		targetCert := peerCerts[normTarget]
		if targetCert == nil {
			return nil, fmt.Errorf("missing KEM certificate for invited agent %s", normTarget)
		}
		targetID, err := boardcrypto.RecipientID(targetCert)
		if err != nil {
			return nil, err
		}

		grant, msgKeys, artKeys, err := c.buildHistoryRewrap(ctx, id, req.BoardID, targetCert, targetID, mode, req.FromSeq)
		if err != nil {
			return nil, err
		}
		payload.ShareHistory = true
		payload.Grant = grant
		payload.MessageKeys = msgKeys
		payload.ArtifactKeys = artKeys
	}

	var out BoardInviteResponse
	if err := c.doJSON(ctx, http.MethodPost, "/boards/"+url.PathEscape(req.BoardID)+"/invite", payload, &out, boardDefaultHTTPTimeout); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *BoardClient) buildHistoryRewrap(
	ctx context.Context,
	id boardIdentitySnapshot,
	boardID string,
	targetCert *boardcrypto.BoardIdentityCert,
	targetID string,
	mode string,
	fromSeq int64,
) (*boardWireRewrapGrant, map[string]boardWireKey, []boardWireArtifactRewrap, error) {
	now := c.now().UTC()
	var cursor int64
	if mode == boardShareHistoryFromSeq && fromSeq > 1 {
		cursor = fromSeq - 1
	}

	msgKeys := make(map[string]boardWireKey)
	var msgIDs []string
	var allCrypto []boardcrypto.WrappedKey
	includedMsgSet := make(map[string]bool)

	for {
		raw, err := c.fetchRawMessages(ctx, BoardReadRequest{
			BoardID:  boardID,
			AfterSeq: cursor,
			Limit:    boardRewrapPageSize,
		})
		if err != nil {
			return nil, nil, nil, fmt.Errorf("listing readable messages for re-wrap: %w", err)
		}
		if len(raw.Messages) == 0 {
			break
		}
		for _, wm := range raw.Messages {
			if wm.Seq > cursor {
				cursor = wm.Seq
			}
			// Narrowed messages are never auto re-wrapped.
			if wm.IsNarrowed {
				continue
			}
			env, err := wm.Envelope.toCryptoEnvelope()
			if err != nil {
				return nil, nil, nil, err
			}
			wk, err := c.rewrapEnvelope(ctx, id, boardID, env, wm.MyKey, wm.Rewrapped, targetCert, now)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("re-wrapping message %s: %w", wm.MsgID, err)
			}
			msgKeys[wm.MsgID] = boardWireKey{
				RecipientID: wk.RecipientID,
				KEMID:       wk.KEMID,
				KeyVersion:  wk.KeyVersion,
				WrappedDEK:  wk.WrappedDEK,
			}
			msgIDs = append(msgIDs, wm.MsgID)
			includedMsgSet[wm.MsgID] = true
			allCrypto = append(allCrypto, wk)
		}
		if len(raw.Messages) < boardRewrapPageSize {
			break
		}
	}

	arts, err := c.ListArtifacts(ctx, boardID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("listing readable artifacts for re-wrap: %w", err)
	}
	var artKeys []boardWireArtifactRewrap
	var artRefs []string
	for _, am := range arts {
		if am.IsNarrowed {
			continue
		}
		if mode == boardShareHistoryFromSeq && fromSeq > 1 && am.MsgID != "" && !includedMsgSet[am.MsgID] {
			continue
		}
		wa, err := c.fetchRawArtifact(ctx, boardID, am.Name, am.Version)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("fetching artifact %s@%d for re-wrap: %w", am.Name, am.Version, err)
		}
		env, err := wa.Envelope.toCryptoEnvelope()
		if err != nil {
			return nil, nil, nil, err
		}
		wk, err := c.rewrapEnvelope(ctx, id, boardID, env, wa.MyKey, wa.Rewrapped, targetCert, now)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("re-wrapping artifact %s@%d: %w", am.Name, am.Version, err)
		}
		artKeys = append(artKeys, boardWireArtifactRewrap{
			Name:    am.Name,
			Version: am.Version,
			Key: boardWireKey{
				RecipientID: wk.RecipientID,
				KEMID:       wk.KEMID,
				KeyVersion:  wk.KeyVersion,
				WrappedDEK:  wk.WrappedDEK,
			},
		})
		artRefs = append(artRefs, fmt.Sprintf("%s@%d", am.Name, am.Version))
		allCrypto = append(allCrypto, wk)
	}

	grant := &boardcrypto.RewrapGrant{
		TenantID:     id.senderCert.TenantID,
		BoardID:      boardID,
		TargetID:     targetID,
		MsgIDs:       msgIDs,
		ArtifactRefs: artRefs,
		KeysSHA384:   boardcrypto.RewrapKeysDigest(allCrypto),
		Timestamp:    now,
		SenderCert:   id.senderCert,
	}
	if err := boardcrypto.SignGrant(grant, id.signingKey); err != nil {
		return nil, nil, nil, fmt.Errorf("signing re-wrap grant: %w", err)
	}

	wireGrant := &boardWireRewrapGrant{
		TenantID:     grant.TenantID,
		BoardID:      grant.BoardID,
		TargetID:     grant.TargetID,
		MsgIDs:       grant.MsgIDs,
		ArtifactRefs: grant.ArtifactRefs,
		KeysSHA384:   grant.KeysSHA384,
		Timestamp:    grant.Timestamp,
		SenderCert:   grant.SenderCert.Encode(),
		Signature:    grant.Signature,
	}
	return wireGrant, msgKeys, artKeys, nil
}

func (c *BoardClient) rewrapEnvelope(
	ctx context.Context,
	id boardIdentitySnapshot,
	boardID string,
	env *boardcrypto.Envelope,
	myKey boardWireKey,
	rewrapped *boardWireKey,
	targetCert *boardcrypto.BoardIdentityCert,
	now time.Time,
) (boardcrypto.WrappedKey, error) {
	keyVer := myKey.KeyVersion
	if keyVer <= 0 && rewrapped != nil {
		keyVer = rewrapped.KeyVersion
	}
	privKey, kemCert, err := c.kemPrivateKey(ctx, id, keyVer)
	if err != nil {
		return boardcrypto.WrappedKey{}, err
	}
	selfID, err := boardcrypto.RecipientID(kemCert)
	if err != nil {
		return boardcrypto.WrappedKey{}, err
	}
	return boardcrypto.RewrapDEK(env, boardcrypto.OpenParams{
		CAPub:     id.caPub,
		TenantID:  id.senderCert.TenantID,
		BoardID:   boardID,
		SelfID:    selfID,
		SelfKey:   privKey,
		Rewrapped: rewrapped.toCryptoKey(),
	}, targetCert, now)
}

func normalizeAgentRef(defaultNS, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	if strings.Contains(ref, "/") {
		return ref
	}
	if defaultNS == "" {
		return ref
	}
	return defaultNS + "/" + ref
}

func validateBoardID(boardID string) error {
	if strings.TrimSpace(boardID) == "" || strings.ContainsAny(boardID, "/\\\x00?") {
		return errors.New("valid board_id is required")
	}
	return nil
}
