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
	"context"
	"crypto/hpke"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/heddles/agent-orca/internal/boardcrypto"
	"github.com/heddles/agent-orca/internal/connections"
	"github.com/heddles/agent-orca/internal/postgresql"
)

// Sealing purposes bound into the AEAD associated data (spec §4.2).
const (
	aadCA          = "board-ca"
	aadTenantAudit = "board-tenant-audit-kem"
	aadAgentKEM    = "board-agent-kem"
)

// Certificate lifetimes. KEM certs are renewed by rotating to a new key
// version when less than kemCertRenewBefore remains.
const (
	kemCertTTL         = 365 * 24 * time.Hour
	kemCertRenewBefore = 30 * 24 * time.Hour
	humanGatewayTTL    = 24 * time.Hour
	maxInsertRetries   = 3
)

// ErrNoKeyring means board keys cannot be provisioned: private keys are never
// stored unsealed, so a connections.Keyring is mandatory.
var ErrNoKeyring = errors.New("boards: a connections.Keyring is required to seal board keys")

// KeyStore is the slice of the Postgres store the provisioner needs.
type KeyStore interface {
	InsertBoardCAKeyIfNone(ctx context.Context, k postgresql.BoardCAKeyRow) (bool, error)
	GetBoardCAKey(ctx context.Context, id string) (*postgresql.BoardCAKeyRow, error)
	InsertTenantAuditKey(ctx context.Context, k postgresql.BoardKeyRow) error
	GetTenantAuditKey(ctx context.Context, tenantID string, version int32) (*postgresql.BoardKeyRow, error)
	InsertAgentKEMKey(ctx context.Context, k postgresql.BoardKeyRow) error
	GetAgentKEMKey(ctx context.Context, tenantID, namespace, agent string, version int32) (*postgresql.BoardKeyRow, error)
}

var _ KeyStore = (*postgresql.Store)(nil)

// Provisioner creates, certifies, seals and unseals board keys. It runs in the
// operator only. Callers must scope ctx (postgresql.WithPlatform for CA keys;
// WithTenant or WithPlatform for tenant keys).
type Provisioner struct {
	keyring *connections.Keyring
	store   KeyStore
	now     func() time.Time
}

// NewProvisioner requires a keyring: it never stores a private key unsealed.
func NewProvisioner(kr *connections.Keyring, store KeyStore) (*Provisioner, error) {
	if kr == nil {
		return nil, ErrNoKeyring
	}
	if store == nil {
		return nil, errors.New("boards: nil key store")
	}
	return &Provisioner{keyring: kr, store: store, now: time.Now}, nil
}

func ver(v int32) string { return strconv.FormatInt(int64(v), 10) }

// ---- Board CA ----

// EnsureCA returns the active Board CA, generating and sealing one on first use.
func (p *Provisioner) EnsureCA(ctx context.Context) (*boardcrypto.CA, error) {
	for range maxInsertRetries {
		row, err := p.store.GetBoardCAKey(ctx, "")
		if err == nil {
			return p.openCA(row)
		}
		if !errors.Is(err, postgresql.ErrBoardNotFound) {
			return nil, err
		}
		key, err := boardcrypto.GenerateSigningKey()
		if err != nil {
			return nil, err
		}
		id := "ca-" + uuid.NewString()
		kekID, blob, err := p.keyring.Seal(key.Seed(), connections.AAD(aadCA, id))
		if err != nil {
			return nil, fmt.Errorf("sealing board CA key: %w", err)
		}
		// A lost race inserts nothing; the loop then reads the winner's CA.
		if _, err := p.store.InsertBoardCAKeyIfNone(ctx, postgresql.BoardCAKeyRow{
			ID: id, PublicKey: key.PublicKey(), SealedPrivateKey: blob, KEKID: kekID, Active: true,
		}); err != nil {
			return nil, err
		}
	}
	return nil, errors.New("boards: could not establish the Board CA")
}

