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

package apiserver

// Operator internal Agent Boards API (:8082), plans/agent-boards.md §9.2.
//
// Trust model: only a run's model-router calls these routes, authenticated by
// TokenReview. The caller's identity is derived server-side (ServiceAccount ->
// run -> Agent -> tenant) and never taken from a request body. The operator
// verifies and stores envelopes without decrypting them. It unseals exactly
// one kind of private key for a caller: that caller's own Agent KEM key. The
// tenant audit private key has no route here.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/boardcrypto"
	"github.com/heddles/agent-orca/internal/boards"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/tenancy"
)

const (
	// boardRunHeader names the run the calling router serves.
	boardRunHeader = "X-AgentOrca-Run"
	// maxBoardLongPoll caps a single GET .../messages wait (spec §8.1), well
	// inside internalAPIRequestTimeout.
	maxBoardLongPoll = 25 * time.Second
	// boardPollInterval is the fallback poll while waiting, covering lost or
	// cross-replica notifications.
	boardPollInterval        = 2 * time.Second
	maxBoardBody             = 20 << 20
	boardIDPrefix            = "brd-"
	boardRoleReadWrite       = "read_write"
	boardRoleReadOnly        = "read_only"
	boardKindTask            = "task"
	boardKindStanding        = "standing"
	boardKindWorkflow        = "workflow"
	boardSubArtifacts        = "artifacts"
	boardGrantMaxSkew        = 5 * time.Minute
	defaultIdleSandboxTTLSec = 900
)

// BoardStore is the slice of the PostgreSQL store the board API uses.
type BoardStore interface {
	CreateBoard(ctx context.Context, b postgresql.Board, members []postgresql.BoardMember) (*postgresql.Board, error)
	GetBoard(ctx context.Context, boardID string) (*postgresql.Board, error)
	ListBoardsForMember(ctx context.Context, namespace, agent string, f postgresql.BoardFilter) ([]postgresql.Board, error)
	SetBoardStatus(ctx context.Context, boardID, status string) error
	ListBoardMembers(ctx context.Context, boardID string) ([]postgresql.BoardMember, error)
	AppendBoardMessage(ctx context.Context, boardID string, m postgresql.BoardMessage, keys []postgresql.BoardWrappedKey) (int64, error)
	ListReadableMessages(ctx context.Context, boardID, recipientID string, sinceSeq int64, limit int) ([]postgresql.ReadableMessage, error)
	MessageKeys(ctx context.Context, boardID string, msgIDs []string) (map[string][]postgresql.BoardWrappedKey, error)
	MaxBoardSeq(ctx context.Context, boardID string) (int64, error)
	NextArtifactVersion(ctx context.Context, boardID, name string) (int32, error)
	PutBoardArtifact(ctx context.Context, a postgresql.BoardArtifact, keys []postgresql.BoardWrappedKey) error
	ListReadableArtifacts(ctx context.Context, boardID, recipientID string) ([]postgresql.ArtifactMeta, error)
	GetReadableArtifact(ctx context.Context, boardID, name string, version int32, recipientID string) (*postgresql.ReadableArtifact, error)
	ArtifactKeys(ctx context.Context, boardID, name string, version int32) ([]postgresql.BoardWrappedKey, error)
	InviteBoardMember(ctx context.Context, boardID string, m postgresql.BoardMember, granterRecipientID string,
		msgKeys map[string]postgresql.BoardWrappedKey, artKeys []postgresql.ArtifactRewrap) (int, int, error)
}

var _ BoardStore = (*postgresql.Store)(nil)

// BoardMessageEvent is handed to the wake hook after a message is stored.
type BoardMessageEvent = boards.MessageEvent

// BoardWakeHook schedules wake-on-message (implemented by *boards.WakeDispatcher).
type BoardWakeHook interface {
	MessagePosted(ctx context.Context, ev BoardMessageEvent)
}

// BoardCloseHook is optionally implemented by a BoardWakeHook to cancel
// in-flight wakes and tear down persistent board sandboxes when a board closes.
type BoardCloseHook interface {
	BoardClosed(ctx context.Context, tenantID, boardID string)
}

type memberStateUpdater interface {
	UpdateMemberState(ctx context.Context, boardID, namespace, agent, sandboxName, lastRunID, harnessSession string, lastReadSeq int64) error
}

type executionWakeFinisher interface {
	OnExecutionRunTerminal(ctx context.Context, runID string, succeeded bool, reason string, spendDeltaUSD float64)
}

type boardsBackend struct {
	store    BoardStore
	prov     *boards.Provisioner
	ca       *boardcrypto.CA
	notifier boards.Notifier
	wake     BoardWakeHook
	now      func() time.Time
}

// BoardsRuntime bundles the operator-wide Agent Boards cryptographic, wake and
// pub/sub components wired in cmd/main.go and shared between :8082 and :8083.
type BoardsRuntime struct {
	Provisioner  *boards.Provisioner
	CA           *boardcrypto.CA
	HumanGateway *boards.HumanGateway
	Notifier     boards.Notifier
	Wake         *boards.WakeDispatcher
}

// WithBoards attaches the Agent Boards runtime to UIServer (:8083) so Stage 6
// UI endpoints can unseal tenant audit keys and sign human steering posts.
func (s *UIServer) WithBoards(rt *BoardsRuntime) *UIServer {
	s.boards = rt
	return s
}

// BoardsRuntime returns the attached Agent Boards runtime, or nil when off.
func (s *UIServer) BoardsRuntime() *BoardsRuntime {
	return s.boards
}

// WithBoards enables the board API. Any nil store, provisioner or CA leaves it
// off: every board route then answers 503 and the rest of the server is unaffected.
func (s *Server) WithBoards(store BoardStore, prov *boards.Provisioner, ca *boardcrypto.CA, n boards.Notifier, wake BoardWakeHook) *Server {
	if store == nil || prov == nil || ca == nil {
		return s
	}
	if n == nil {
		n = boards.NewMemNotifier()
	}
	s.boards = &boardsBackend{store: store, prov: prov, ca: ca, notifier: n, wake: wake, now: time.Now}
	return s
}

// apiErr carries an HTTP status out of helpers.
type apiErr struct {
	status int
	msg    string
}

func (e *apiErr) Error() string { return e.msg }

func errf(status int, f string, a ...any) *apiErr { return &apiErr{status, fmt.Sprintf(f, a...)} }

