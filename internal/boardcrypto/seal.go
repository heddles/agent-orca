package boardcrypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hpke"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/klauspost/compress/zstd"
)

// Sentinel errors callers can match with errors.Is.
var (
	ErrMissingAudit  = errors.New("boardcrypto: active tenant audit key wrap missing")
	ErrNotRecipient  = errors.New("boardcrypto: no wrapped key for this recipient")
	ErrVerifyFailed  = errors.New("boardcrypto: envelope verification failed")
	ErrBadRecipients = errors.New("boardcrypto: invalid recipient set")
)

const (
	defaultMaxPlaintext = 16 << 20
	defaultSkew         = 5 * time.Minute
	dekSize             = 32
)

// AgentRecipientID is the header recipient string for an agent KEM key.
func AgentRecipientID(ns, name string, ver int32) string {
	return fmt.Sprintf("agent:%s/%s:%d", ns, name, ver)
}

// AuditRecipientID is the header recipient string for a tenant audit key.
func AuditRecipientID(tenant string, ver int32) string {
	return fmt.Sprintf("audit:%s:%d", tenant, ver)
}

// RecipientID derives the recipient string from a KEM certificate.
func RecipientID(c *BoardIdentityCert) (string, error) {
	switch c.PrincipalType {
	case PrincipalKEMAgent:
		return AgentRecipientID(c.Namespace, c.AgentName, c.KeyVersion), nil
	case PrincipalKEMAudit:
		return AuditRecipientID(c.TenantID, c.KeyVersion), nil
	}
	return "", fmt.Errorf("boardcrypto: %q is not a KEM certificate", c.PrincipalType)
}

// Envelope is a signed, encrypted message or artifact version. The server
// stores it opaquely; HeaderBytes are the exact signed canonical bytes.
type Envelope struct {
	HeaderBytes []byte
	Ciphertext  []byte
	WrappedKeys []WrappedKey
	Signature   []byte
	SenderCert  *BoardIdentityCert
}

// Header decodes the canonical header.
func (e *Envelope) Header() (CanonicalHeader, error) { return DecodeHeader(e.HeaderBytes) }

// SealParams are the inputs to Seal.
type SealParams struct {
	// Header supplies board/sender metadata. Recipients, RecipientsHash,
	// PlaintextSHA384 and Version are derived by Seal and overwritten.
	Header     CanonicalHeader
	Plaintext  []byte
	Recipients []*BoardIdentityCert // kem-agent certs plus exactly one kem-audit cert
	SenderCert *BoardIdentityCert
	SenderKey  *SigningKey
	CAPub      []byte
	Now        time.Time
	// MaxPlaintext bounds the plaintext size (default 16 MiB).
	MaxPlaintext int
}

func checkSenderBinding(h CanonicalHeader, c *BoardIdentityCert) error {
	if c.TenantID != h.TenantID {
		return errors.New("sender cert tenant mismatch")
	}
	switch h.SenderType {
	case SenderAgent:
		if c.PrincipalType != PrincipalAgent {
			return errors.New("agent message requires agent cert")
		}
		if h.SenderID != c.Namespace+"/"+c.AgentName || h.SenderRun != c.RunID {
			return errors.New("sender identity does not match cert")
		}
	case SenderHuman:
		if c.PrincipalType != PrincipalHumanGateway {
			return errors.New("human message requires human-gateway cert")
		}
		if h.SenderRun != "" || h.SenderID == "" {
			return errors.New("invalid human sender identity")
		}
	default:
		return errors.New("unknown sender type")
	}
	return nil
}

