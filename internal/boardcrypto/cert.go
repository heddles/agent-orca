package boardcrypto

import (
	"errors"
	"fmt"
	"time"
)

// Principal types carried by BoardIdentityCert.
const (
	PrincipalAgent        = "agent"
	PrincipalHuman        = "human"
	PrincipalHumanGateway = "human-gateway"
	PrincipalKEMAgent     = "kem-agent"
	PrincipalKEMAudit     = "kem-audit"
)

// BoardIdentityCert is issued by the Board CA (ML-DSA-87).
type BoardIdentityCert struct {
	Version       uint8     `json:"v"`
	CertID        string    `json:"certId"`
	CAKeyID       string    `json:"caKeyId"`
	PrincipalType string    `json:"principalType"`
	TenantID      string    `json:"tenantId"`
	Namespace     string    `json:"namespace,omitempty"`
	AgentName     string    `json:"agentName,omitempty"`
	RunID         string    `json:"runId,omitempty"`
	Subject       string    `json:"subject,omitempty"`
	SubjectRole   string    `json:"subjectRole,omitempty"`
	KEMID         uint16    `json:"kemId,omitempty"`
	KeyVersion    int32     `json:"keyVersion,omitempty"`
	PublicKey     []byte    `json:"publicKey"`
	NotBefore     time.Time `json:"notBefore"`
	NotAfter      time.Time `json:"notAfter"`
	CASignature   []byte    `json:"caSignature"`
}

func (c *BoardIdentityCert) tbs() []byte {
	e := encoder{b: []byte(CertDomain)}
	e.u8(c.Version)
	e.str(c.CertID)
	e.str(c.CAKeyID)
	e.str(c.PrincipalType)
	e.str(c.TenantID)
	e.str(c.Namespace)
	e.str(c.AgentName)
	e.str(c.RunID)
	e.str(c.Subject)
	e.str(c.SubjectRole)
	e.u32(uint32(c.KEMID))
	e.u32(uint32(c.KeyVersion))
	e.bytes(c.PublicKey)
	e.time(c.NotBefore)
	e.time(c.NotAfter)
	return e.b
}

// Encode returns the canonical wire form including the CA signature.
func (c *BoardIdentityCert) Encode() []byte {
	e := encoder{b: c.tbs()}
	e.bytes(c.CASignature)
	return e.b
}

// DecodeCert parses Encode output.
func DecodeCert(b []byte) (*BoardIdentityCert, error) {
	if len(b) < len(CertDomain) || string(b[:len(CertDomain)]) != CertDomain {
		return nil, errors.New("boardcrypto: bad cert domain")
	}
	d := decoder{b: b[len(CertDomain):]}
	c := &BoardIdentityCert{}
	c.Version = d.u8()
	c.CertID = d.str()
	c.CAKeyID = d.str()
	c.PrincipalType = d.str()
	c.TenantID = d.str()
	c.Namespace = d.str()
	c.AgentName = d.str()
	c.RunID = d.str()
	c.Subject = d.str()
	c.SubjectRole = d.str()
	c.KEMID = uint16(d.u32())
	c.KeyVersion = int32(d.u32())
	c.PublicKey = d.bytes()
	c.NotBefore = d.time()
	c.NotAfter = d.time()
	c.CASignature = d.bytes()
	if err := d.done(); err != nil {
		return nil, err
	}
	return c, nil
}

// CA is the cluster Board CA. Only the operator holds one with a private key.
type CA struct {
	KeyID string
	key   *SigningKey
}

// NewCA wraps a signing key as a CA.
func NewCA(keyID string, key *SigningKey) *CA { return &CA{KeyID: keyID, key: key} }

// PublicKey returns the CA verifying key distributed to routers.
func (ca *CA) PublicKey() []byte { return ca.key.PublicKey() }

// Issue signs cert (CertID/PublicKey/validity must be set by the caller).
func (ca *CA) Issue(c BoardIdentityCert) (*BoardIdentityCert, error) {
	if c.Version == 0 {
		c.Version = 1
	}
	c.CAKeyID = ca.KeyID
	if c.CertID == "" || c.TenantID == "" || len(c.PublicKey) == 0 {
		return nil, errors.New("boardcrypto: cert requires CertID, TenantID and PublicKey")
	}
	if !c.NotAfter.After(c.NotBefore) {
		return nil, errors.New("boardcrypto: cert NotAfter must follow NotBefore")
	}
	switch c.PrincipalType {
	case PrincipalKEMAgent, PrincipalKEMAudit:
		if _, err := allowedKEM(c.KEMID); err != nil {
			return nil, err
		}
	case PrincipalAgent, PrincipalHuman, PrincipalHumanGateway:
	default:
		return nil, fmt.Errorf("boardcrypto: unknown principal type %q", c.PrincipalType)
	}
	sig, err := ca.key.Sign(c.tbs())
	if err != nil {
		return nil, err
	}
	c.CASignature = sig
	return &c, nil
}

// VerifyCert checks the CA signature and that now is within the validity window.
func VerifyCert(caPub []byte, c *BoardIdentityCert, now time.Time) error {
	if err := VerifyCertSignature(caPub, c); err != nil {
		return err
	}
	if now.Before(c.NotBefore) || now.After(c.NotAfter) {
		return errors.New("boardcrypto: certificate not valid at the given time")
	}
	return nil
}

// VerifyCertSignature checks only the CA signature (used when validity is
// evaluated against a header timestamp instead of wall-clock time).
func VerifyCertSignature(caPub []byte, c *BoardIdentityCert) error {
	if c == nil || c.Version != 1 {
		return errors.New("boardcrypto: unsupported certificate")
	}
	if err := VerifySignature(caPub, c.tbs(), c.CASignature); err != nil {
		return errors.New("boardcrypto: certificate not signed by Board CA")
	}
	return nil
}
