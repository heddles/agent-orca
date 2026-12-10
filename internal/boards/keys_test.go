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

package boards

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/heddles/agent-orca/internal/boardcrypto"
	"github.com/heddles/agent-orca/internal/connections"
	"github.com/heddles/agent-orca/internal/postgresql"
)

// memStore is an in-memory KeyStore that mimics the Postgres store's contracts.
type memStore struct {
	mu     sync.Mutex
	ca     []postgresql.BoardCAKeyRow
	audit  map[string][]postgresql.BoardKeyRow
	agents map[string][]postgresql.BoardKeyRow
}

func newMemStore() *memStore {
	return &memStore{audit: map[string][]postgresql.BoardKeyRow{}, agents: map[string][]postgresql.BoardKeyRow{}}
}

func (m *memStore) InsertBoardCAKeyIfNone(_ context.Context, k postgresql.BoardCAKeyRow) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.ca {
		if c.Active {
			return false, nil
		}
	}
	m.ca = append(m.ca, k)
	return true, nil
}
func (m *memStore) GetBoardCAKey(_ context.Context, id string) (*postgresql.BoardCAKeyRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.ca {
		if (id == "" && m.ca[i].Active) || m.ca[i].ID == id {
			c := m.ca[i]
			return &c, nil
		}
	}
	return nil, postgresql.ErrBoardNotFound
}
func insertKey(rows map[string][]postgresql.BoardKeyRow, key string, k postgresql.BoardKeyRow) error {
	for i := range rows[key] {
		if rows[key][i].Version == k.Version {
			return postgresql.ErrBoardConflict
		}
		rows[key][i].Active = false
	}
	k.Active = true
	rows[key] = append(rows[key], k)
	return nil
}
func getKey(rows map[string][]postgresql.BoardKeyRow, key string, v int32) (*postgresql.BoardKeyRow, error) {
	for i := range rows[key] {
		if (v == 0 && rows[key][i].Active) || rows[key][i].Version == v {
			r := rows[key][i]
			return &r, nil
		}
	}
	return nil, postgresql.ErrBoardNotFound
}
func (m *memStore) InsertTenantAuditKey(_ context.Context, k postgresql.BoardKeyRow) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return insertKey(m.audit, k.TenantID, k)
}
func (m *memStore) GetTenantAuditKey(_ context.Context, t string, v int32) (*postgresql.BoardKeyRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return getKey(m.audit, t, v)
}
func (m *memStore) InsertAgentKEMKey(_ context.Context, k postgresql.BoardKeyRow) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return insertKey(m.agents, k.TenantID+"/"+k.Namespace+"/"+k.AgentName, k)
}
func (m *memStore) GetAgentKEMKey(_ context.Context, t, ns, a string, v int32) (*postgresql.BoardKeyRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return getKey(m.agents, t+"/"+ns+"/"+a, v)
}

func testKeyring(t *testing.T) *connections.Keyring {
	t.Helper()
	const id = "k1"
	k := bytes.Repeat([]byte{7}, 32)
	kr, err := connections.NewKeyring(id, map[string][]byte{id: k})
	if err != nil {
		t.Fatal(err)
	}
	return kr
}

func TestProvisionerRequiresKeyring(t *testing.T) {
	if _, err := NewProvisioner(nil, newMemStore()); !errors.Is(err, ErrNoKeyring) {
		t.Fatalf("got %v", err)
	}
}