// LoadCA opens a specific CA key (id "" = active), e.g. to verify older certs.
func (p *Provisioner) LoadCA(ctx context.Context, id string) (*boardcrypto.CA, error) {
	row, err := p.store.GetBoardCAKey(ctx, id)
	if err != nil {
		return nil, err
	}
	return p.openCA(row)
}

func (p *Provisioner) openCA(row *postgresql.BoardCAKeyRow) (*boardcrypto.CA, error) {
	seed, err := p.keyring.Open(row.KEKID, row.SealedPrivateKey, connections.AAD(aadCA, row.ID))
	if err != nil {
		return nil, fmt.Errorf("unsealing board CA key %s: %w", row.ID, err)
	}
	defer clear(seed)
	key, err := boardcrypto.SigningKeyFromSeed(seed)
	if err != nil {
		return nil, err
	}
	return boardcrypto.NewCA(row.ID, key), nil
}

// ---- KEM keys (tenant audit and agent) ----

func (p *Provisioner) newKEMRow(ca *boardcrypto.CA, kemName string, version int32, cert boardcrypto.BoardIdentityCert, aad []byte) (*postgresql.BoardKeyRow, *boardcrypto.BoardIdentityCert, error) {
	priv, err := boardcrypto.GenerateKEMKey(kemName)
	if err != nil {
		return nil, nil, err
	}
	privBytes, err := priv.Bytes()
	if err != nil {
		return nil, nil, err
	}
	defer clear(privBytes)
	kekID, blob, err := p.keyring.Seal(privBytes, aad)
	if err != nil {
		return nil, nil, fmt.Errorf("sealing KEM key: %w", err)
	}
	now := p.now().UTC()
	cert.CertID = uuid.NewString()
	cert.KEMID = priv.KEM().ID()
	cert.KeyVersion = version
	cert.PublicKey = priv.PublicKey().Bytes()
	cert.NotBefore = now.Add(-time.Minute)
	cert.NotAfter = now.Add(kemCertTTL)
	issued, err := ca.Issue(cert)
	if err != nil {
		return nil, nil, err
	}
	return &postgresql.BoardKeyRow{
		Version: version, KEMID: cert.KEMID, PublicKey: cert.PublicKey, CertBytes: issued.Encode(),
		SealedPrivateKey: blob, KEKID: kekID, Active: true, CreatedAt: now,
	}, issued, nil
}

func (p *Provisioner) fresh(c *boardcrypto.BoardIdentityCert) bool {
	return c.NotAfter.After(p.now().Add(kemCertRenewBefore))
}

// EnsureTenantAuditKey returns the tenant's active audit public cert,
// provisioning version 1 (or rotating when the cert nears expiry). kemName is
// TenantConfig.spec.boards.kem and applies only to newly created versions.
// The private key is never returned here: only OpenTenantAuditKey (UI API) can.
func (p *Provisioner) EnsureTenantAuditKey(ctx context.Context, ca *boardcrypto.CA, tenantID, kemName string) (*boardcrypto.BoardIdentityCert, error) {
	if tenantID == "" {
		return nil, errors.New("boards: tenant ID required")
	}
	for range maxInsertRetries {
		cur, err := p.store.GetTenantAuditKey(ctx, tenantID, 0)
		next := int32(1)
		if err == nil {
			cert, derr := boardcrypto.DecodeCert(cur.CertBytes)
			if derr == nil && p.fresh(cert) {
				return cert, nil
			}
			next = cur.Version + 1
		} else if !errors.Is(err, postgresql.ErrBoardNotFound) {
			return nil, err
		}
		cert, err := p.provisionTenantAudit(ctx, ca, tenantID, kemName, next)
		if errors.Is(err, postgresql.ErrBoardConflict) {
			continue // another replica won; reload
		}
		return cert, err
	}
	return nil, errors.New("boards: could not provision the tenant audit key")
}

