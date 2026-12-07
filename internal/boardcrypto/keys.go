package boardcrypto

import (
	"crypto/hpke"
	"errors"
	"fmt"

	"filippo.io/mldsa"
)

// KEM names accepted by TenantConfig.spec.boards.kem.
const (
	KEMNameHybrid = "mlkem1024-p384"
	KEMNamePure   = "mlkem1024"
)

// KEMByName resolves a TenantConfig KEM name ("" means the hybrid default).
func KEMByName(name string) (hpke.KEM, error) {
	switch name {
	case "", KEMNameHybrid:
		return hpke.MLKEM1024P384(), nil
	case KEMNamePure:
		return hpke.MLKEM1024(), nil
	}
	return nil, fmt.Errorf("boardcrypto: unknown KEM %q", name)
}

// allowedKEM reports whether id is one of the two CNSA 2.0 suites this
// package accepts; this prevents downgrade to classical or ML-KEM-768 KEMs
// via an attacker-chosen cert.
func allowedKEM(id uint16) (hpke.KEM, error) {
	if id != hpke.MLKEM1024().ID() && id != hpke.MLKEM1024P384().ID() {
		return nil, fmt.Errorf("boardcrypto: KEM id 0x%04x not permitted", id)
	}
	return hpke.NewKEM(id)
}

// SigningKey is an ML-DSA-87 private key. Never persist it for per-run keys.
type SigningKey struct{ sk *mldsa.PrivateKey }

// GenerateSigningKey creates a fresh ML-DSA-87 key.
func GenerateSigningKey() (*SigningKey, error) {
	sk, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		return nil, err
	}
	return &SigningKey{sk}, nil
}

// SigningKeyFromSeed restores a key from its 32-byte seed (Seed()).
func SigningKeyFromSeed(seed []byte) (*SigningKey, error) {
	sk, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
	if err != nil {
		return nil, err
	}
	return &SigningKey{sk}, nil
}

// Seed returns the 32-byte private seed (seal before storing).
func (k *SigningKey) Seed() []byte { return k.sk.Bytes() }

// PublicKey returns the encoded ML-DSA-87 verifying key.
func (k *SigningKey) PublicKey() []byte { return k.sk.PublicKey().Bytes() }

// Sign signs msg (hedged randomized signing).
func (k *SigningKey) Sign(msg []byte) ([]byte, error) {
	return k.sk.Sign(nil, msg, &mldsa.Options{})
}

// VerifySignature verifies an ML-DSA-87 signature with an encoded public key.
func VerifySignature(pub, msg, sig []byte) error {
	pk, err := mldsa.NewPublicKey(mldsa.MLDSA87(), pub)
	if err != nil {
		return fmt.Errorf("boardcrypto: bad ML-DSA-87 public key: %w", err)
	}
	if err := mldsa.Verify(pk, msg, sig, &mldsa.Options{}); err != nil {
		return errors.New("boardcrypto: signature verification failed")
	}
	return nil
}

// GenerateKEMKey creates an HPKE key pair for the named KEM.
func GenerateKEMKey(kemName string) (hpke.PrivateKey, error) {
	kem, err := KEMByName(kemName)
	if err != nil {
		return nil, err
	}
	return kem.GenerateKey()
}

// ParseKEMPrivateKey restores a private key serialized with PrivateKey.Bytes().
func ParseKEMPrivateKey(kemID uint16, b []byte) (hpke.PrivateKey, error) {
	kem, err := allowedKEM(kemID)
	if err != nil {
		return nil, err
	}
	return kem.NewPrivateKey(b)
}

// ValidateVerifyKey reports whether pub is a well-formed ML-DSA-87 public key.
func ValidateVerifyKey(pub []byte) error {
	if _, err := mldsa.NewPublicKey(mldsa.MLDSA87(), pub); err != nil {
		return fmt.Errorf("boardcrypto: bad ML-DSA-87 public key: %w", err)
	}
	return nil
}