// Seal compresses, encrypts and signs plaintext, wrapping a fresh DEK to every
// recipient. It refuses to run without exactly one tenant audit recipient.
func Seal(p SealParams) (*Envelope, error) {
	h := p.Header
	h.Version = 1
	if h.Kind != KindMessage && h.Kind != KindArtifact {
		return nil, fmt.Errorf("boardcrypto: cannot seal kind %q", h.Kind)
	}
	maxPT := p.MaxPlaintext
	if maxPT <= 0 {
		maxPT = defaultMaxPlaintext
	}
	if len(p.Plaintext) > maxPT {
		return nil, errors.New("boardcrypto: plaintext too large")
	}
	if p.SenderCert == nil || p.SenderKey == nil {
		return nil, errors.New("boardcrypto: sender cert and key required")
	}
	if err := VerifyCert(p.CAPub, p.SenderCert, p.Now); err != nil {
		return nil, err
	}
	if string(p.SenderCert.PublicKey) != string(p.SenderKey.PublicKey()) {
		return nil, errors.New("boardcrypto: sender key does not match sender cert")
	}
	if err := checkSenderBinding(h, p.SenderCert); err != nil {
		return nil, fmt.Errorf("boardcrypto: %w", err)
	}

	type target struct {
		id   string
		cert *BoardIdentityCert
	}
	var targets []target
	seen := map[string]bool{}
	audits := 0
	for _, c := range p.Recipients {
		if err := VerifyCert(p.CAPub, c, p.Now); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrBadRecipients, err)
		}
		if c.TenantID != h.TenantID {
			return nil, fmt.Errorf("%w: cross-tenant recipient", ErrBadRecipients)
		}
		id, err := RecipientID(c)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrBadRecipients, err)
		}
		if seen[id] {
			return nil, fmt.Errorf("%w: duplicate %s", ErrBadRecipients, id)
		}
		seen[id] = true
		if c.PrincipalType == PrincipalKEMAudit {
			audits++
		}
		targets = append(targets, target{id, c})
	}
	if audits == 0 {
		return nil, ErrMissingAudit
	}
	if audits > 1 {
		return nil, fmt.Errorf("%w: multiple audit keys", ErrBadRecipients)
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].id < targets[j].id })
	h.Recipients = h.Recipients[:0:0]
	for _, t := range targets {
		h.Recipients = append(h.Recipients, t.id)
	}
	h.RecipientsHash = RecipientsHash(h.Recipients)
	pt := sha384Sum(p.Plaintext)
	h.PlaintextSHA384 = hex.EncodeToString(pt[:])

	headerBytes := h.CanonicalEncode()
	headerHash := sha384Sum(headerBytes)

	dek := make([]byte, dekSize)
	defer clear(dek)
	if _, err := rand.Read(dek); err != nil {
		return nil, err
	}
	zw, err := zstd.NewWriter(nil)
	if err != nil {
		return nil, err
	}
	compressed := zw.EncodeAll(p.Plaintext, nil)
	_ = zw.Close()
	ct, err := gcmSeal(dek, compressed, headerHash[:])
	if err != nil {
		return nil, err
	}

	var keys []WrappedKey
	for _, t := range targets {
		kem, err := allowedKEM(t.cert.KEMID)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrBadRecipients, err)
		}
		pub, err := kem.NewPublicKey(t.cert.PublicKey)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrBadRecipients, t.id, err)
		}
		w, err := hpke.Seal(pub, hpke.HKDFSHA384(), hpke.AES256GCM(), headerHash[:], dek)
		if err != nil {
			return nil, err
		}
		keys = append(keys, WrappedKey{t.id, t.cert.KEMID, t.cert.KeyVersion, w})
	}
	sig, err := p.SenderKey.Sign(sigInput(headerHash[:], ct, keys))
	if err != nil {
		return nil, err
	}
	return &Envelope{HeaderBytes: headerBytes, Ciphertext: ct, WrappedKeys: keys, Signature: sig, SenderCert: p.SenderCert}, nil
}

func sigInput(headerHash, ct []byte, keys []WrappedKey) []byte {
	ch := sha384Sum(ct)
	kh := sha384Sum(canonicalWrappedKeys(keys))
	buf := append([]byte(SigDomain), headerHash...)
	buf = append(buf, ch[:]...)
	buf = append(buf, kh[:]...)
	sum := sha384Sum(buf)
	return sum[:]
}

func gcmSeal(key, pt, aad []byte) ([]byte, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	g, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return g.Seal(nonce, nonce, pt, aad), nil
}

func gcmOpen(key, ct, aad []byte) ([]byte, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	g, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	if len(ct) < g.NonceSize()+g.Overhead() {
		return nil, errors.New("ciphertext too short")
	}
	return g.Open(nil, ct[:g.NonceSize()], ct[g.NonceSize():], aad)
}