// RotateTenantAuditKey forces a new audit key version (e.g. after a KEM change).
func (p *Provisioner) RotateTenantAuditKey(ctx context.Context, ca *boardcrypto.CA, tenantID, kemName string) (*boardcrypto.BoardIdentityCert, error) {
	cur, err := p.store.GetTenantAuditKey(ctx, tenantID, 0)
	next := int32(1)
	if err == nil {
		next = cur.Version + 1
	} else if !errors.Is(err, postgresql.ErrBoardNotFound) {
		return nil, err
	}
	return p.provisionTenantAudit(ctx, ca, tenantID, kemName, next)
}

func (p *Provisioner) provisionTenantAudit(ctx context.Context, ca *boardcrypto.CA, tenantID, kemName string, version int32) (*boardcrypto.BoardIdentityCert, error) {
	row, cert, err := p.newKEMRow(ca, kemName, version, boardcrypto.BoardIdentityCert{
		PrincipalType: boardcrypto.PrincipalKEMAudit, TenantID: tenantID,
	}, connections.AAD(aadTenantAudit, tenantID, ver(version)))
	if err != nil {
		return nil, err
	}
	row.TenantID = tenantID
	if err := p.store.InsertTenantAuditKey(ctx, *row); err != nil {
		return nil, err
	}
	return cert, nil
}

// OpenTenantAuditKey unseals a tenant audit private key (version 0 = active).
// ONLY the UI API (:8083) may call this; the internal API (:8082) and the
// model-router must never reach it.
func (p *Provisioner) OpenTenantAuditKey(ctx context.Context, tenantID string, version int32) (hpke.PrivateKey, *boardcrypto.BoardIdentityCert, error) {
	row, err := p.store.GetTenantAuditKey(ctx, tenantID, version)
	if err != nil {
		return nil, nil, err
	}
	return p.openKEM(row, connections.AAD(aadTenantAudit, tenantID, ver(row.Version)))
}

// EnsureAgentKEMKey returns the agent's active KEM public cert, provisioning it
// on first use or rotating near expiry.
func (p *Provisioner) EnsureAgentKEMKey(ctx context.Context, ca *boardcrypto.CA, tenantID, namespace, agent, kemName string) (*boardcrypto.BoardIdentityCert, error) {
	if tenantID == "" || namespace == "" || agent == "" {
		return nil, errors.New("boards: tenant, namespace and agent required")
	}
	for range maxInsertRetries {
		cur, err := p.store.GetAgentKEMKey(ctx, tenantID, namespace, agent, 0)
		next := int32(1)
		if err == nil {
			cert, derr := boardcrypto.DecodeCert(cur.CertBytes)
			if derr == nil && p.fresh(cert) {
				return cert, nil
			}
			next = cur.Version + 1
		} else if !errors.Is(err, postgresql.ErrBoardNotFound) {
			return nil, err
		}
		row, cert, err := p.newKEMRow(ca, kemName, next, boardcrypto.BoardIdentityCert{
			PrincipalType: boardcrypto.PrincipalKEMAgent, TenantID: tenantID, Namespace: namespace, AgentName: agent,
		}, connections.AAD(aadAgentKEM, tenantID, namespace, agent, ver(next)))
		if err != nil {
			return nil, err
		}
		row.TenantID, row.Namespace, row.AgentName = tenantID, namespace, agent
		err = p.store.InsertAgentKEMKey(ctx, *row)
		if errors.Is(err, postgresql.ErrBoardConflict) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return cert, nil
	}
	return nil, errors.New("boards: could not provision the agent KEM key")
}

// OpenAgentKEMKey unseals one version of an agent's KEM private key (0 = active)
// for delivery to that agent's authenticated model-router. Never to a sandbox.
func (p *Provisioner) OpenAgentKEMKey(ctx context.Context, tenantID, namespace, agent string, version int32) (hpke.PrivateKey, *boardcrypto.BoardIdentityCert, error) {
	row, err := p.store.GetAgentKEMKey(ctx, tenantID, namespace, agent, version)
	if err != nil {
		return nil, nil, err
	}
	return p.openKEM(row, connections.AAD(aadAgentKEM, tenantID, namespace, agent, ver(row.Version)))
}