func writeAPIErr(w http.ResponseWriter, err error) {
	var ae *apiErr
	if errors.As(err, &ae) {
		http.Error(w, ae.msg, ae.status)
		return
	}
	switch {
	case errors.Is(err, postgresql.ErrBoardNotFound):
		http.Error(w, "not found", http.StatusNotFound)
	case errors.Is(err, postgresql.ErrBoardClosed):
		http.Error(w, "board is closed", http.StatusConflict)
	case errors.Is(err, postgresql.ErrBoardConflict):
		http.Error(w, "already exists", http.StatusConflict)
	default:
		slog.Error("board API", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func writeBoardJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func readJSON(r *http.Request, v any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBoardBody+1))
	if err != nil {
		return errf(http.StatusBadRequest, "reading body")
	}
	if len(body) > maxBoardBody {
		return errf(http.StatusRequestEntityTooLarge, "request body too large")
	}
	if err := json.Unmarshal(body, v); err != nil {
		return errf(http.StatusBadRequest, "invalid JSON: %v", err)
	}
	return nil
}

// ---- caller resolution ----

// boardCaller is the authenticated run behind a board request.
type boardCaller struct {
	ctx      context.Context // scoped to the caller's tenant for every store call
	tenantID string
	tc       *agentorcav1alpha1.TenantConfig
	scope    boards.TenantScope
	kem      string
	ns       string
	runID    string
	run      *agentorcav1alpha1.AgentRun
	agent    *agentorcav1alpha1.Agent
	peer     boards.Peer
}

func (c *boardCaller) name() string        { return c.agent.Name }
func (c *boardCaller) id() string          { return c.ns + "/" + c.agent.Name }
func (c *boardCaller) recipientID() string { return agentBase(c.ns, c.agent.Name) }

func agentBase(ns, name string) string { return "agent:" + ns + "/" + name }

// splitVersioned splits "<base>:<ver>" (boardcrypto's recipient form).
func splitVersioned(id string) (string, int32, error) {
	i := strings.LastIndexByte(id, ':')
	if i <= 0 {
		return "", 0, fmt.Errorf("recipient %q has no key version", id)
	}
	v, err := strconv.ParseInt(id[i+1:], 10, 32)
	if err != nil || v <= 0 {
		return "", 0, fmt.Errorf("recipient %q has a bad key version", id)
	}
	return id[:i], int32(v), nil
}

func versioned(base string, ver int32) string { return base + ":" + strconv.FormatInt(int64(ver), 10) }

// resolveBoardCaller authenticates the request and resolves its run, Agent and
// tenant. It answers the error itself and returns nil on failure.
func (s *Server) resolveBoardCaller(w http.ResponseWriter, r *http.Request) *boardCaller {
	if s.boards == nil {
		http.Error(w, "agent boards are not enabled on this platform", http.StatusServiceUnavailable)
		return nil
	}
	token := extractBearer(r)
	if token == "" {
		writeOperatorAuthFailure(w, true, nil)
		return nil
	}
	user, err := s.validateToken(r.Context(), token)
	if err != nil {
		writeOperatorAuthFailure(w, false, err)
		return nil
	}
	c, err := s.boardCallerFor(r.Context(), user, r.Header.Get(boardRunHeader))
	if err != nil {
		writeAPIErr(w, err)
		return nil
	}
	return c
}

func (s *Server) boardCallerFor(ctx context.Context, user, runName string) (*boardCaller, error) {
	rest, ok := strings.CutPrefix(user, "system:serviceaccount:")
	if !ok {
		return nil, errf(http.StatusForbidden, "forbidden")
	}
	ns, sa, ok := strings.Cut(rest, ":")
	if !ok || runName == "" {
		return nil, errf(http.StatusBadRequest, "%s header is required", boardRunHeader)
	}
	// Execution-store runs have no AgentRun CRD; resolving them the same way as
	// getAgentRun keeps warm-pod, resumed and child runs on one identity path.
	var run agentorcav1alpha1.AgentRun
	if err := s.crdClient.Get(ctx, client.ObjectKey{Name: runName, Namespace: ns}, &run); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, err
		}
		er, found, eerr := s.getExecutionRunAsCRD(ctx, ns, runName)
		if eerr != nil {
			return nil, eerr
		}
		if !found {
			return nil, errf(http.StatusNotFound, "run not found")
		}
		run = *er
	}
	var agent agentorcav1alpha1.Agent
	if err := s.crdClient.Get(ctx, client.ObjectKey{Name: run.Spec.AgentRef, Namespace: ns}, &agent); err != nil {
		return nil, errf(http.StatusForbidden, "forbidden")
	}
	if sa != agentServiceAccount(&agent) {
		return nil, errf(http.StatusForbidden, "forbidden")
	}
	tc, err := s.tenantForNamespace(ctx, ns, sa)
	if err != nil {
		return nil, err
	}
	tid := tenancy.TenantIDOf(tc)
	c := &boardCaller{
		ctx: postgresql.WithTenant(ctx, tid), tenantID: tid, tc: tc, scope: boards.TenantScopeFromConfig(tc),
		kem: boardsKEM(tc), ns: ns, runID: run.Name, run: &run, agent: &agent,
		peer: boards.Peer{Namespace: ns, Name: agent.Name, Boards: agent.Spec.Boards},
	}
	if boards.EffectivePolicy(c.peer, c.scope.DefaultPolicy) == agentorcav1alpha1.BoardPolicyIsolated {
		return nil, errf(http.StatusForbidden, "this agent's board policy is isolated")
	}
	if d := boards.CanCommunicate(c.scope, c.peer, c.peer); !d.Allowed {
		return nil, errf(http.StatusForbidden, "%s", d.Reason)
	}
	return c, nil
}

func boardsKEM(tc *agentorcav1alpha1.TenantConfig) string {
	if tc.Spec.Boards != nil && tc.Spec.Boards.KEM != "" {
		return tc.Spec.Boards.KEM
	}
	return agentorcav1alpha1.BoardKEMHybrid
}

// tenantForNamespace maps a ServiceAccount's namespace to its tenant with the
// same rule as the external-auth path: the one claimant, or when several share
// the namespace the one named like the ServiceAccount.
func (s *Server) tenantForNamespace(ctx context.Context, ns, sa string) (*agentorcav1alpha1.TenantConfig, error) {
	var list agentorcav1alpha1.TenantConfigList
	if err := s.crdClient.List(ctx, &list); err != nil {
		return nil, err
	}
	var claimants []*agentorcav1alpha1.TenantConfig
	for i := range list.Items {
		tc := &list.Items[i]
		if tc.DeletionTimestamp.IsZero() && slices.Contains(tc.Spec.AllowedNamespaces, ns) {
			claimants = append(claimants, tc)
		}
	}
	pick := (*agentorcav1alpha1.TenantConfig)(nil)
	switch len(claimants) {
	case 0:
	case 1:
		pick = claimants[0]
	default:
		for _, tc := range claimants {
			if tc.Name == sa {
				pick = tc
			}
		}
	}
	if pick == nil || tenancy.TenantIDOf(pick) == "" {
		return nil, errf(http.StatusForbidden, "namespace %q does not resolve to a tenant", ns)
	}
	return pick, nil
}

// peerFor resolves "<name>" (caller's namespace) or "<ns>/<name>" to a Peer.
func (s *Server) peerFor(ctx context.Context, defaultNS, ref string) (boards.Peer, error) {
	ns, name := defaultNS, ref
	if before, after, ok := strings.Cut(ref, "/"); ok {
		ns, name = before, after
	}
	var a agentorcav1alpha1.Agent
	if err := s.crdClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &a); err != nil {
		if apierrors.IsNotFound(err) {
			return boards.Peer{}, errf(http.StatusNotFound, "agent %s/%s not found", ns, name)
		}
		return boards.Peer{}, err
	}
	return boards.Peer{Namespace: ns, Name: name, Boards: a.Spec.Boards}, nil
}

// requireMember loads the board and the caller's membership. A non-member gets
// 404, so board existence is not revealed.
func (s *Server) requireMember(c *boardCaller, boardID string, needWrite bool) (*postgresql.Board, []postgresql.BoardMember, error) {
	b, err := s.boards.store.GetBoard(c.ctx, boardID)
	if err != nil {
		return nil, nil, err
	}
	members, err := s.boards.store.ListBoardMembers(c.ctx, boardID)
	if err != nil {
		return nil, nil, err
	}
	for _, m := range members {
		if m.Namespace == c.ns && m.AgentName == c.name() {
			if needWrite && m.Role != boardRoleReadWrite {
				return nil, nil, errf(http.StatusForbidden, "read-only board member")
			}
			return b, members, nil
		}
	}
	return nil, nil, postgresql.ErrBoardNotFound
}

// ---- wire types ----

type wireKey struct {
	RecipientID string `json:"recipientId"` // versioned: agent:<ns>/<name>:<ver> or audit:<tenant>:<ver>
	KEMID       uint16 `json:"kemId"`
	KeyVersion  int32  `json:"keyVersion"`
	WrappedDEK  []byte `json:"wrappedDek"`
}

type wireEnvelope struct {
	Header      []byte    `json:"header"`
	Ciphertext  []byte    `json:"ciphertext"`
	WrappedKeys []wireKey `json:"wrappedKeys"`
	Signature   []byte    `json:"signature"`
	SenderCert  []byte    `json:"senderCert"`
}

func (w wireEnvelope) toEnvelope() (*boardcrypto.Envelope, error) {
	cert, err := boardcrypto.DecodeCert(w.SenderCert)
	if err != nil {
		return nil, errf(http.StatusBadRequest, "bad sender cert: %v", err)
	}
	keys := make([]boardcrypto.WrappedKey, len(w.WrappedKeys))
	for i, k := range w.WrappedKeys {
		keys[i] = boardcrypto.WrappedKey{RecipientID: k.RecipientID, KEMID: k.KEMID, KeyVersion: k.KeyVersion, WrappedDEK: k.WrappedDEK}
	}
	return &boardcrypto.Envelope{HeaderBytes: w.Header, Ciphertext: w.Ciphertext, WrappedKeys: keys, Signature: w.Signature, SenderCert: cert}, nil
}