// verifyCore checks everything that does not need a recipient key: header
// canonicality, sender cert (valid at the header timestamp +/- skew), sender
// binding, recipient list integrity and the ML-DSA-87 signature.
func verifyCore(e *Envelope, caPub []byte, skew time.Duration) (CanonicalHeader, [48]byte, error) {
	var zero [48]byte
	if e == nil || e.SenderCert == nil {
		return CanonicalHeader{}, zero, fmt.Errorf("%w: incomplete envelope", ErrVerifyFailed)
	}
	h, err := DecodeHeader(e.HeaderBytes)
	if err != nil {
		return CanonicalHeader{}, zero, fmt.Errorf("%w: %v", ErrVerifyFailed, err)
	}
	if h.Version != 1 {
		return h, zero, fmt.Errorf("%w: unsupported version", ErrVerifyFailed)
	}
	if err := VerifyCertSignature(caPub, e.SenderCert); err != nil {
		return h, zero, fmt.Errorf("%w: %v", ErrVerifyFailed, err)
	}
	if h.Timestamp.Before(e.SenderCert.NotBefore.Add(-skew)) || h.Timestamp.After(e.SenderCert.NotAfter.Add(skew)) {
		return h, zero, fmt.Errorf("%w: sender cert not valid at message time", ErrVerifyFailed)
	}
	if err := checkSenderBinding(h, e.SenderCert); err != nil {
		return h, zero, fmt.Errorf("%w: %v", ErrVerifyFailed, err)
	}
	if RecipientsHash(h.Recipients) != h.RecipientsHash {
		return h, zero, fmt.Errorf("%w: recipients hash mismatch", ErrVerifyFailed)
	}
	if len(e.WrappedKeys) != len(h.Recipients) {
		return h, zero, fmt.Errorf("%w: wrapped key set differs from recipients", ErrVerifyFailed)
	}
	ids := make([]string, len(e.WrappedKeys))
	for i, k := range e.WrappedKeys {
		ids[i] = k.RecipientID
	}
	sort.Strings(ids)
	for i := range ids {
		if ids[i] != h.Recipients[i] {
			return h, zero, fmt.Errorf("%w: wrapped key set differs from recipients", ErrVerifyFailed)
		}
	}
	hh := sha384Sum(e.HeaderBytes)
	if err := VerifySignature(e.SenderCert.PublicKey, sigInput(hh[:], e.Ciphertext, e.WrappedKeys), e.Signature); err != nil {
		return h, zero, fmt.Errorf("%w: %v", ErrVerifyFailed, err)
	}
	return h, hh, nil
}

// WriteParams configure server-side (:8082) verification of an incoming write.
type WriteParams struct {
	CAPub              []byte
	TenantID           string
	BoardID            string
	ActiveAuditVersion int32
	Now                time.Time
	MaxSkew            time.Duration
}

// VerifyForWrite performs the operator's checks without decrypting. It returns
// the header and sender cert so the caller can match the cert against the
// TokenReview identity and apply board policy to header.Recipients.
func VerifyForWrite(e *Envelope, p WriteParams) (CanonicalHeader, *BoardIdentityCert, error) {
	skew := p.MaxSkew
	if skew <= 0 {
		skew = defaultSkew
	}
	h, _, err := verifyCore(e, p.CAPub, skew)
	if err != nil {
		return h, nil, err
	}
	if err := VerifyCert(p.CAPub, e.SenderCert, p.Now); err != nil {
		return h, nil, fmt.Errorf("%w: %v", ErrVerifyFailed, err)
	}
	if d := p.Now.Sub(h.Timestamp); d > skew || d < -skew {
		return h, nil, fmt.Errorf("%w: timestamp outside allowed skew", ErrVerifyFailed)
	}
	if h.TenantID != p.TenantID || h.BoardID != p.BoardID {
		return h, nil, fmt.Errorf("%w: tenant/board mismatch", ErrVerifyFailed)
	}
	auditID := AuditRecipientID(p.TenantID, p.ActiveAuditVersion)
	found := false
	for _, k := range e.WrappedKeys {
		if k.RecipientID == auditID {
			found = len(k.WrappedDEK) > 0
		}
	}
	if !found {
		return h, nil, ErrMissingAudit
	}
	return h, e.SenderCert, nil
}

