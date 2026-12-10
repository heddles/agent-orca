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
	"crypto/hpke"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/heddles/agent-orca/internal/boardcrypto"
)

const testBoardStatusClosed = "closed"

// fakeBoardsOperator implements a real cryptographic :8082 Agent Boards API
// backend in memory using boardcrypto (Board CA, ML-DSA-87 verification,
// mandatory active tenant audit wrap enforcement, KEM rotation, and RewrapGrant
// verification).
type fakeBoardsOperator struct {
	t        *testing.T
	tenantID string
	ca       *boardcrypto.CA
	srv      *httptest.Server

	mu            sync.Mutex
	tokens        map[string]fakeAgentIdentity // bearer token -> agent identity
	agentKEMs     map[string][]fakeKEMVersion  // "ns/name" -> ordered KEM versions
	auditKEMs     []fakeKEMVersion             // tenant audit KEM versions
	boards        map[string]*fakeBoard
	kemKeyFetches map[string]int // "ns/name:ver" -> fetch count
	rawWrites     []boardWireEnvelope
	tamperNextSig bool
	tamperNextCT  bool
	readDelay     time.Duration
	listDelay     time.Duration
}

type fakeAgentIdentity struct {
	ns   string
	name string
}

type fakeKEMVersion struct {
	version int32
	priv    hpke.PrivateKey
	cert    *boardcrypto.BoardIdentityCert
}

type fakeBoard struct {
	info      BoardInfo
	members   map[string]BoardMemberInfo
	messages  []fakeStoredMessage
	artifacts []fakeStoredArtifact
}

type fakeStoredMessage struct {
	seq         int64
	msgID       string
	senderType  string
	senderID    string
	senderRunID string
	isNarrowed  bool
	createdAt   time.Time
	env         boardWireEnvelope
	rewraps     map[string]boardWireKey // agentBase -> rewrapped key
}

type fakeStoredArtifact struct {
	boardID         string
	name            string
	version         int32
	contentType     string
	sizeBytes       int64
	plaintextSHA384 string
	isNarrowed      bool
	msgID           string
	createdAt       time.Time
	env             boardWireEnvelope
	rewraps         map[string]boardWireKey
}

func newFakeBoardsOperator(t *testing.T, tenantID string) *fakeBoardsOperator {
	t.Helper()
	caKey, err := boardcrypto.GenerateSigningKey()
	if err != nil {
		t.Fatalf("GenerateSigningKey CA: %v", err)
	}
	f := &fakeBoardsOperator{
		t:             t,
		tenantID:      tenantID,
		ca:            boardcrypto.NewCA("ca-test-1", caKey),
		tokens:        make(map[string]fakeAgentIdentity),
		agentKEMs:     make(map[string][]fakeKEMVersion),
		boards:        make(map[string]*fakeBoard),
		kemKeyFetches: make(map[string]int),
	}
	f.rotateAuditKey()
	f.srv = httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeBoardsOperator) registerAgent(ns, name, token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens[token] = fakeAgentIdentity{ns: ns, name: name}
	ref := ns + "/" + name
	if len(f.agentKEMs[ref]) == 0 {
		f.agentKEMs[ref] = []fakeKEMVersion{f.issueAgentKEMLocked(ns, name, 1)}
	}
}

func (f *fakeBoardsOperator) rotateAgentKey(ns, name string) int32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	ref := ns + "/" + name
	nextVer := int32(len(f.agentKEMs[ref]) + 1)
	f.agentKEMs[ref] = append(f.agentKEMs[ref], f.issueAgentKEMLocked(ns, name, nextVer))
	return nextVer
}

func (f *fakeBoardsOperator) rotateAuditKey() int32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	nextVer := int32(len(f.auditKEMs) + 1)
	priv, err := boardcrypto.GenerateKEMKey(boardcrypto.KEMNameHybrid)
	if err != nil {
		f.t.Fatalf("GenerateKEMKey audit: %v", err)
	}
	now := time.Now().UTC()
	cert, err := f.ca.Issue(boardcrypto.BoardIdentityCert{
		CertID:        "audit-cert-" + strconv.Itoa(int(nextVer)),
		PrincipalType: boardcrypto.PrincipalKEMAudit,
		TenantID:      f.tenantID,
		KEMID:         priv.KEM().ID(),
		KeyVersion:    nextVer,
		PublicKey:     priv.PublicKey().Bytes(),
		NotBefore:     now.Add(-time.Hour),
		NotAfter:      now.Add(24 * time.Hour),
	})
	if err != nil {
		f.t.Fatalf("Issue audit cert: %v", err)
	}
	f.auditKEMs = append(f.auditKEMs, fakeKEMVersion{version: nextVer, priv: priv, cert: cert})
	return nextVer
}

func (f *fakeBoardsOperator) activeAuditLocked() fakeKEMVersion {
	return f.auditKEMs[len(f.auditKEMs)-1]
}

func (f *fakeBoardsOperator) activeAgentKEMLocked(ref string) fakeKEMVersion {
	ks := f.agentKEMs[ref]
	return ks[len(ks)-1]
}