func toWireKey(k postgresql.BoardWrappedKey) wireKey {
	return wireKey{RecipientID: versioned(k.RecipientID, k.KeyVersion), KEMID: k.KEMID, KeyVersion: k.KeyVersion, WrappedDEK: k.WrappedDEK}
}

// readerEnvelope rebuilds the envelope a reader verifies from stored parts. The
// stored keys split into the originally signed set (recipients named in the
// header) and invite re-wraps (everything else, returned to its holder only).
func readerEnvelope(header, ct, sig, cert []byte, keys []postgresql.BoardWrappedKey, selfBase string) (wireEnvelope, *wireKey, error) {
	h, err := boardcrypto.DecodeHeader(header)
	if err != nil {
		return wireEnvelope{}, nil, err
	}
	inHeader := map[string]bool{}
	for _, r := range h.Recipients {
		inHeader[r] = true
	}
	env := wireEnvelope{Header: header, Ciphertext: ct, Signature: sig, SenderCert: cert}
	var rewrapped *wireKey
	for _, k := range keys {
		wk := toWireKey(k)
		if inHeader[wk.RecipientID] {
			env.WrappedKeys = append(env.WrappedKeys, wk)
		} else if k.RecipientID == selfBase {
			c := wk
			rewrapped = &c
		}
	}
	return env, rewrapped, nil
}

type wireCert struct {
	Version int32  `json:"version"`
	KEMID   uint16 `json:"kemId"`
	Cert    []byte `json:"cert"`
}

func toWireCert(c *boardcrypto.BoardIdentityCert) wireCert {
	return wireCert{Version: c.KeyVersion, KEMID: c.KEMID, Cert: c.Encode()}
}

// ---- identity endpoints ----