// OpenParams configure read-side verification and decryption.
type OpenParams struct {
	CAPub    []byte
	TenantID string // self tenant
	BoardID  string // board the caller asked for
	SelfID   string // recipient ID of SelfKey
	SelfKey  hpke.PrivateKey
	// Rewrapped is a DEK re-wrapped to SelfID by an invite grant (the original
	// signed key set does not contain it). Optional.
	Rewrapped    *WrappedKey
	MaxSkew      time.Duration
	MaxPlaintext int
}

// Open verifies then decrypts an envelope. Plaintext is returned only after
// every check passes.
func Open(e *Envelope, p OpenParams) ([]byte, CanonicalHeader, error) {
	skew := p.MaxSkew
	if skew <= 0 {
		skew = defaultSkew
	}
	h, hh, err := verifyCore(e, p.CAPub, skew)
	if err != nil {
		return nil, h, err
	}
	if h.TenantID != p.TenantID || h.BoardID != p.BoardID {
		return nil, h, fmt.Errorf("%w: tenant/board mismatch", ErrVerifyFailed)
	}
	wk, err := findKey(e, p)
	if err != nil {
		return nil, h, err
	}
	dek, err := unwrap(p.SelfKey, wk, hh[:])
	if err != nil {
		return nil, h, err
	}
	defer clear(dek)
	compressed, err := gcmOpen(dek, e.Ciphertext, hh[:])
	if err != nil {
		return nil, h, fmt.Errorf("%w: payload decryption failed", ErrVerifyFailed)
	}
	maxPT := p.MaxPlaintext
	if maxPT <= 0 {
		maxPT = defaultMaxPlaintext
	}
	zr, err := zstd.NewReader(nil, zstd.WithDecoderMaxMemory(uint64(maxPT)), zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil, h, err
	}
	defer zr.Close()
	pt, err := zr.DecodeAll(compressed, nil)
	if err != nil || len(pt) > maxPT {
		return nil, h, fmt.Errorf("%w: decompression failed or too large", ErrVerifyFailed)
	}
	sum := sha384Sum(pt)
	if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(h.PlaintextSHA384)) != 1 {
		return nil, h, fmt.Errorf("%w: plaintext digest mismatch", ErrVerifyFailed)
	}
	return pt, h, nil
}

func findKey(e *Envelope, p OpenParams) (WrappedKey, error) {
	for _, k := range e.WrappedKeys {
		if k.RecipientID == p.SelfID {
			return k, nil
		}
	}
	if p.Rewrapped != nil && p.Rewrapped.RecipientID == p.SelfID {
		return *p.Rewrapped, nil
	}
	return WrappedKey{}, ErrNotRecipient
}

func unwrap(key hpke.PrivateKey, wk WrappedKey, headerHash []byte) ([]byte, error) {
	if key == nil {
		return nil, errors.New("boardcrypto: nil recipient key")
	}
	if key.KEM().ID() != wk.KEMID {
		return nil, fmt.Errorf("%w: KEM mismatch", ErrVerifyFailed)
	}
	if _, err := allowedKEM(wk.KEMID); err != nil {
		return nil, err
	}
	dek, err := hpke.Open(key, hpke.HKDFSHA384(), hpke.AES256GCM(), headerHash, wk.WrappedDEK)
	if err != nil {
		return nil, fmt.Errorf("%w: key unwrap failed", ErrVerifyFailed)
	}
	if len(dek) != dekSize {
		clear(dek)
		return nil, fmt.Errorf("%w: bad DEK length", ErrVerifyFailed)
	}
	return dek, nil
}