func (f *fakeBoardsOperator) issueAgentKEMLocked(ns, name string, ver int32) fakeKEMVersion {
	priv, err := boardcrypto.GenerateKEMKey(boardcrypto.KEMNameHybrid)
	if err != nil {
		f.t.Fatalf("GenerateKEMKey agent: %v", err)
	}
	now := time.Now().UTC()
	cert, err := f.ca.Issue(boardcrypto.BoardIdentityCert{
		CertID:        fmt.Sprintf("kem-%s-%s-v%d", ns, name, ver),
		PrincipalType: boardcrypto.PrincipalKEMAgent,
		TenantID:      f.tenantID,
		Namespace:     ns,
		AgentName:     name,
		KEMID:         priv.KEM().ID(),
		KeyVersion:    ver,
		PublicKey:     priv.PublicKey().Bytes(),
		NotBefore:     now.Add(-time.Hour),
		NotAfter:      now.Add(24 * time.Hour),
	})
	if err != nil {
		f.t.Fatalf("Issue agent KEM cert: %v", err)
	}
	return fakeKEMVersion{version: ver, priv: priv, cert: cert}
}

func (f *fakeBoardsOperator) clientFor(ns, name, runName, token string) *BoardClient {
	f.registerAgent(ns, name, token)
	tokPath := filepath.Join(f.t.TempDir(), name+"-token")
	if err := os.WriteFile(tokPath, []byte(token), 0o600); err != nil {
		f.t.Fatalf("writing token file: %v", err)
	}
	return NewBoardClient(f.srv.URL, tokPath, runName)
}