func TestProvisionerEndToEndSealOpen(t *testing.T) {
	ctx := context.Background()
	st := newMemStore()
	p, err := NewProvisioner(testKeyring(t), st)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := p.EnsureCA(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ca2, _ := p.EnsureCA(ctx)
	if ca2.KeyID != ca.KeyID || len(st.ca) != 1 {
		t.Fatal("EnsureCA must be idempotent")
	}
	// A reloaded CA must verify what the first one signed.
	reloaded, err := p.LoadCA(ctx, ca.KeyID)
	if err != nil || !bytes.Equal(reloaded.PublicKey(), ca.PublicKey()) {
		t.Fatalf("reload CA: %v", err)
	}

	const tenant = "tnt_x"
	for _, kem := range []string{boardcrypto.KEMNameHybrid, boardcrypto.KEMNamePure} {
		tn := tenant + kem
		auditCert, err := p.EnsureTenantAuditKey(ctx, ca, tn, kem)
		if err != nil {
			t.Fatal(err)
		}
		agentCert, err := p.EnsureAgentKEMKey(ctx, ca, tn, "ns", "bob", kem)
		if err != nil {
			t.Fatal(err)
		}
		again, _ := p.EnsureAgentKEMKey(ctx, ca, tn, "ns", "bob", kem)
		if again.CertID != agentCert.CertID {
			t.Fatal("EnsureAgentKEMKey must reuse a fresh key")
		}

		// Seal a message from an agent run to bob + audit, open with the stored keys.
		now := time.Now()
		sk, _ := boardcrypto.GenerateSigningKey()
		sender, err := IssueAgentCert(ca, now, AgentCertTTL(0), tn, "ns", "alice", "run1", sk.PublicKey())
		if err != nil {
			t.Fatal(err)
		}
		env, err := boardcrypto.Seal(boardcrypto.SealParams{
			Header: boardcrypto.CanonicalHeader{Kind: boardcrypto.KindMessage, TenantID: tn, BoardID: "b1", MsgID: "m1",
				SenderType: boardcrypto.SenderAgent, SenderID: "ns/alice", SenderRun: "run1", Timestamp: now},
			Plaintext: []byte("hi"), Recipients: []*boardcrypto.BoardIdentityCert{agentCert, auditCert},
			SenderCert: sender, SenderKey: sk, CAPub: ca.PublicKey(), Now: now,
		})
		if err != nil {
			t.Fatal(err)
		}
		bobKey, bobCert, err := p.OpenAgentKEMKey(ctx, tn, "ns", "bob", 0)
		if err != nil {
			t.Fatal(err)
		}
		bobID, _ := boardcrypto.RecipientID(bobCert)
		pt, _, err := boardcrypto.Open(env, boardcrypto.OpenParams{CAPub: ca.PublicKey(), TenantID: tn, BoardID: "b1", SelfID: bobID, SelfKey: bobKey})
		if err != nil || string(pt) != "hi" {
			t.Fatalf("%s bob open: %v", kem, err)
		}
		auKey, auCert, err := p.OpenTenantAuditKey(ctx, tn, 0)
		if err != nil {
			t.Fatal(err)
		}
		auID, _ := boardcrypto.RecipientID(auCert)
		if pt, _, err := boardcrypto.Open(env, boardcrypto.OpenParams{CAPub: ca.PublicKey(), TenantID: tn, BoardID: "b1", SelfID: auID, SelfKey: auKey}); err != nil || string(pt) != "hi" {
			t.Fatalf("%s audit open: %v", kem, err)
		}
	}
}

func TestStoredPrivateKeysAreSealedAndBoundToOwner(t *testing.T) {
	ctx := context.Background()
	st := newMemStore()
	p, _ := NewProvisioner(testKeyring(t), st)
	ca, _ := p.EnsureCA(ctx)
	if _, err := p.EnsureAgentKEMKey(ctx, ca, "tnt_a", "ns", "bob", ""); err != nil {
		t.Fatal(err)
	}
	row := st.agents["tnt_a/ns/bob"][0]
	// Not the raw key: the sealed blob must not contain the public key bytes' private counterpart;
	// at minimum it must not parse as a KEM private key.
	if _, err := boardcrypto.ParseKEMPrivateKey(row.KEMID, row.SealedPrivateKey); err == nil {
		t.Fatal("sealed blob must not be a usable raw private key")
	}
	// Copy the row to another agent/tenant: AAD binding must make it undecryptable.
	st.agents["tnt_a/ns/mallory"] = []postgresql.BoardKeyRow{row}
	if _, _, err := p.OpenAgentKEMKey(ctx, "tnt_a", "ns", "mallory", 0); err == nil {
		t.Fatal("row copied to another agent must not unseal")
	}
	st.agents["tnt_b/ns/bob"] = []postgresql.BoardKeyRow{row}
	if _, _, err := p.OpenAgentKEMKey(ctx, "tnt_b", "ns", "bob", 0); err == nil {
		t.Fatal("row copied to another tenant must not unseal")
	}
	// Audit row swapped into the agent slot (different purpose/AAD) must fail too.
	au, _ := p.EnsureTenantAuditKey(ctx, ca, "tnt_a", "")
	_ = au
	st.agents["tnt_a/ns/audit"] = st.audit["tnt_a"]
	if _, _, err := p.OpenAgentKEMKey(ctx, "tnt_a", "ns", "audit", 0); err == nil {
		t.Fatal("audit key must not unseal as an agent key")
	}
}

func TestKEMRotationNearExpiryKeepsOldVersion(t *testing.T) {
	ctx := context.Background()
	st := newMemStore()
	p, _ := NewProvisioner(testKeyring(t), st)
	ca, _ := p.EnsureCA(ctx)
	c1, _ := p.EnsureAgentKEMKey(ctx, ca, "tnt_a", "ns", "bob", "")
	p.now = func() time.Time { return time.Now().Add(kemCertTTL - 10*24*time.Hour) } // inside the renew window
	c2, err := p.EnsureAgentKEMKey(ctx, ca, "tnt_a", "ns", "bob", boardcrypto.KEMNamePure)
	if err != nil {
		t.Fatal(err)
	}
	if c2.KeyVersion != 2 || c2.CertID == c1.CertID {
		t.Fatalf("expected rotation to v2, got v%d", c2.KeyVersion)
	}
	if _, _, err := p.OpenAgentKEMKey(ctx, "tnt_a", "ns", "bob", 1); err != nil {
		t.Fatalf("old version must remain decryptable: %v", err)
	}
	// Mixed KEMs coexist: v1 hybrid, v2 pure.
	if c1.KEMID == c2.KEMID {
		t.Fatal("rotation should have picked up the new KEM")
	}
}

func TestHumanGatewayCertPerTenant(t *testing.T) {
	ctx := context.Background()
	p, _ := NewProvisioner(testKeyring(t), newMemStore())
	ca, _ := p.EnsureCA(ctx)
	g, err := NewHumanGateway(ca)
	if err != nil {
		t.Fatal(err)
	}
	c1, err := g.CertFor("tnt_a")
	if err != nil {
		t.Fatal(err)
	}
	c1b, _ := g.CertFor("tnt_a")
	c2, _ := g.CertFor("tnt_b")
	if c1b.CertID != c1.CertID || c2.TenantID != "tnt_b" || c1.PrincipalType != boardcrypto.PrincipalHumanGateway {
		t.Fatal("per-tenant cached gateway certs")
	}
	if err := boardcrypto.VerifyCert(ca.PublicKey(), c1, time.Now()); err != nil {
		t.Fatal(err)
	}
	g.now = func() time.Time { return time.Now().Add(humanGatewayTTL * 3 / 4) }
	if c3, _ := g.CertFor("tnt_a"); c3.CertID == c1.CertID {
		t.Fatal("cert past half-life must be renewed")
	}
}

func TestAgentCertTTL(t *testing.T) {
	if AgentCertTTL(0) != time.Hour || AgentCertTTL(30*time.Minute) != time.Hour || AgentCertTTL(2*time.Hour) != 2*time.Hour+15*time.Minute {
		t.Fatal("ttl = max(runTimeout+15m, 1h)")
	}
}