func (p *Provisioner) openKEM(row *postgresql.BoardKeyRow, aad []byte) (hpke.PrivateKey, *boardcrypto.BoardIdentityCert, error) {
	b, err := p.keyring.Open(row.KEKID, row.SealedPrivateKey, aad)
	if err != nil {
		return nil, nil, fmt.Errorf("unsealing KEM key: %w", err)
	}
	defer clear(b)
	key, err := boardcrypto.ParseKEMPrivateKey(row.KEMID, b)
	if err != nil {
		return nil, nil, err
	}
	cert, err := boardcrypto.DecodeCert(row.CertBytes)
	if err != nil {
		return nil, nil, err
	}
	return key, cert, nil
}

// ---- Per-run agent identity ----

// AgentCertTTL is max(runTimeout+15m, 1h), the lifetime of a run's signing cert.
func AgentCertTTL(runTimeout time.Duration) time.Duration {
	return max(runTimeout+15*time.Minute, time.Hour)
}

// IssueAgentCert certifies a router's ephemeral ML-DSA-87 public key for one run.
func IssueAgentCert(ca *boardcrypto.CA, now time.Time, ttl time.Duration, tenantID, namespace, agent, runID string, pub []byte) (*boardcrypto.BoardIdentityCert, error) {
	return ca.Issue(boardcrypto.BoardIdentityCert{
		CertID: uuid.NewString(), PrincipalType: boardcrypto.PrincipalAgent,
		TenantID: tenantID, Namespace: namespace, AgentName: agent, RunID: runID,
		PublicKey: pub, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(ttl),
	})
}

// ---- Human gateway ----

// HumanGateway signs human steering posts (:8083). Its ML-DSA-87 key lives only
// in operator memory (never persisted, so there is nothing to seal); each tenant
// gets a short-lived human-gateway cert from the Board CA, renewed at half-life.
type HumanGateway struct {
	ca  *boardcrypto.CA
	key *boardcrypto.SigningKey
	now func() time.Time

	mu    sync.Mutex
	certs map[string]*boardcrypto.BoardIdentityCert
}

// NewHumanGateway generates a fresh gateway key under ca.
func NewHumanGateway(ca *boardcrypto.CA) (*HumanGateway, error) {
	key, err := boardcrypto.GenerateSigningKey()
	if err != nil {
		return nil, err
	}
	return &HumanGateway{ca: ca, key: key, now: time.Now, certs: map[string]*boardcrypto.BoardIdentityCert{}}, nil
}

// Key returns the signing key for boardcrypto.SealParams.SenderKey.
func (g *HumanGateway) Key() *boardcrypto.SigningKey { return g.key }

// CertFor returns a valid human-gateway cert for the tenant, issuing or renewing it.
func (g *HumanGateway) CertFor(tenantID string) (*boardcrypto.BoardIdentityCert, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if c := g.certs[tenantID]; c != nil && c.NotAfter.After(now.Add(humanGatewayTTL/2)) {
		return c, nil
	}
	c, err := g.ca.Issue(boardcrypto.BoardIdentityCert{
		CertID: uuid.NewString(), PrincipalType: boardcrypto.PrincipalHumanGateway, TenantID: tenantID,
		Subject: "operator-human-gateway", PublicKey: g.key.PublicKey(),
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(humanGatewayTTL),
	})
	if err != nil {
		return nil, err
	}
	g.certs[tenantID] = c
	return c, nil
}

// LookupAgentKEMCert returns an agent's KEM cert at a version (0 = active)
// without provisioning anything.
func (p *Provisioner) LookupAgentKEMCert(ctx context.Context, tenantID, namespace, agent string, version int32) (*boardcrypto.BoardIdentityCert, error) {
	row, err := p.store.GetAgentKEMKey(ctx, tenantID, namespace, agent, version)
	if err != nil {
		return nil, err
	}
	return boardcrypto.DecodeCert(row.CertBytes)
}