func (f *fakeBoardsOperator) serveHTTP(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	runName := r.Header.Get(boardRunHeader)
	f.mu.Lock()
	agent, ok := f.tokens[tok]
	f.mu.Unlock()
	if !ok || runName == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/identity/cert":
		f.handleIdentityCert(w, r, agent, runName)
	case r.Method == http.MethodGet && r.URL.Path == "/identity/kem-key":
		f.handleIdentityKEMKey(w, r, agent)
	case r.Method == http.MethodGet && r.URL.Path == "/identity/keys":
		f.handleIdentityKeys(w, r, agent)
	case r.URL.Path == boardAPIPath && r.Method == http.MethodPost:
		f.handleCreateBoard(w, r, agent, runName)
	case r.URL.Path == boardAPIPath && r.Method == http.MethodGet:
		f.handleListBoards(w, r, agent)
	case strings.HasPrefix(r.URL.Path, "/boards/"):
		f.handleBoardSub(w, r, agent, runName)
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func (f *fakeBoardsOperator) handleIdentityCert(w http.ResponseWriter, r *http.Request, agent fakeAgentIdentity, runName string) {
	var req struct {
		PublicKey []byte `json:"publicKey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if err := boardcrypto.ValidateVerifyKey(req.PublicKey); err != nil {
		http.Error(w, "bad mldsa key", http.StatusBadRequest)
		return
	}
	now := time.Now().UTC()
	cert, err := f.ca.Issue(boardcrypto.BoardIdentityCert{
		CertID:        "run-cert-" + uuid.NewString(),
		PrincipalType: boardcrypto.PrincipalAgent,
		TenantID:      f.tenantID,
		Namespace:     agent.ns,
		AgentName:     agent.name,
		RunID:         runName,
		PublicKey:     req.PublicKey,
		NotBefore:     now.Add(-time.Minute),
		NotAfter:      now.Add(time.Hour),
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	f.mu.Lock()
	kem := f.activeAgentKEMLocked(agent.ns + "/" + agent.name)
	audit := f.activeAuditLocked()
	f.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"caKeyId":     f.ca.KeyID,
		"caPublicKey": f.ca.PublicKey(),
		"cert":        cert.Encode(),
		"kem":         boardWireCert{Version: kem.version, KEMID: kem.cert.KEMID, Cert: kem.cert.Encode()},
		"audit":       boardWireCert{Version: audit.version, KEMID: audit.cert.KEMID, Cert: audit.cert.Encode()},
	})
}

func (f *fakeBoardsOperator) handleIdentityKEMKey(w http.ResponseWriter, r *http.Request, agent fakeAgentIdentity) {
	var ver int32
	if raw := r.URL.Query().Get("version"); raw != "" {
		v, _ := strconv.ParseInt(raw, 10, 32)
		ver = int32(v)
	}
	ref := agent.ns + "/" + agent.name
	f.mu.Lock()
	ks := f.agentKEMs[ref]
	var picked *fakeKEMVersion
	if ver == 0 {
		picked = &ks[len(ks)-1]
	} else {
		for i := range ks {
			if ks[i].version == ver {
				picked = &ks[i]
				break
			}
		}
	}
	if picked != nil {
		f.kemKeyFetches[fmt.Sprintf("%s:%d", ref, picked.version)]++
	}
	f.mu.Unlock()
	if picked == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	privBytes, err := picked.priv.Bytes()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"version":    picked.version,
		"kemId":      picked.cert.KEMID,
		"privateKey": privBytes,
		"cert":       picked.cert.Encode(),
	})
}

func (f *fakeBoardsOperator) handleIdentityKeys(w http.ResponseWriter, r *http.Request, agent fakeAgentIdentity) {
	refs := strings.Split(r.URL.Query().Get("agents"), ",")
	type peerResp struct {
		Agent string `json:"agent"`
		boardWireCert
	}
	out := struct {
		Agents []peerResp    `json:"agents"`
		Audit  boardWireCert `json:"audit"`
		Denied []string      `json:"denied,omitempty"`
	}{Agents: []peerResp{}}

	f.mu.Lock()
	for _, ref := range refs {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		if !strings.Contains(ref, "/") {
			ref = agent.ns + "/" + ref
		}
		ks, ok := f.agentKEMs[ref]
		if !ok || len(ks) == 0 {
			out.Denied = append(out.Denied, ref)
			continue
		}
		k := ks[len(ks)-1]
		out.Agents = append(out.Agents, peerResp{
			Agent:         ref,
			boardWireCert: boardWireCert{Version: k.version, KEMID: k.cert.KEMID, Cert: k.cert.Encode()},
		})
	}
	audit := f.activeAuditLocked()
	out.Audit = boardWireCert{Version: audit.version, KEMID: audit.cert.KEMID, Cert: audit.cert.Encode()}
	f.mu.Unlock()
	_ = json.NewEncoder(w).Encode(out)
}

func (f *fakeBoardsOperator) handleCreateBoard(w http.ResponseWriter, r *http.Request, agent fakeAgentIdentity, runName string) {
	var req BoardCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	kind := req.Kind
	if kind == "" {
		kind = "task"
	}
	now := time.Now().UTC()
	id := "brd-" + uuid.NewString()
	selfRef := agent.ns + "/" + agent.name
	members := map[string]BoardMemberInfo{
		selfRef: {Agent: selfRef, Namespace: agent.ns, AgentName: agent.name, Role: "read_write", AddedBy: selfRef, JoinedAt: now},
	}
	for _, m := range req.Members {
		ref := normalizeAgentRef(agent.ns, m)
		ns, name, _ := strings.Cut(ref, "/")
		members[ref] = BoardMemberInfo{Agent: ref, Namespace: ns, AgentName: name, Role: "read_write", AddedBy: selfRef, JoinedAt: now}
	}
	b := &fakeBoard{
		info: BoardInfo{
			ID: id, TenantID: f.tenantID, Namespace: agent.ns, Name: req.Name, Topic: req.Topic, Kind: kind,
			RootRunID: runName, CreatedByType: "agent", CreatedByID: selfRef, Status: "open",
			MaxWakes: 20, BudgetMaxUSD: req.BudgetMaxUSD, IdleSandboxTTLSec: 900, CreatedAt: now, UpdatedAt: now,
		},
		members: members,
	}
	f.mu.Lock()
	f.boards[id] = b
	out := b.snapshot()
	f.mu.Unlock()
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(out)
}

func (b *fakeBoard) snapshot() BoardInfo {
	out := b.info
	out.Members = make([]BoardMemberInfo, 0, len(b.members))
	for _, m := range b.members {
		out.Members = append(out.Members, m)
	}
	sort.Slice(out.Members, func(i, j int) bool { return out.Members[i].Agent < out.Members[j].Agent })
	return out
}

func (f *fakeBoardsOperator) handleListBoards(w http.ResponseWriter, r *http.Request, agent fakeAgentIdentity) {
	f.mu.Lock()
	delay := f.listDelay
	f.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	selfRef := agent.ns + "/" + agent.name
	statusFilter := r.URL.Query().Get("status")
	f.mu.Lock()
	var out []BoardInfo
	for _, b := range f.boards {
		if _, ok := b.members[selfRef]; !ok {
			continue
		}
		if statusFilter != "" && b.info.Status != statusFilter {
			continue
		}
		out = append(out, b.info)
	}
	f.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"boards": out})
}

func (f *fakeBoardsOperator) handleBoardSub(w http.ResponseWriter, r *http.Request, agent fakeAgentIdentity, runName string) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/boards/"), "/")
	boardID := parts[0]
	selfRef := agent.ns + "/" + agent.name
	selfBase := "agent:" + selfRef

	f.mu.Lock()
	b, ok := f.boards[boardID]
	if ok {
		_, ok = b.members[selfRef]
	}
	f.mu.Unlock()
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	if len(parts) == 1 && r.Method == http.MethodGet {
		f.mu.Lock()
		out := b.snapshot()
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(out)
		return
	}

	switch parts[1] {
	case "messages":
		if r.Method == http.MethodPost {
			f.handlePostMessage(w, r, b, agent, runName)
			return
		}
		if r.Method == http.MethodGet {
			f.handleGetMessages(w, r, b, selfBase)
			return
		}
	case "invite":
		if r.Method == http.MethodPost {
			f.handleInvite(w, r, b, agent, runName)
			return
		}
	case "close":
		if r.Method == http.MethodPost {
			f.mu.Lock()
			now := time.Now().UTC()
			b.info.Status = testBoardStatusClosed
			b.info.ClosedAt = &now
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(BoardCloseResponse{BoardID: boardID, Status: testBoardStatusClosed})
			return
		}
	case "artifacts":
		switch len(parts) {
		case 2:
			if r.Method == http.MethodPost {
				f.handlePostArtifact(w, r, b, agent, runName)
				return
			}
			if r.Method == http.MethodGet {
				f.handleListArtifacts(w, b, selfBase)
				return
			}
		case 3:
			if r.Method == http.MethodGet {
				f.handleGetArtifact(w, r, b, parts[2], selfBase)
				return
			}
		case 4:
			if parts[3] == "next-version" && r.Method == http.MethodGet {
				f.mu.Lock()
				var maxVer int32
				for _, a := range b.artifacts {
					if a.name == parts[2] && a.version > maxVer {
						maxVer = a.version
					}
				}
				f.mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"boardId": boardID, "name": parts[2], "nextVersion": maxVer + 1})
				return
			}
		}
	}
	http.Error(w, "not found", http.StatusNotFound)
}

func (f *fakeBoardsOperator) handlePostMessage(w http.ResponseWriter, r *http.Request, b *fakeBoard, agent fakeAgentIdentity, runName string) {
	var req struct {
		Envelope boardWireEnvelope `json:"envelope"`
		Wake     *bool             `json:"wake,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	env, err := req.Envelope.toCryptoEnvelope()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	auditVer := f.activeAuditLocked().version
	f.mu.Unlock()

	hdr, cert, err := boardcrypto.VerifyForWrite(env, boardcrypto.WriteParams{
		CAPub:              f.ca.PublicKey(),
		TenantID:           f.tenantID,
		BoardID:            b.info.ID,
		ActiveAuditVersion: auditVer,
		Now:                time.Now().UTC(),
	})
	if errors.Is(err, boardcrypto.ErrMissingAudit) {
		http.Error(w, "missing active audit wrap", http.StatusUnprocessableEntity)
		return
	}
	if err != nil {
		http.Error(w, "verify failed: "+err.Error(), http.StatusBadRequest)
		return
	}
	if cert.Namespace != agent.ns || cert.AgentName != agent.name || cert.RunID != runName {
		http.Error(w, "sender mismatch", http.StatusForbidden)
		return
	}

	f.mu.Lock()
	b.info.NextSeq++
	seq := b.info.NextSeq
	b.messages = append(b.messages, fakeStoredMessage{
		seq: seq, msgID: hdr.MsgID, senderType: hdr.SenderType, senderID: hdr.SenderID,
		senderRunID: hdr.SenderRun, isNarrowed: hdr.IsNarrowed, createdAt: time.Now().UTC(),
		env: req.Envelope, rewraps: make(map[string]boardWireKey),
	})
	f.rawWrites = append(f.rawWrites, req.Envelope)
	f.mu.Unlock()

	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(BoardPostResponse{BoardID: b.info.ID, Seq: seq, MsgID: hdr.MsgID})
}

func (f *fakeBoardsOperator) handleGetMessages(w http.ResponseWriter, r *http.Request, b *fakeBoard, selfBase string) {
	f.mu.Lock()
	delay := f.readDelay
	f.mu.Unlock()
	if delay > 0 && r.URL.Query().Get("wait") != "" {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}

	afterSeq, _ := strconv.ParseInt(r.URL.Query().Get("after_seq"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 100
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]boardWireMessage, 0)
	for _, m := range b.messages {
		if m.seq <= afterSeq {
			continue
		}
		myKey, rewrapped, ok := findStoredKeyFor(m.env.WrappedKeys, m.rewraps, selfBase)
		if !ok {
			continue
		}
		envCopy := cloneWireEnvelope(m.env)
		if f.tamperNextSig && len(envCopy.Signature) > 0 {
			envCopy.Signature[0] ^= 0xff
			f.tamperNextSig = false
		}
		if f.tamperNextCT && len(envCopy.Ciphertext) > 0 {
			envCopy.Ciphertext[len(envCopy.Ciphertext)-1] ^= 0xff
			f.tamperNextCT = false
		}
		out = append(out, boardWireMessage{
			Seq: m.seq, MsgID: m.msgID, SenderType: m.senderType, SenderID: m.senderID,
			SenderRunID: m.senderRunID, IsNarrowed: m.isNarrowed, CreatedAt: m.createdAt,
			Envelope: envCopy, Rewrapped: rewrapped, MyKey: myKey,
		})
		if len(out) >= limit {
			break
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"boardId": b.info.ID, "messages": out, "maxSeq": b.info.NextSeq,
	})
}

func (f *fakeBoardsOperator) handlePostArtifact(w http.ResponseWriter, r *http.Request, b *fakeBoard, agent fakeAgentIdentity, runName string) {
	var req struct {
		Envelope boardWireEnvelope `json:"envelope"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	env, err := req.Envelope.toCryptoEnvelope()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	auditVer := f.activeAuditLocked().version
	f.mu.Unlock()

	hdr, cert, err := boardcrypto.VerifyForWrite(env, boardcrypto.WriteParams{
		CAPub: f.ca.PublicKey(), TenantID: f.tenantID, BoardID: b.info.ID,
		ActiveAuditVersion: auditVer, Now: time.Now().UTC(),
	})
	if errors.Is(err, boardcrypto.ErrMissingAudit) {
		http.Error(w, "missing active audit wrap", http.StatusUnprocessableEntity)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if cert.Namespace != agent.ns || cert.AgentName != agent.name || cert.RunID != runName {
		http.Error(w, "sender mismatch", http.StatusForbidden)
		return
	}

	f.mu.Lock()
	var maxVer int32
	for _, a := range b.artifacts {
		if a.name == hdr.ArtifactName && a.version > maxVer {
			maxVer = a.version
		}
	}
	nextVer := maxVer + 1
	if hdr.ArtifactVersion > 0 && hdr.ArtifactVersion != nextVer {
		f.mu.Unlock()
		http.Error(w, "version conflict", http.StatusConflict)
		return
	}
	b.artifacts = append(b.artifacts, fakeStoredArtifact{
		boardID: b.info.ID, name: hdr.ArtifactName, version: nextVer, contentType: hdr.ContentType,
		sizeBytes: hdr.SizeBytes, plaintextSHA384: hdr.PlaintextSHA384, isNarrowed: hdr.IsNarrowed,
		msgID: hdr.MsgID, createdAt: time.Now().UTC(), env: req.Envelope, rewraps: make(map[string]boardWireKey),
	})
	f.rawWrites = append(f.rawWrites, req.Envelope)
	f.mu.Unlock()

	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(ArtifactPutResponse{
		BoardID: b.info.ID, Name: hdr.ArtifactName, Version: nextVer,
		ContentType: hdr.ContentType, SizeBytes: hdr.SizeBytes, PlaintextSHA384: hdr.PlaintextSHA384,
	})
}

func (f *fakeBoardsOperator) handleListArtifacts(w http.ResponseWriter, b *fakeBoard, selfBase string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]ArtifactMeta, 0)
	for _, a := range b.artifacts {
		if _, _, ok := findStoredKeyFor(a.env.WrappedKeys, a.rewraps, selfBase); !ok {
			continue
		}
		out = append(out, ArtifactMeta{
			Name: a.name, Version: a.version, ContentType: a.contentType, SizeBytes: a.sizeBytes,
			PlaintextSHA384: a.plaintextSHA384, IsNarrowed: a.isNarrowed, MsgID: a.msgID, CreatedAt: a.createdAt,
		})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"boardId": b.info.ID, "artifacts": out})
}

func (f *fakeBoardsOperator) handleGetArtifact(w http.ResponseWriter, r *http.Request, b *fakeBoard, name, selfBase string) {
	ver, _ := strconv.ParseInt(r.URL.Query().Get("version"), 10, 32)
	f.mu.Lock()
	defer f.mu.Unlock()
	var picked *fakeStoredArtifact
	var pickedKey boardWireKey
	var pickedRewrap *boardWireKey
	for i := range b.artifacts {
		a := &b.artifacts[i]
		if a.name != name {
			continue
		}
		if ver > 0 && a.version != int32(ver) {
			continue
		}
		mk, rw, ok := findStoredKeyFor(a.env.WrappedKeys, a.rewraps, selfBase)
		if !ok {
			continue
		}
		if picked == nil || a.version > picked.version {
			picked, pickedKey, pickedRewrap = a, mk, rw
		}
	}
	if picked == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	envCopy := cloneWireEnvelope(picked.env)
	if f.tamperNextSig && len(envCopy.Signature) > 0 {
		envCopy.Signature[0] ^= 0xff
		f.tamperNextSig = false
	}
	_ = json.NewEncoder(w).Encode(boardWireArtifact{
		BoardID: picked.boardID, Name: picked.name, Version: picked.version, ContentType: picked.contentType,
		SizeBytes: picked.sizeBytes, PlaintextSHA384: picked.plaintextSHA384, IsNarrowed: picked.isNarrowed,
		MsgID: picked.msgID, CreatedAt: picked.createdAt, Envelope: envCopy, Rewrapped: pickedRewrap, MyKey: pickedKey,
	})
}

func (f *fakeBoardsOperator) handleInvite(w http.ResponseWriter, r *http.Request, b *fakeBoard, agent fakeAgentIdentity, runName string) {
	var req struct {
		Agent        string                    `json:"agent"`
		Role         string                    `json:"role"`
		ShareHistory bool                      `json:"shareHistory"`
		Grant        *boardWireRewrapGrant     `json:"grant,omitempty"`
		MessageKeys  map[string]boardWireKey   `json:"messageKeys,omitempty"`
		ArtifactKeys []boardWireArtifactRewrap `json:"artifactKeys,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	role := req.Role
	if role == "" {
		role = "read_write"
	}
	targetRef := normalizeAgentRef(agent.ns, req.Agent)
	ns, name, _ := strings.Cut(targetRef, "/")
	targetBase := "agent:" + targetRef

	var rewrappedMsgs, rewrappedArts int
	if req.ShareHistory {
		if req.Grant == nil {
			http.Error(w, "grant required", http.StatusBadRequest)
			return
		}
		cert, err := boardcrypto.DecodeCert(req.Grant.SenderCert)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		grant := &boardcrypto.RewrapGrant{
			TenantID: req.Grant.TenantID, BoardID: req.Grant.BoardID, TargetID: req.Grant.TargetID,
			MsgIDs: req.Grant.MsgIDs, ArtifactRefs: req.Grant.ArtifactRefs, KeysSHA384: req.Grant.KeysSHA384,
			Timestamp: req.Grant.Timestamp, SenderCert: cert, Signature: req.Grant.Signature,
		}
		if err := boardcrypto.VerifyGrant(grant, f.ca.PublicKey(), f.tenantID, b.info.ID, time.Now().UTC()); err != nil {
			http.Error(w, "bad grant: "+err.Error(), http.StatusBadRequest)
			return
		}
		if cert.Namespace != agent.ns || cert.AgentName != agent.name || cert.RunID != runName {
			http.Error(w, "grant sender mismatch", http.StatusForbidden)
			return
		}
		allCrypto := make([]boardcrypto.WrappedKey, 0, len(req.MessageKeys)+len(req.ArtifactKeys))
		for _, wk := range req.MessageKeys {
			allCrypto = append(allCrypto, *wk.toCryptoKey())
		}
		for _, ak := range req.ArtifactKeys {
			allCrypto = append(allCrypto, *ak.Key.toCryptoKey())
		}
		if boardcrypto.RewrapKeysDigest(allCrypto) != grant.KeysSHA384 {
			http.Error(w, "rewrap digest mismatch", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		for i := range b.messages {
			if wk, ok := req.MessageKeys[b.messages[i].msgID]; ok && !b.messages[i].isNarrowed {
				b.messages[i].rewraps[targetBase] = wk
				rewrappedMsgs++
			}
		}
		for _, ak := range req.ArtifactKeys {
			for i := range b.artifacts {
				if b.artifacts[i].name == ak.Name && b.artifacts[i].version == ak.Version && !b.artifacts[i].isNarrowed {
					b.artifacts[i].rewraps[targetBase] = ak.Key
					rewrappedArts++
				}
			}
		}
		f.mu.Unlock()
	}

	f.mu.Lock()
	b.members[targetRef] = BoardMemberInfo{
		Agent: targetRef, Namespace: ns, AgentName: name, Role: role,
		AddedBy: agent.ns + "/" + agent.name, JoinedAt: time.Now().UTC(),
	}
	f.mu.Unlock()
	_ = json.NewEncoder(w).Encode(BoardInviteResponse{
		BoardID: b.info.ID, Agent: targetRef, Role: role,
		RewrappedMessages: rewrappedMsgs, RewrappedArtifacts: rewrappedArts,
	})
}

func findStoredKeyFor(wrapped []boardWireKey, rewraps map[string]boardWireKey, selfBase string) (boardWireKey, *boardWireKey, bool) {
	prefix := selfBase + ":"
	for _, k := range wrapped {
		if strings.HasPrefix(k.RecipientID, prefix) {
			return k, nil, true
		}
	}
	if rw, ok := rewraps[selfBase]; ok {
		c := rw
		return rw, &c, true
	}
	return boardWireKey{}, nil, false
}

func cloneWireEnvelope(in boardWireEnvelope) boardWireEnvelope {
	out := boardWireEnvelope{
		Header:      append([]byte(nil), in.Header...),
		Ciphertext:  append([]byte(nil), in.Ciphertext...),
		Signature:   append([]byte(nil), in.Signature...),
		SenderCert:  append([]byte(nil), in.SenderCert...),
		WrappedKeys: make([]boardWireKey, len(in.WrappedKeys)),
	}
	for i, k := range in.WrappedKeys {
		out.WrappedKeys[i] = boardWireKey{
			RecipientID: k.RecipientID, KEMID: k.KEMID, KeyVersion: k.KeyVersion,
			WrappedDEK: append([]byte(nil), k.WrappedDEK...),
		}
	}
	return out
}

// ---- BoardClient cryptographic tests ----

func TestBoardClient_RoundTripMessageAndArtifactWithAuditWrap(t *testing.T) {
	op := newFakeBoardsOperator(t, "tenant-alpha")
	alice := op.clientFor("team-a", "alice", "run-alice-1", "tok-alice")
	bob := op.clientFor("team-a", "bob", "run-bob-1", "tok-bob")
	ctx := context.Background()

	board, err := alice.CreateBoard(ctx, BoardCreateRequest{
		Topic:   "PQC review",
		Members: []string{"bob"},
	})
	if err != nil {
		t.Fatalf("CreateBoard: %v", err)
	}

	// Put artifact v1 (text) and v2 (binary) and attach ref to a message.
	art1, err := alice.PutArtifact(ctx, ArtifactPutRequest{
		BoardID:     board.ID,
		Name:        "design.md",
		Content:     []byte("# Design\nAll encrypted end-to-end."),
		ContentType: "text/markdown",
	})
	if err != nil {
		t.Fatalf("PutArtifact v1: %v", err)
	}
	if art1.Version != 1 {
		t.Fatalf("artifact version = %d, want 1", art1.Version)
	}

	binPayload := []byte{0xff, 0xfe, 0x00, 0x01, 0x80}
	artBin, err := alice.PutArtifact(ctx, ArtifactPutRequest{
		BoardID:     board.ID,
		Name:        "blob.bin",
		Content:     binPayload,
		ContentType: "application/octet-stream",
	})
	if err != nil {
		t.Fatalf("PutArtifact binary: %v", err)
	}

	postResp, err := alice.PostMessage(ctx, BoardPostRequest{
		BoardID: board.ID,
		Body:    "Hello Bob, review design.md",
		Artifacts: []boardcrypto.ArtifactRef{{
			Name:        art1.Name,
			Version:     art1.Version,
			ContentType: art1.ContentType,
			SHA384:      art1.PlaintextSHA384,
			SizeBytes:   art1.SizeBytes,
		}},
	})
	if err != nil {
		t.Fatalf("PostMessage: %v", err)
	}
	if postResp.Seq != 1 {
		t.Fatalf("seq = %d, want 1", postResp.Seq)
	}

	// Bob reads and decrypts the message.
	readResp, err := bob.ReadMessages(ctx, BoardReadRequest{BoardID: board.ID})
	if err != nil {
		t.Fatalf("ReadMessages: %v", err)
	}
	if len(readResp.Messages) != 1 {
		t.Fatalf("got %d messages, want 1", len(readResp.Messages))
	}
	msg := readResp.Messages[0]
	if !msg.Verified || msg.Body != "Hello Bob, review design.md" || msg.SenderID != "team-a/alice" || len(msg.Artifacts) != 1 {
		t.Fatalf("unexpected decrypted message: %+v", msg)
	}

	// Bob reads text and binary artifacts.
	gotArt, err := bob.GetArtifact(ctx, board.ID, "design.md", 0)
	if err != nil {
		t.Fatalf("GetArtifact text: %v", err)
	}
	if !gotArt.Verified || gotArt.Content != "# Design\nAll encrypted end-to-end." || gotArt.Encoding != "utf-8" {
		t.Fatalf("unexpected text artifact: %+v", gotArt)
	}
	gotBin, err := bob.GetArtifact(ctx, board.ID, "blob.bin", artBin.Version)
	if err != nil {
		t.Fatalf("GetArtifact binary: %v", err)
	}
	if !gotBin.Verified || gotBin.Encoding != "base64" || string(gotBin.RawBytes) != string(binPayload) {
		t.Fatalf("unexpected binary artifact: %+v", gotBin)
	}

	// Verify mandatory active Tenant Audit wrap on EVERY written envelope by
	// actually decrypting every stored message & artifact with the tenant audit key!
	op.mu.Lock()
	writes := append([]boardWireEnvelope(nil), op.rawWrites...)
	audit := op.activeAuditLocked()
	op.mu.Unlock()
	if len(writes) != 3 {
		t.Fatalf("expected 3 written envelopes, got %d", len(writes))
	}
	auditID := boardcrypto.AuditRecipientID("tenant-alpha", audit.version)
	for i, w := range writes {
		env, err := w.toCryptoEnvelope()
		if err != nil {
			t.Fatalf("write %d toCryptoEnvelope: %v", i, err)
		}
		pt, _, err := boardcrypto.Open(env, boardcrypto.OpenParams{
			CAPub: op.ca.PublicKey(), TenantID: "tenant-alpha", BoardID: board.ID,
			SelfID: auditID, SelfKey: audit.priv,
		})
		if err != nil || len(pt) == 0 {
			t.Fatalf("write %d could not be decrypted by active tenant audit key: %v", i, err)
		}
	}
}

func TestBoardClient_KEMRotationHistoricalDecryptionAndCache(t *testing.T) {
	op := newFakeBoardsOperator(t, "tenant-rot")
	alice := op.clientFor("ns", "alice", "run-a", "tok-a")
	bob := op.clientFor("ns", "bob", "run-b", "tok-b")
	ctx := context.Background()

	board, err := alice.CreateBoard(ctx, BoardCreateRequest{Topic: "rotation", Members: []string{"bob"}})
	if err != nil {
		t.Fatalf("CreateBoard: %v", err)
	}

	// Message 1 + artifact v1 sealed under Bob's KEM v1.
	if _, err := alice.PostMessage(ctx, BoardPostRequest{BoardID: board.ID, Body: "under-v1"}); err != nil {
		t.Fatalf("PostMessage v1: %v", err)
	}
	if _, err := alice.PutArtifact(ctx, ArtifactPutRequest{BoardID: board.ID, Name: "notes.txt", Content: []byte("art-v1")}); err != nil {
		t.Fatalf("PutArtifact v1: %v", err)
	}

	// Rotate Bob's KEM key to v2 AND rotate Tenant Audit key to v2.
	if ver := op.rotateAgentKey("ns", "bob"); ver != 2 {
		t.Fatalf("rotated bob KEM to %d, want 2", ver)
	}
	if ver := op.rotateAuditKey(); ver != 2 {
		t.Fatalf("rotated audit KEM to %d, want 2", ver)
	}

	// Message 2 sealed under Bob's KEM v2 and Tenant Audit v2.
	if _, err := alice.PostMessage(ctx, BoardPostRequest{BoardID: board.ID, Body: "under-v2"}); err != nil {
		t.Fatalf("PostMessage v2: %v", err)
	}

	// Bob decrypts BOTH pre-rotation (v1) and post-rotation (v2) messages!
	resp, err := bob.ReadMessages(ctx, BoardReadRequest{BoardID: board.ID})
	if err != nil {
		t.Fatalf("ReadMessages after rotation: %v", err)
	}
	if len(resp.Messages) != 2 || resp.Messages[0].Body != "under-v1" || resp.Messages[1].Body != "under-v2" {
		t.Fatalf("unexpected messages after rotation: %+v", resp.Messages)
	}
	// Bob also decrypts pre-rotation artifact v1 using cached KEM v1!
	art, err := bob.GetArtifact(ctx, board.ID, "notes.txt", 1)
	if err != nil || art.Content != "art-v1" {
		t.Fatalf("GetArtifact v1: %v, %+v", err, art)
	}

	// Read again: KEM v1 and v2 must come from cache (only 1 fetch each).
	if _, err := bob.ReadMessages(ctx, BoardReadRequest{BoardID: board.ID}); err != nil {
		t.Fatalf("second ReadMessages: %v", err)
	}
	op.mu.Lock()
	v1Fetches := op.kemKeyFetches["ns/bob:1"]
	v2Fetches := op.kemKeyFetches["ns/bob:2"]
	op.mu.Unlock()
	if v1Fetches != 1 || v2Fetches != 1 {
		t.Fatalf("expected 1 fetch per KEM version (cached thereafter), got v1=%d v2=%d", v1Fetches, v2Fetches)
	}
}

func TestBoardClient_RejectsTamperedMLDSASignatureAndCiphertext(t *testing.T) {
	op := newFakeBoardsOperator(t, "tenant-tamper")
	alice := op.clientFor("ns", "alice", "run-a", "tok-a")
	bob := op.clientFor("ns", "bob", "run-b", "tok-b")
	ctx := context.Background()

	board, err := alice.CreateBoard(ctx, BoardCreateRequest{Topic: "tamper", Members: []string{"bob"}})
	if err != nil {
		t.Fatalf("CreateBoard: %v", err)
	}
	if _, err := alice.PostMessage(ctx, BoardPostRequest{BoardID: board.ID, Body: "authentic"}); err != nil {
		t.Fatalf("PostMessage: %v", err)
	}
	if _, err := alice.PutArtifact(ctx, ArtifactPutRequest{BoardID: board.ID, Name: "doc.txt", Content: []byte("clean")}); err != nil {
		t.Fatalf("PutArtifact: %v", err)
	}

	// Tampered ML-DSA-87 signature on message MUST fail verification.
	op.mu.Lock()
	op.tamperNextSig = true
	op.mu.Unlock()
	if _, err := bob.ReadMessages(ctx, BoardReadRequest{BoardID: board.ID}); !errors.Is(err, boardcrypto.ErrVerifyFailed) {
		t.Fatalf("tampered message sig error = %v, want ErrVerifyFailed", err)
	}

	// Tampered ciphertext on message MUST fail verification.
	op.mu.Lock()
	op.tamperNextCT = true
	op.mu.Unlock()
	if _, err := bob.ReadMessages(ctx, BoardReadRequest{BoardID: board.ID}); !errors.Is(err, boardcrypto.ErrVerifyFailed) {
		t.Fatalf("tampered ciphertext error = %v, want ErrVerifyFailed", err)
	}

	// Tampered ML-DSA-87 signature on artifact MUST fail verification.
	op.mu.Lock()
	op.tamperNextSig = true
	op.mu.Unlock()
	if _, err := bob.GetArtifact(ctx, board.ID, "doc.txt", 1); !errors.Is(err, boardcrypto.ErrVerifyFailed) {
		t.Fatalf("tampered artifact sig error = %v, want ErrVerifyFailed", err)
	}
}

func TestBoardClient_InviteShareHistoryRewrapsNonNarrowedOnly(t *testing.T) {
	op := newFakeBoardsOperator(t, "tenant-inv")
	alice := op.clientFor("ns", "alice", "run-a", "tok-a")
	bob := op.clientFor("ns", "bob", "run-b", "tok-b")
	carol := op.clientFor("ns", "carol", "run-c", "tok-c")
	dave := op.clientFor("ns", "dave", "run-d", "tok-d")
	ctx := context.Background()

	board, err := alice.CreateBoard(ctx, BoardCreateRequest{Topic: "invite test", Members: []string{"bob"}})
	if err != nil {
		t.Fatalf("CreateBoard: %v", err)
	}
	// Seq 1: public (all members)
	if _, err := alice.PostMessage(ctx, BoardPostRequest{BoardID: board.ID, Body: "public-1"}); err != nil {
		t.Fatalf("PostMessage 1: %v", err)
	}
	// Seq 2: narrowed to alice only (excluded from auto re-wrap!)
	if _, err := alice.PostMessage(ctx, BoardPostRequest{BoardID: board.ID, Body: "secret-alice", To: []string{"alice"}}); err != nil {
		t.Fatalf("PostMessage 2: %v", err)
	}
	// Seq 3: public (all members)
	if _, err := alice.PostMessage(ctx, BoardPostRequest{BoardID: board.ID, Body: "public-3"}); err != nil {
		t.Fatalf("PostMessage 3: %v", err)
	}
	// Public artifact + narrowed artifact
	if _, err := alice.PutArtifact(ctx, ArtifactPutRequest{BoardID: board.ID, Name: "shared.txt", Content: []byte("shared-data")}); err != nil {
		t.Fatalf("PutArtifact shared: %v", err)
	}
	if _, err := alice.PutArtifact(ctx, ArtifactPutRequest{BoardID: board.ID, Name: "private.txt", Content: []byte("alice-only"), To: []string{"alice"}}); err != nil {
		t.Fatalf("PutArtifact private: %v", err)
	}

	// Invite Carol with share_history="all": gets seq 1, seq 3, and shared.txt (NOT seq 2 or private.txt).
	invCarol, err := alice.InviteMember(ctx, BoardInviteRequest{
		BoardID: board.ID, Agent: "carol", Role: "read_write", ShareHistory: "all",
	})
	if err != nil {
		t.Fatalf("InviteMember carol: %v", err)
	}
	if invCarol.RewrappedMessages != 2 || invCarol.RewrappedArtifacts != 1 {
		t.Fatalf("carol rewrap counts = msgs:%d arts:%d, want 2 and 1", invCarol.RewrappedMessages, invCarol.RewrappedArtifacts)
	}

	carolMsgs, err := carol.ReadMessages(ctx, BoardReadRequest{BoardID: board.ID})
	if err != nil {
		t.Fatalf("carol ReadMessages: %v", err)
	}
	if len(carolMsgs.Messages) != 2 || carolMsgs.Messages[0].Body != "public-1" || carolMsgs.Messages[1].Body != "public-3" {
		t.Fatalf("carol messages = %+v, want [public-1, public-3]", carolMsgs.Messages)
	}
	carolArt, err := carol.GetArtifact(ctx, board.ID, "shared.txt", 1)
	if err != nil || carolArt.Content != "shared-data" {
		t.Fatalf("carol GetArtifact shared.txt: %v, %+v", err, carolArt)
	}
	if _, err := carol.GetArtifact(ctx, board.ID, "private.txt", 1); err == nil {
		t.Fatal("carol must not be able to read narrowed private.txt")
	}

	// Invite Dave with share_history="from_seq", from_seq=3: gets only seq 3.
	invDave, err := bob.InviteMember(ctx, BoardInviteRequest{
		BoardID: board.ID, Agent: "dave", Role: "read_only", ShareHistory: "from_seq", FromSeq: 3,
	})
	if err != nil {
		t.Fatalf("InviteMember dave: %v", err)
	}
	if invDave.RewrappedMessages != 1 {
		t.Fatalf("dave rewrappedMessages = %d, want 1", invDave.RewrappedMessages)
	}
	daveMsgs, err := dave.ReadMessages(ctx, BoardReadRequest{BoardID: board.ID})
	if err != nil {
		t.Fatalf("dave ReadMessages: %v", err)
	}
	if len(daveMsgs.Messages) != 1 || daveMsgs.Messages[0].Body != "public-3" {
		t.Fatalf("dave messages = %+v, want [public-3]", daveMsgs.Messages)
	}
}