func (s *Server) handleIdentity(w http.ResponseWriter, r *http.Request) {
	c := s.resolveBoardCaller(w, r)
	if c == nil {
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/identity/caller":
		// The model-router forwards the bearer a request to /mcp or /v1/boards
		// arrived with. Reaching this point means it belongs to this run's
		// agent and that agent may use boards.
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && r.URL.Path == "/identity/cert":
		s.identityCert(w, r, c)
	case r.Method == http.MethodGet && r.URL.Path == "/identity/kem-key":
		s.identityKEMKey(w, r, c)
	case r.Method == http.MethodGet && r.URL.Path == "/identity/keys":
		s.identityKeys(w, r, c)
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

// auditCert returns the tenant's active audit KEM cert, provisioning it first
// if needed. Only the PUBLIC certificate ever leaves this package.
func (s *Server) auditCert(c *boardCaller) (*boardcrypto.BoardIdentityCert, error) {
	return s.boards.prov.EnsureTenantAuditKey(c.ctx, s.boards.ca, c.tenantID, c.kem)
}

// POST /identity/cert: certify the router's ephemeral ML-DSA-87 key and hand
// back everything it needs to seal: its own KEM cert, the audit cert, the CA key.
func (s *Server) identityCert(w http.ResponseWriter, r *http.Request, c *boardCaller) {
	var req struct {
		PublicKey []byte `json:"publicKey"`
	}
	if err := readJSON(r, &req); err != nil {
		writeAPIErr(w, err)
		return
	}
	if err := boardcrypto.ValidateVerifyKey(req.PublicKey); err != nil {
		http.Error(w, "publicKey is not an ML-DSA-87 public key", http.StatusBadRequest)
		return
	}
	timeout := 5 * time.Minute
	if c.run.Spec.Timeout != nil && c.run.Spec.Timeout.Duration > 0 {
		timeout = c.run.Spec.Timeout.Duration
	}
	cert, err := boards.IssueAgentCert(s.boards.ca, s.boards.now(), boards.AgentCertTTL(timeout), c.tenantID, c.ns, c.name(), c.runID, req.PublicKey)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	kem, err := s.boards.prov.EnsureAgentKEMKey(c.ctx, s.boards.ca, c.tenantID, c.ns, c.name(), c.kem)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	audit, err := s.auditCert(c)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	writeBoardJSON(w, http.StatusOK, map[string]any{
		"caKeyId": s.boards.ca.KeyID, "caPublicKey": s.boards.ca.PublicKey(),
		"cert": cert.Encode(), "kem": toWireCert(kem), "audit": toWireCert(audit),
	})
}

// GET /identity/kem-key?version=<v>: the caller's OWN agent KEM private key
// (0/absent = active), so a rotated agent can still open older messages. The
// identity comes from the authenticated run, so there is no way to name
// another agent, and no route unseals the tenant audit key.
func (s *Server) identityKEMKey(w http.ResponseWriter, r *http.Request, c *boardCaller) {
	var ver int32
	if v := r.URL.Query().Get("version"); v != "" {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil || n < 0 {
			http.Error(w, "bad version", http.StatusBadRequest)
			return
		}
		ver = int32(n)
	}
	if ver == 0 {
		if _, err := s.boards.prov.EnsureAgentKEMKey(c.ctx, s.boards.ca, c.tenantID, c.ns, c.name(), c.kem); err != nil {
			writeAPIErr(w, err)
			return
		}
	}
	key, cert, err := s.boards.prov.OpenAgentKEMKey(c.ctx, c.tenantID, c.ns, c.name(), ver)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	priv, err := key.Bytes()
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	defer clear(priv)
	writeBoardJSON(w, http.StatusOK, map[string]any{
		"version": cert.KeyVersion, "kemId": cert.KEMID, "privateKey": priv, "cert": cert.Encode(),
	})
}

// GET /identity/keys?agents=<ref>,<ref>: public KEM certs of the peers the
// caller may talk to, plus the active audit cert. Peers that are unknown,
// isolated or not mutually allowed are listed in "denied" without a reason.
func (s *Server) identityKeys(w http.ResponseWriter, r *http.Request, c *boardCaller) {
	refs := splitList(r.URL.Query().Get("agents"))
	type peerCert struct {
		Agent string `json:"agent"`
		wireCert
	}
	out := struct {
		Agents []peerCert `json:"agents"`
		Audit  wireCert   `json:"audit"`
		Denied []string   `json:"denied,omitempty"`
	}{Agents: []peerCert{}}
	for _, ref := range refs {
		peer, err := s.peerFor(c.ctx, c.ns, ref)
		if err != nil || !boards.CanCommunicate(c.scope, c.peer, peer).Allowed {
			out.Denied = append(out.Denied, ref)
			continue
		}
		cert, err := s.boards.prov.EnsureAgentKEMKey(c.ctx, s.boards.ca, c.tenantID, peer.Namespace, peer.Name, c.kem)
		if err != nil {
			writeAPIErr(w, err)
			return
		}
		out.Agents = append(out.Agents, peerCert{Agent: peer.ID(), wireCert: toWireCert(cert)})
	}
	audit, err := s.auditCert(c)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	out.Audit = toWireCert(audit)
	writeBoardJSON(w, http.StatusOK, out)
}

func splitList(v string) []string {
	var out []string
	for p := range strings.SplitSeq(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// ---- envelope verification (write path) ----

type verifiedWrite struct {
	header  boardcrypto.CanonicalHeader
	keys    []postgresql.BoardWrappedKey // unversioned recipient IDs
	agentTo []string                     // "<ns>/<name>" recipients other than the sender
}

// verifyBoardWrite is the :8082 write gate for messages and artifacts. It
// checks the ML-DSA-87 signature and Board CA cert, binds the sender to the
// authenticated run, enforces membership and bilateral policy for every agent
// recipient, and requires the tenant's ACTIVE audit wrap. Nothing is decrypted.
func (s *Server) verifyBoardWrite(c *boardCaller, boardID string, members []postgresql.BoardMember, w wireEnvelope, kind string) (*verifiedWrite, error) {
	env, err := w.toEnvelope()
	if err != nil {
		return nil, err
	}
	audit, err := s.auditCert(c)
	if err != nil {
		return nil, err
	}
	h, cert, err := boardcrypto.VerifyForWrite(env, boardcrypto.WriteParams{
		CAPub: s.boards.ca.PublicKey(), TenantID: c.tenantID, BoardID: boardID,
		ActiveAuditVersion: audit.KeyVersion, Now: s.boards.now(),
	})
	switch {
	case errors.Is(err, boardcrypto.ErrMissingAudit):
		return nil, errf(http.StatusUnprocessableEntity, "the tenant's active audit key wrap (audit:%s:%d) is required", c.tenantID, audit.KeyVersion)
	case err != nil:
		return nil, errf(http.StatusBadRequest, "envelope rejected: %v", err)
	}
	if h.Kind != kind {
		return nil, errf(http.StatusBadRequest, "envelope kind is %q, want %q", h.Kind, kind)
	}
	if h.SenderType != boardcrypto.SenderAgent || cert.PrincipalType != boardcrypto.PrincipalAgent {
		return nil, errf(http.StatusForbidden, "agents may not post as another principal type")
	}
	if cert.TenantID != c.tenantID || cert.Namespace != c.ns || cert.AgentName != c.name() || cert.RunID != c.runID {
		return nil, errf(http.StatusForbidden, "sender cert does not match the authenticated run")
	}

	recipientCerts, agentTo, err := s.resolveWriteRecipients(c, members, h, audit)
	if err != nil {
		return nil, err
	}

	out := &verifiedWrite{header: h, agentTo: agentTo, keys: make([]postgresql.BoardWrappedKey, 0, len(env.WrappedKeys))}
	for _, k := range env.WrappedKeys {
		rc := recipientCerts[k.RecipientID]
		if rc == nil || k.KEMID != rc.KEMID || k.KeyVersion != rc.KeyVersion {
			return nil, errf(http.StatusBadRequest, "wrapped key for %s does not match its certified KEM", k.RecipientID)
		}
		base, ver, err := splitVersioned(k.RecipientID)
		if err != nil || ver != rc.KeyVersion {
			return nil, errf(http.StatusBadRequest, "wrapped key for %s has bad version", k.RecipientID)
		}
		out.keys = append(out.keys, postgresql.BoardWrappedKey{RecipientID: base, KEMID: k.KEMID, KeyVersion: ver, WrappedDEK: k.WrappedDEK})
	}
	return out, nil
}

func (s *Server) resolveWriteRecipients(
	c *boardCaller,
	members []postgresql.BoardMember,
	h boardcrypto.CanonicalHeader,
	audit *boardcrypto.BoardIdentityCert,
) (map[string]*boardcrypto.BoardIdentityCert, []string, error) {
	memberIDs := make(map[string]bool, len(members))
	for _, m := range members {
		memberIDs[agentBase(m.Namespace, m.AgentName)] = true
	}
	recipientCerts := make(map[string]*boardcrypto.BoardIdentityCert, len(h.Recipients))
	covered := make(map[string]bool, len(h.Recipients))
	var agentTo []string
	auditID := boardcrypto.AuditRecipientID(c.tenantID, audit.KeyVersion)
	for _, rid := range h.Recipients {
		if rid == auditID {
			recipientCerts[rid] = audit
			continue
		}
		base, ver, err := splitVersioned(rid)
		if err != nil || !strings.HasPrefix(base, "agent:") {
			return nil, nil, errf(http.StatusUnprocessableEntity, "recipient %q is not allowed (only members and the active audit key)", rid)
		}
		if !memberIDs[base] {
			return nil, nil, errf(http.StatusBadRequest, "recipient %s is not a board member", base)
		}
		if covered[base] {
			return nil, nil, errf(http.StatusBadRequest, "duplicate recipient %s", base)
		}
		ref := strings.TrimPrefix(base, "agent:")
		peer, err := s.peerFor(c.ctx, c.ns, ref)
		if err != nil {
			return nil, nil, err
		}
		if d := boards.CanCommunicate(c.scope, c.peer, peer); !d.Allowed {
			return nil, nil, errf(http.StatusForbidden, "recipient %s: %s", ref, d.Reason)
		}
		kc, err := s.boards.prov.LookupAgentKEMCert(c.ctx, c.tenantID, peer.Namespace, peer.Name, ver)
		if err != nil {
			return nil, nil, errf(http.StatusBadRequest, "recipient %s has no key version %d", ref, ver)
		}
		recipientCerts[rid] = kc
		covered[base] = true
		if base != c.recipientID() {
			agentTo = append(agentTo, ref)
		}
	}
	if !covered[c.recipientID()] {
		return nil, nil, errf(http.StatusBadRequest, "the sender must also be a recipient")
	}
	narrowed := false
	for id := range memberIDs {
		if !covered[id] {
			narrowed = true
			break
		}
	}
	if h.IsNarrowed != narrowed {
		return nil, nil, errf(http.StatusBadRequest, "is_narrowed is %v but the recipients %s every board member", h.IsNarrowed, map[bool]string{true: "exclude", false: "cover"}[narrowed])
	}
	return recipientCerts, agentTo, nil
}

// ---- board wire types ----

type wireBoardMember struct {
	Agent       string    `json:"agent"`
	Namespace   string    `json:"namespace"`
	AgentName   string    `json:"agentName"`
	Role        string    `json:"role"`
	AddedBy     string    `json:"addedBy"`
	LastReadSeq int64     `json:"lastReadSeq"`
	JoinedAt    time.Time `json:"joinedAt"`
}

type wireBoard struct {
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
	Members           []wireBoardMember `json:"members,omitempty"`
}

func toWireBoard(b postgresql.Board, members []postgresql.BoardMember) wireBoard {
	out := wireBoard{
		ID: b.ID, TenantID: b.TenantID, Namespace: b.Namespace, Name: b.Name, Topic: b.Topic, Kind: b.Kind,
		RootRunID: b.RootRunID, WorkflowName: b.WorkflowName, CreatedByType: b.CreatedByType, CreatedByID: b.CreatedByID,
		Status: b.Status, MaxWakes: b.MaxWakes, WakeCount: b.WakeCount, BudgetMaxUSD: b.BudgetMaxUSD, SpentUSD: b.SpentUSD,
		IdleSandboxTTLSec: b.IdleSandboxTTLSec, NextSeq: b.NextSeq, CreatedAt: b.CreatedAt, UpdatedAt: b.UpdatedAt, ClosedAt: b.ClosedAt,
	}
	if len(members) > 0 {
		out.Members = make([]wireBoardMember, 0, len(members))
		for _, m := range members {
			out.Members = append(out.Members, wireBoardMember{
				Agent: m.Namespace + "/" + m.AgentName, Namespace: m.Namespace, AgentName: m.AgentName,
				Role: m.Role, AddedBy: m.AddedBy, LastReadSeq: m.LastReadSeq, JoinedAt: m.JoinedAt,
			})
		}
	}
	return out
}

type wireMessage struct {
	Seq         int64        `json:"seq"`
	MsgID       string       `json:"msgId"`
	SenderType  string       `json:"senderType"`
	SenderID    string       `json:"senderId"`
	SenderRunID string       `json:"senderRunId,omitempty"`
	IsNarrowed  bool         `json:"isNarrowed"`
	CreatedAt   time.Time    `json:"createdAt"`
	Envelope    wireEnvelope `json:"envelope"`
	Rewrapped   *wireKey     `json:"rewrapped,omitempty"`
	MyKey       wireKey      `json:"myKey"`
}

type wireArtifactMeta struct {
	Name            string    `json:"name"`
	Version         int32     `json:"version"`
	ContentType     string    `json:"contentType"`
	SizeBytes       int64     `json:"sizeBytes"`
	PlaintextSHA384 string    `json:"plaintextSha384"`
	IsNarrowed      bool      `json:"isNarrowed"`
	MsgID           string    `json:"msgId,omitempty"`
	CreatedAt       time.Time `json:"createdAt"`
}

type wireArtifact struct {
	BoardID         string       `json:"boardId"`
	Name            string       `json:"name"`
	Version         int32        `json:"version"`
	ContentType     string       `json:"contentType"`
	SizeBytes       int64        `json:"sizeBytes"`
	PlaintextSHA384 string       `json:"plaintextSha384"`
	IsNarrowed      bool         `json:"isNarrowed"`
	MsgID           string       `json:"msgId,omitempty"`
	CreatedAt       time.Time    `json:"createdAt"`
	Envelope        wireEnvelope `json:"envelope"`
	Rewrapped       *wireKey     `json:"rewrapped,omitempty"`
	MyKey           wireKey      `json:"myKey"`
}

type wireRewrapGrant struct {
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

type wireArtifactRewrap struct {
	Name    string  `json:"name"`
	Version int32   `json:"version"`
	Key     wireKey `json:"key"`
}

// ---- /boards routing ----

func (s *Server) handleBoards(w http.ResponseWriter, r *http.Request) {
	c := s.resolveBoardCaller(w, r)
	if c == nil {
		return
	}
	if r.URL.Path == "/boards" || r.URL.Path == "/boards/" {
		switch r.Method {
		case http.MethodPost:
			s.createBoard(w, r, c)
		case http.MethodGet:
			s.listBoards(w, r, c)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/boards/"), "/")
	boardID := parts[0]
	if boardID == "" {
		http.Error(w, "board ID required", http.StatusBadRequest)
		return
	}
	if len(parts) == 1 {
		if r.Method == http.MethodGet {
			s.getBoard(w, c, boardID)
			return
		}
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch parts[1] {
	case "messages":
		s.handleBoardMessagesRoute(w, r, c, boardID, parts[2:])
	case "invite":
		if len(parts) == 2 && r.Method == http.MethodPost {
			s.inviteBoardMember(w, r, c, boardID)
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	case boardSubArtifacts:
		s.handleBoardArtifactsRoute(w, r, c, boardID, parts[2:])
	case "close":
		if len(parts) == 2 && r.Method == http.MethodPost {
			s.closeBoard(w, c, boardID)
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func (s *Server) handleBoardMessagesRoute(w http.ResponseWriter, r *http.Request, c *boardCaller, boardID string, tail []string) {
	if len(tail) != 0 {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.listBoardMessages(w, r, c, boardID)
	case http.MethodPost:
		s.postBoardMessage(w, r, c, boardID)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleBoardArtifactsRoute(w http.ResponseWriter, r *http.Request, c *boardCaller, boardID string, tail []string) {
	switch len(tail) {
	case 0:
		switch r.Method {
		case http.MethodGet:
			s.listBoardArtifacts(w, c, boardID)
		case http.MethodPost:
			s.postBoardArtifact(w, r, c, boardID)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	case 1:
		if tail[0] != "" && r.Method == http.MethodGet {
			s.getBoardArtifact(w, r, c, boardID, tail[0])
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	case 2:
		if tail[0] != "" && tail[1] == "next-version" && r.Method == http.MethodGet {
			s.nextBoardArtifactVersion(w, c, boardID, tail[0])
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func tenantBoardDefaults(tc *agentorcav1alpha1.TenantConfig) (maxWakes, idleTTLSec int32) {
	maxWakes = agentorcav1alpha1.DefaultMaxWakesPerBoard
	idleTTLSec = defaultIdleSandboxTTLSec
	if tc != nil && tc.Spec.Boards != nil {
		if tc.Spec.Boards.MaxWakesPerBoard > 0 {
			maxWakes = tc.Spec.Boards.MaxWakesPerBoard
		}
		if tc.Spec.Boards.IdleSandboxTTL != nil && tc.Spec.Boards.IdleSandboxTTL.Duration > 0 {
			idleTTLSec = int32(tc.Spec.Boards.IdleSandboxTTL.Duration / time.Second)
		}
	}
	return maxWakes, idleTTLSec
}

// POST /boards: create a board with policy-checked initial members.
func (s *Server) createBoard(w http.ResponseWriter, r *http.Request, c *boardCaller) {
	var req struct {
		Name         string   `json:"name"`
		Topic        string   `json:"topic"`
		Kind         string   `json:"kind"`
		Members      []string `json:"members"`
		MaxWakes     int32    `json:"maxWakes"`
		BudgetMaxUSD float64  `json:"budgetMaxUsd"`
	}
	if err := readJSON(r, &req); err != nil {
		writeAPIErr(w, err)
		return
	}
	topic := strings.TrimSpace(req.Topic)
	if topic == "" {
		http.Error(w, "topic is required", http.StatusBadRequest)
		return
	}
	kind := req.Kind
	if kind == "" {
		kind = boardKindTask
	}
	if kind != boardKindTask && kind != boardKindStanding && kind != boardKindWorkflow {
		http.Error(w, "kind must be task, standing, or workflow", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(req.Name)
	if kind == boardKindStanding && name == "" {
		http.Error(w, "name is required for standing boards", http.StatusBadRequest)
		return
	}
	if req.BudgetMaxUSD < 0 {
		http.Error(w, "budgetMaxUsd must be non-negative", http.StatusBadRequest)
		return
	}
	tenantMaxWakes, idleTTLSec := tenantBoardDefaults(c.tc)
	maxWakes := req.MaxWakes
	if maxWakes < 0 {
		http.Error(w, "maxWakes must be non-negative", http.StatusBadRequest)
		return
	}
	if maxWakes == 0 {
		maxWakes = tenantMaxWakes
	} else if maxWakes > tenantMaxWakes {
		http.Error(w, fmt.Sprintf("maxWakes exceeds tenant limit (%d)", tenantMaxWakes), http.StatusBadRequest)
		return
	}

	members := make([]postgresql.BoardMember, 0, len(req.Members)+1)
	seen := map[string]bool{c.id(): true}
	members = append(members, postgresql.BoardMember{
		Namespace: c.ns, AgentName: c.name(), Role: boardRoleReadWrite, AddedBy: c.id(),
	})
	for _, ref := range req.Members {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		peer, err := s.peerFor(c.ctx, c.ns, ref)
		if err != nil {
			writeAPIErr(w, err)
			return
		}
		if seen[peer.ID()] {
			continue
		}
		if d := boards.CanCommunicate(c.scope, c.peer, peer); !d.Allowed {
			http.Error(w, fmt.Sprintf("member %s: %s", peer.ID(), d.Reason), http.StatusForbidden)
			return
		}
		seen[peer.ID()] = true
		members = append(members, postgresql.BoardMember{
			Namespace: peer.Namespace, AgentName: peer.Name, Role: boardRoleReadWrite, AddedBy: c.id(),
		})
	}

	rootRun := ""
	if kind == boardKindTask {
		rootRun = c.runID
	}
	created, err := s.boards.store.CreateBoard(c.ctx, postgresql.Board{
		ID:                boardIDPrefix + uuid.NewString(),
		TenantID:          c.tenantID,
		Namespace:         c.ns,
		Name:              name,
		Topic:             topic,
		Kind:              kind,
		RootRunID:         rootRun,
		CreatedByType:     boardcrypto.SenderAgent,
		CreatedByID:       c.id(),
		Status:            postgresql.BoardOpen,
		MaxWakes:          maxWakes,
		BudgetMaxUSD:      req.BudgetMaxUSD,
		IdleSandboxTTLSec: idleTTLSec,
	}, members)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	storedMembers, err := s.boards.store.ListBoardMembers(c.ctx, created.ID)
	if err != nil {
		storedMembers = members
	}
	writeBoardJSON(w, http.StatusCreated, toWireBoard(*created, storedMembers))
}

// GET /boards: list boards the caller is a member of.
func (s *Server) listBoards(w http.ResponseWriter, r *http.Request, c *boardCaller) {
	status := r.URL.Query().Get("status")
	if status != "" && status != postgresql.BoardOpen && status != postgresql.BoardPaused && status != postgresql.BoardClosed {
		http.Error(w, "invalid status filter", http.StatusBadRequest)
		return
	}
	limit, err := parseNonNegInt(r.URL.Query().Get("limit"), 100)
	if err != nil {
		http.Error(w, "bad limit", http.StatusBadRequest)
		return
	}
	items, err := s.boards.store.ListBoardsForMember(c.ctx, c.ns, c.name(), postgresql.BoardFilter{Status: status, Limit: limit})
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	out := make([]wireBoard, 0, len(items))
	for _, b := range items {
		out = append(out, toWireBoard(b, nil))
	}
	writeBoardJSON(w, http.StatusOK, map[string]any{"boards": out})
}

// GET /boards/{id}: fetch board metadata and members.
func (s *Server) getBoard(w http.ResponseWriter, c *boardCaller, boardID string) {
	b, members, err := s.requireMember(c, boardID, false)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	writeBoardJSON(w, http.StatusOK, toWireBoard(*b, members))
}

// GET /boards/{id}/messages?after_seq=N&limit=M&wait=S: read readable messages
// with optional long-poll (strictly capped at 25s) woken early via Notifier.
func (s *Server) listBoardMessages(w http.ResponseWriter, r *http.Request, c *boardCaller, boardID string) {
	if _, _, err := s.requireMember(c, boardID, false); err != nil {
		writeAPIErr(w, err)
		return
	}
	afterSeq, err := parseNonNegInt64(r.URL.Query().Get("after_seq"), 0)
	if err != nil {
		http.Error(w, "bad after_seq", http.StatusBadRequest)
		return
	}
	limit, err := parseNonNegInt(r.URL.Query().Get("limit"), 100)
	if err != nil {
		http.Error(w, "bad limit", http.StatusBadRequest)
		return
	}
	waitDur, err := parseBoardWait(r.URL.Query().Get("wait"))
	if err != nil {
		http.Error(w, "bad wait", http.StatusBadRequest)
		return
	}

	items, err := s.fetchReadableMessages(c, boardID, afterSeq, limit)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	if len(items) == 0 && waitDur > 0 {
		items, err = s.waitForBoardMessages(r.Context(), c, boardID, afterSeq, limit, waitDur)
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			writeAPIErr(w, err)
			return
		}
	}
	if len(items) > 0 {
		if updater, ok := s.boards.store.(memberStateUpdater); ok {
			lastSeq := items[len(items)-1].Seq
			if uerr := updater.UpdateMemberState(c.ctx, boardID, c.ns, c.name(), "", "", "", lastSeq); uerr != nil {
				slog.Warn("updating board member last_read_seq failed", "board", boardID, "agent", c.id(), "err", uerr)
			}
		}
	}
	maxSeq, err := s.boards.store.MaxBoardSeq(c.ctx, boardID)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	writeBoardJSON(w, http.StatusOK, map[string]any{
		"boardId": boardID, "messages": items, "maxSeq": maxSeq,
	})
}

func (s *Server) fetchReadableMessages(c *boardCaller, boardID string, afterSeq int64, limit int) ([]wireMessage, error) {
	msgs, err := s.boards.store.ListReadableMessages(c.ctx, boardID, c.recipientID(), afterSeq, limit)
	if err != nil {
		return nil, err
	}
	if len(msgs) == 0 {
		return []wireMessage{}, nil
	}
	ids := make([]string, len(msgs))
	for i, m := range msgs {
		ids[i] = m.MsgID
	}
	allKeys, err := s.boards.store.MessageKeys(c.ctx, boardID, ids)
	if err != nil {
		return nil, err
	}
	out := make([]wireMessage, 0, len(msgs))
	for _, m := range msgs {
		env, rewrapped, err := readerEnvelope(m.CanonicalHeader, m.Ciphertext, m.Signature, m.SenderCert, allKeys[m.MsgID], c.recipientID())
		if err != nil {
			return nil, err
		}
		out = append(out, wireMessage{
			Seq: m.Seq, MsgID: m.MsgID, SenderType: m.SenderType, SenderID: m.SenderID,
			SenderRunID: m.SenderRunID, IsNarrowed: m.IsNarrowed, CreatedAt: m.CreatedAt,
			Envelope: env, Rewrapped: rewrapped, MyKey: toWireKey(m.Key),
		})
	}
	return out, nil
}

func (s *Server) waitForBoardMessages(reqCtx context.Context, c *boardCaller, boardID string, afterSeq int64, limit int, waitDur time.Duration) ([]wireMessage, error) {
	var events <-chan boards.Event
	if s.boards.notifier != nil {
		ch, cancel, err := s.boards.notifier.Subscribe(reqCtx, c.tenantID, boardID)
		if err != nil {
			slog.Warn("board long-poll subscribe failed, falling back to polling", "board", boardID, "err", err)
		} else {
			events = ch
			defer cancel()
		}
	}
	// Re-check after subscribing so an event published concurrently is not missed.
	items, err := s.fetchReadableMessages(c, boardID, afterSeq, limit)
	if err != nil || len(items) > 0 {
		return items, err
	}

	timer := time.NewTimer(waitDur)
	defer timer.Stop()
	ticker := time.NewTicker(boardPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-reqCtx.Done():
			return nil, reqCtx.Err()
		case <-timer.C:
			return s.fetchReadableMessages(c, boardID, afterSeq, limit)
		case <-events:
			items, err := s.fetchReadableMessages(c, boardID, afterSeq, limit)
			if err != nil || len(items) > 0 {
				return items, err
			}
		case <-ticker.C:
			items, err := s.fetchReadableMessages(c, boardID, afterSeq, limit)
			if err != nil || len(items) > 0 {
				return items, err
			}
		}
	}
}

// POST /boards/{id}/messages: verify signature + audit wrap + policy, store
// atomically, publish wakeup notification, and invoke wake hook.
func (s *Server) postBoardMessage(w http.ResponseWriter, r *http.Request, c *boardCaller, boardID string) {
	b, members, err := s.requireMember(c, boardID, true)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	if b.Status == postgresql.BoardClosed {
		writeAPIErr(w, postgresql.ErrBoardClosed)
		return
	}
	var req struct {
		Envelope wireEnvelope `json:"envelope"`
		Wake     *bool        `json:"wake,omitempty"`
	}
	if err := readJSON(r, &req); err != nil {
		writeAPIErr(w, err)
		return
	}
	vw, err := s.verifyBoardWrite(c, boardID, members, req.Envelope, boardcrypto.KindMessage)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	if vw.header.MsgID == "" {
		http.Error(w, "header msgId is required", http.StatusBadRequest)
		return
	}
	seq, err := s.boards.store.AppendBoardMessage(c.ctx, boardID, postgresql.BoardMessage{
		BoardID:         boardID,
		MsgID:           vw.header.MsgID,
		TenantID:        c.tenantID,
		SenderType:      vw.header.SenderType,
		SenderID:        vw.header.SenderID,
		SenderRunID:     vw.header.SenderRun,
		RecipientsHash:  vw.header.RecipientsHash,
		IsNarrowed:      vw.header.IsNarrowed,
		CanonicalHeader: req.Envelope.Header,
		Ciphertext:      req.Envelope.Ciphertext,
		Signature:       req.Envelope.Signature,
		SenderCert:      req.Envelope.SenderCert,
	}, vw.keys)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	if s.boards.notifier != nil {
		if pubErr := s.boards.notifier.Publish(r.Context(), c.tenantID, boards.Event{
			BoardID: boardID, Seq: seq, MsgID: vw.header.MsgID, To: vw.agentTo,
		}); pubErr != nil {
			slog.Warn("publishing board message wakeup", "board", boardID, "err", pubErr)
		}
	}
	if s.boards.wake != nil {
		wake := len(vw.agentTo) > 0
		if req.Wake != nil {
			wake = *req.Wake
		}
		s.boards.wake.MessagePosted(c.ctx, BoardMessageEvent{
			TenantID: c.tenantID, BoardID: boardID, Seq: seq, MsgID: vw.header.MsgID,
			Sender: c.id(), To: vw.agentTo, Wake: wake, IsNarrowed: vw.header.IsNarrowed,
		})
	}
	writeBoardJSON(w, http.StatusCreated, map[string]any{
		"boardId": boardID, "seq": seq, "msgId": vw.header.MsgID,
	})
}

// POST /boards/{id}/invite: add a policy-allowed peer, optionally sharing
// non-narrowed history via a caller-signed RewrapGrant.
func (s *Server) inviteBoardMember(w http.ResponseWriter, r *http.Request, c *boardCaller, boardID string) {
	b, _, err := s.requireMember(c, boardID, true)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	if b.Status != postgresql.BoardOpen {
		writeAPIErr(w, postgresql.ErrBoardClosed)
		return
	}
	var req struct {
		Agent        string               `json:"agent"`
		Role         string               `json:"role"`
		ShareHistory bool                 `json:"shareHistory"`
		Grant        *wireRewrapGrant     `json:"grant,omitempty"`
		MessageKeys  map[string]wireKey   `json:"messageKeys,omitempty"`
		ArtifactKeys []wireArtifactRewrap `json:"artifactKeys,omitempty"`
	}
	if err := readJSON(r, &req); err != nil {
		writeAPIErr(w, err)
		return
	}
	if strings.TrimSpace(req.Agent) == "" {
		http.Error(w, "agent is required", http.StatusBadRequest)
		return
	}
	role := req.Role
	if role == "" {
		role = boardRoleReadWrite
	}
	if role != boardRoleReadWrite && role != boardRoleReadOnly {
		http.Error(w, "role must be read_write or read_only", http.StatusBadRequest)
		return
	}
	peer, err := s.peerFor(c.ctx, c.ns, strings.TrimSpace(req.Agent))
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	if d := boards.CanCommunicate(c.scope, c.peer, peer); !d.Allowed {
		http.Error(w, d.Reason, http.StatusForbidden)
		return
	}

	var pgMsgKeys map[string]postgresql.BoardWrappedKey
	var pgArtKeys []postgresql.ArtifactRewrap
	if req.ShareHistory {
		pgMsgKeys, pgArtKeys, err = s.verifyRewrapGrant(c, boardID, peer, req.Grant, req.MessageKeys, req.ArtifactKeys)
		if err != nil {
			writeAPIErr(w, err)
			return
		}
	} else if req.Grant != nil || len(req.MessageKeys) > 0 || len(req.ArtifactKeys) > 0 {
		http.Error(w, "shareHistory must be true to submit re-wrapped keys", http.StatusBadRequest)
		return
	}

	member := postgresql.BoardMember{
		Namespace: peer.Namespace, AgentName: peer.Name, Role: role, AddedBy: c.id(),
	}
	msgs, arts, err := s.boards.store.InviteBoardMember(c.ctx, boardID, member, c.recipientID(), pgMsgKeys, pgArtKeys)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	writeBoardJSON(w, http.StatusOK, map[string]any{
		"boardId": boardID, "agent": peer.ID(), "role": role,
		"rewrappedMessages": msgs, "rewrappedArtifacts": arts,
	})
}

func (s *Server) verifyRewrapGrant(
	c *boardCaller,
	boardID string,
	peer boards.Peer,
	wg *wireRewrapGrant,
	msgKeys map[string]wireKey,
	artKeys []wireArtifactRewrap,
) (map[string]postgresql.BoardWrappedKey, []postgresql.ArtifactRewrap, error) {
	if wg == nil {
		return nil, nil, errf(http.StatusBadRequest, "grant is required when shareHistory is true")
	}
	cert, err := boardcrypto.DecodeCert(wg.SenderCert)
	if err != nil {
		return nil, nil, errf(http.StatusBadRequest, "bad grant sender cert: %v", err)
	}
	grant := &boardcrypto.RewrapGrant{
		TenantID: wg.TenantID, BoardID: wg.BoardID, TargetID: wg.TargetID,
		MsgIDs: wg.MsgIDs, ArtifactRefs: wg.ArtifactRefs, KeysSHA384: wg.KeysSHA384,
		Timestamp: wg.Timestamp, SenderCert: cert, Signature: wg.Signature,
	}
	now := s.boards.now()
	if err := boardcrypto.VerifyGrant(grant, s.boards.ca.PublicKey(), c.tenantID, boardID, now); err != nil {
		return nil, nil, errf(http.StatusBadRequest, "grant rejected: %v", err)
	}
	if cert.TenantID != c.tenantID || cert.Namespace != c.ns || cert.AgentName != c.name() || cert.RunID != c.runID {
		return nil, nil, errf(http.StatusForbidden, "grant sender cert does not match the authenticated run")
	}
	if d := now.Sub(grant.Timestamp); d > boardGrantMaxSkew || d < -boardGrantMaxSkew {
		return nil, nil, errf(http.StatusBadRequest, "grant timestamp outside allowed skew")
	}
	targetBase, targetVer, err := splitVersioned(grant.TargetID)
	if err != nil || targetBase != agentBase(peer.Namespace, peer.Name) {
		return nil, nil, errf(http.StatusBadRequest, "grant target %q does not match invited agent %s", grant.TargetID, peer.ID())
	}
	targetCert, err := s.boards.prov.LookupAgentKEMCert(c.ctx, c.tenantID, peer.Namespace, peer.Name, targetVer)
	if err != nil {
		return nil, nil, errf(http.StatusBadRequest, "invited agent %s has no key version %d", peer.ID(), targetVer)
	}

	allCrypto := make([]boardcrypto.WrappedKey, 0, len(msgKeys)+len(artKeys))
	gotMsgIDs := make([]string, 0, len(msgKeys))
	pgMsgKeys := make(map[string]postgresql.BoardWrappedKey, len(msgKeys))
	for msgID, wk := range msgKeys {
		if wk.RecipientID != grant.TargetID || wk.KEMID != targetCert.KEMID || wk.KeyVersion != targetVer || len(wk.WrappedDEK) == 0 {
			return nil, nil, errf(http.StatusBadRequest, "bad re-wrapped key for message %s", msgID)
		}
		gotMsgIDs = append(gotMsgIDs, msgID)
		allCrypto = append(allCrypto, boardcrypto.WrappedKey{
			RecipientID: wk.RecipientID, KEMID: wk.KEMID, KeyVersion: wk.KeyVersion, WrappedDEK: wk.WrappedDEK,
		})
		pgMsgKeys[msgID] = postgresql.BoardWrappedKey{
			RecipientID: targetBase, KEMID: wk.KEMID, KeyVersion: targetVer, WrappedDEK: wk.WrappedDEK,
		}
	}
	gotArtRefs := make([]string, 0, len(artKeys))
	pgArtKeys := make([]postgresql.ArtifactRewrap, 0, len(artKeys))
	for _, a := range artKeys {
		if a.Key.RecipientID != grant.TargetID || a.Key.KEMID != targetCert.KEMID || a.Key.KeyVersion != targetVer || len(a.Key.WrappedDEK) == 0 {
			return nil, nil, errf(http.StatusBadRequest, "bad re-wrapped key for artifact %s@%d", a.Name, a.Version)
		}
		gotArtRefs = append(gotArtRefs, fmt.Sprintf("%s@%d", a.Name, a.Version))
		allCrypto = append(allCrypto, boardcrypto.WrappedKey{
			RecipientID: a.Key.RecipientID, KEMID: a.Key.KEMID, KeyVersion: a.Key.KeyVersion, WrappedDEK: a.Key.WrappedDEK,
		})
		pgArtKeys = append(pgArtKeys, postgresql.ArtifactRewrap{
			Name: a.Name, Version: a.Version,
			Key: postgresql.BoardWrappedKey{
				RecipientID: targetBase, KEMID: a.Key.KEMID, KeyVersion: targetVer, WrappedDEK: a.Key.WrappedDEK,
			},
		})
	}
	if !equalStringSet(gotMsgIDs, grant.MsgIDs) || !equalStringSet(gotArtRefs, grant.ArtifactRefs) {
		return nil, nil, errf(http.StatusBadRequest, "submitted re-wrapped items do not match the signed grant")
	}
	if boardcrypto.RewrapKeysDigest(allCrypto) != grant.KeysSHA384 {
		return nil, nil, errf(http.StatusBadRequest, "re-wrapped keys digest does not match the signed grant")
	}
	return pgMsgKeys, pgArtKeys, nil
}

func equalStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	sa := append([]string(nil), a...)
	sb := append([]string(nil), b...)
	sort.Strings(sa)
	sort.Strings(sb)
	return slices.Equal(sa, sb)
}

// POST /boards/{id}/artifacts: verify signature + active audit wrap, version
// via NextArtifactVersion, and persist artifact + unversioned wrapped keys.
func (s *Server) postBoardArtifact(w http.ResponseWriter, r *http.Request, c *boardCaller, boardID string) {
	b, members, err := s.requireMember(c, boardID, true)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	if b.Status == postgresql.BoardClosed {
		writeAPIErr(w, postgresql.ErrBoardClosed)
		return
	}
	var req struct {
		Envelope wireEnvelope `json:"envelope"`
	}
	if err := readJSON(r, &req); err != nil {
		writeAPIErr(w, err)
		return
	}
	vw, err := s.verifyBoardWrite(c, boardID, members, req.Envelope, boardcrypto.KindArtifact)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	if err := validateArtifactName(vw.header.ArtifactName); err != nil {
		writeAPIErr(w, err)
		return
	}
	if vw.header.ArtifactVersion < 0 {
		http.Error(w, "artifact version must be non-negative", http.StatusBadRequest)
		return
	}
	nextVer, err := s.boards.store.NextArtifactVersion(c.ctx, boardID, vw.header.ArtifactName)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	ver := nextVer
	if vw.header.ArtifactVersion > 0 {
		if vw.header.ArtifactVersion != nextVer {
			http.Error(w, fmt.Sprintf("artifact %q expected version %d, got %d", vw.header.ArtifactName, nextVer, vw.header.ArtifactVersion), http.StatusConflict)
			return
		}
		ver = vw.header.ArtifactVersion
	}
	ct := vw.header.ContentType
	if ct == "" {
		ct = "text/plain"
	}
	if err := s.boards.store.PutBoardArtifact(c.ctx, postgresql.BoardArtifact{
		BoardID:         boardID,
		Name:            vw.header.ArtifactName,
		Version:         ver,
		TenantID:        c.tenantID,
		MsgID:           vw.header.MsgID,
		ContentType:     ct,
		SizeBytes:       vw.header.SizeBytes,
		PlaintextSHA384: vw.header.PlaintextSHA384,
		IsNarrowed:      vw.header.IsNarrowed,
		CanonicalHeader: req.Envelope.Header,
		Ciphertext:      req.Envelope.Ciphertext,
		Signature:       req.Envelope.Signature,
		SenderCert:      req.Envelope.SenderCert,
	}, vw.keys); err != nil {
		writeAPIErr(w, err)
		return
	}
	writeBoardJSON(w, http.StatusCreated, map[string]any{
		"boardId": boardID, "name": vw.header.ArtifactName, "version": ver,
		"contentType": ct, "sizeBytes": vw.header.SizeBytes, "plaintextSha384": vw.header.PlaintextSHA384,
	})
}

// GET /boards/{id}/artifacts: list artifact versions readable by the caller.
func (s *Server) listBoardArtifacts(w http.ResponseWriter, c *boardCaller, boardID string) {
	if _, _, err := s.requireMember(c, boardID, false); err != nil {
		writeAPIErr(w, err)
		return
	}
	items, err := s.boards.store.ListReadableArtifacts(c.ctx, boardID, c.recipientID())
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	out := make([]wireArtifactMeta, 0, len(items))
	for _, a := range items {
		out = append(out, wireArtifactMeta{
			Name: a.Name, Version: a.Version, ContentType: a.ContentType, SizeBytes: a.SizeBytes,
			PlaintextSHA384: a.PlaintextSHA384, IsNarrowed: a.IsNarrowed, MsgID: a.MsgID, CreatedAt: a.CreatedAt,
		})
	}
	writeBoardJSON(w, http.StatusOK, map[string]any{"boardId": boardID, "artifacts": out})
}

// GET /boards/{id}/artifacts/{name}?version=<v>: fetch one readable artifact
// version (0/absent = latest readable version) with its verifiable envelope.
func (s *Server) getBoardArtifact(w http.ResponseWriter, r *http.Request, c *boardCaller, boardID, name string) {
	if _, _, err := s.requireMember(c, boardID, false); err != nil {
		writeAPIErr(w, err)
		return
	}
	if err := validateArtifactName(name); err != nil {
		writeAPIErr(w, err)
		return
	}
	ver, err := parseNonNegInt32(r.URL.Query().Get("version"), 0)
	if err != nil {
		http.Error(w, "bad version", http.StatusBadRequest)
		return
	}
	art, err := s.boards.store.GetReadableArtifact(c.ctx, boardID, name, ver, c.recipientID())
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	keys, err := s.boards.store.ArtifactKeys(c.ctx, boardID, art.Name, art.Version)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	env, rewrapped, err := readerEnvelope(art.CanonicalHeader, art.Ciphertext, art.Signature, art.SenderCert, keys, c.recipientID())
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	writeBoardJSON(w, http.StatusOK, wireArtifact{
		BoardID: art.BoardID, Name: art.Name, Version: art.Version, ContentType: art.ContentType,
		SizeBytes: art.SizeBytes, PlaintextSHA384: art.PlaintextSHA384, IsNarrowed: art.IsNarrowed,
		MsgID: art.MsgID, CreatedAt: art.CreatedAt, Envelope: env, Rewrapped: rewrapped, MyKey: toWireKey(art.Key),
	})
}

// GET /boards/{id}/artifacts/{name}/next-version: return the version the next
// artifact write will use so callers can bind it into the signed header.
func (s *Server) nextBoardArtifactVersion(w http.ResponseWriter, c *boardCaller, boardID, name string) {
	if _, _, err := s.requireMember(c, boardID, false); err != nil {
		writeAPIErr(w, err)
		return
	}
	if err := validateArtifactName(name); err != nil {
		writeAPIErr(w, err)
		return
	}
	v, err := s.boards.store.NextArtifactVersion(c.ctx, boardID, name)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	writeBoardJSON(w, http.StatusOK, map[string]any{"boardId": boardID, "name": name, "nextVersion": v})
}

// POST /boards/{id}/close: close an open or paused board.
func (s *Server) closeBoard(w http.ResponseWriter, c *boardCaller, boardID string) {
	b, _, err := s.requireMember(c, boardID, true)
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	if b.Status == postgresql.BoardClosed {
		writeAPIErr(w, postgresql.ErrBoardClosed)
		return
	}
	if err := s.boards.store.SetBoardStatus(c.ctx, boardID, postgresql.BoardClosed); err != nil {
		writeAPIErr(w, err)
		return
	}
	if ch, ok := s.boards.wake.(BoardCloseHook); ok {
		ch.BoardClosed(c.ctx, c.tenantID, boardID)
	}
	writeBoardJSON(w, http.StatusOK, map[string]any{"boardId": boardID, "status": postgresql.BoardClosed})
}

func validateArtifactName(name string) error {
	if name == "" || len(name) > 255 || strings.ContainsAny(name, "/\\\x00") || name == "." || name == ".." || strings.Contains(name, "..") {
		return errf(http.StatusBadRequest, "invalid artifact name")
	}
	return nil
}

func parseNonNegInt(raw string, def int) (int, error) {
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return 0, errors.New("bad int")
	}
	return v, nil
}

func parseNonNegInt32(raw string, def int32) (int32, error) {
	if raw == "" {
		return def, nil
	}
	v, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || v < 0 {
		return 0, errors.New("bad int32")
	}
	return int32(v), nil
}

func parseNonNegInt64(raw string, def int64) (int64, error) {
	if raw == "" {
		return def, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0, errors.New("bad int64")
	}
	return v, nil
}

func parseBoardWait(raw string) (time.Duration, error) {
	if raw == "" {
		return 0, nil
	}
	secs, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(secs) || math.IsInf(secs, 0) || secs < 0 {
		return 0, errors.New("bad wait")
	}
	if secs == 0 {
		return 0, nil
	}
	d := time.Duration(secs * float64(time.Second))
	if d > maxBoardLongPoll {
		return maxBoardLongPoll, nil
	}
	return d, nil
}