// RewrapDEK re-wraps the DEK of a verified envelope to target for board_invite.
// The plaintext DEK never leaves this function.
func RewrapDEK(e *Envelope, p OpenParams, target *BoardIdentityCert, now time.Time) (WrappedKey, error) {
	skew := p.MaxSkew
	if skew <= 0 {
		skew = defaultSkew
	}
	h, hh, err := verifyCore(e, p.CAPub, skew)
	if err != nil {
		return WrappedKey{}, err
	}
	if h.TenantID != p.TenantID || h.BoardID != p.BoardID {
		return WrappedKey{}, fmt.Errorf("%w: tenant/board mismatch", ErrVerifyFailed)
	}
	if h.IsNarrowed {
		return WrappedKey{}, errors.New("boardcrypto: narrowed envelopes are never auto re-wrapped")
	}
	if err := VerifyCert(p.CAPub, target, now); err != nil {
		return WrappedKey{}, fmt.Errorf("%w: %v", ErrBadRecipients, err)
	}
	if target.PrincipalType != PrincipalKEMAgent || target.TenantID != p.TenantID {
		return WrappedKey{}, fmt.Errorf("%w: target must be a same-tenant agent KEM cert", ErrBadRecipients)
	}
	wk, err := findKey(e, p)
	if err != nil {
		return WrappedKey{}, err
	}
	dek, err := unwrap(p.SelfKey, wk, hh[:])
	if err != nil {
		return WrappedKey{}, err
	}
	defer clear(dek)
	kem, err := allowedKEM(target.KEMID)
	if err != nil {
		return WrappedKey{}, err
	}
	pub, err := kem.NewPublicKey(target.PublicKey)
	if err != nil {
		return WrappedKey{}, fmt.Errorf("%w: %v", ErrBadRecipients, err)
	}
	w, err := hpke.Seal(pub, hpke.HKDFSHA384(), hpke.AES256GCM(), hh[:], dek)
	if err != nil {
		return WrappedKey{}, err
	}
	id, _ := RecipientID(target)
	return WrappedKey{id, target.KEMID, target.KeyVersion, w}, nil
}

// RewrapGrant is the signed invite re-wrap submitted to POST /boards/{id}/invite.
type RewrapGrant struct {
	TenantID     string
	BoardID      string
	TargetID     string // recipient ID of the invitee
	MsgIDs       []string
	ArtifactRefs []string // "name@version"
	KeysSHA384   string   // hex digest of the re-wrapped keys (RewrapKeysDigest)
	Timestamp    time.Time
	SenderCert   *BoardIdentityCert
	Signature    []byte
}

// RewrapKeysDigest is the hex SHA-384 over the canonical re-wrapped key set.
func RewrapKeysDigest(keys []WrappedKey) string {
	s := sha384Sum(canonicalWrappedKeys(keys))
	return hex.EncodeToString(s[:])
}

func (g *RewrapGrant) tbs() []byte {
	m := append([]string(nil), g.MsgIDs...)
	a := append([]string(nil), g.ArtifactRefs...)
	sort.Strings(m)
	sort.Strings(a)
	e := encoder{b: []byte(GrantDomain)}
	e.str(g.TenantID)
	e.str(g.BoardID)
	e.str(g.TargetID)
	e.strs(m)
	e.strs(a)
	e.str(g.KeysSHA384)
	e.time(g.Timestamp)
	e.bytes(g.SenderCert.Encode())
	sum := sha384Sum(e.b)
	return sum[:]
}

// SignGrant signs the grant with the sender's per-run key.
func SignGrant(g *RewrapGrant, key *SigningKey) error {
	if g.SenderCert == nil {
		return errors.New("boardcrypto: grant needs sender cert")
	}
	sig, err := key.Sign(g.tbs())
	g.Signature = sig
	return err
}

// VerifyGrant checks the sender cert (agent, same tenant, valid now) and signature.
func VerifyGrant(g *RewrapGrant, caPub []byte, tenantID, boardID string, now time.Time) error {
	if g.SenderCert == nil || g.TenantID != tenantID || g.BoardID != boardID {
		return fmt.Errorf("%w: grant scope mismatch", ErrVerifyFailed)
	}
	if err := VerifyCert(caPub, g.SenderCert, now); err != nil {
		return fmt.Errorf("%w: %v", ErrVerifyFailed, err)
	}
	if g.SenderCert.PrincipalType != PrincipalAgent || g.SenderCert.TenantID != tenantID {
		return fmt.Errorf("%w: grant sender must be a same-tenant agent", ErrVerifyFailed)
	}
	if err := VerifySignature(g.SenderCert.PublicKey, g.tbs(), g.Signature); err != nil {
		return fmt.Errorf("%w: %v", ErrVerifyFailed, err)
	}
	return nil
}
