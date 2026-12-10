package boardcrypto

import (
	"bytes"
	"testing"

	"filippo.io/mldsa"
	circl "github.com/cloudflare/circl/sign/mldsa/mldsa87"
)

// Cross-implementation oracle: both libraries derive the same key pair from a
// seed and each verifies the other's signatures. This is the Stage 0 decision
// check for filippo.io/mldsa vs cloudflare/circl.
func TestMLDSA87InteropWithCIRCL(t *testing.T) {
	var seed [circl.SeedSize]byte
	for i := range seed {
		seed[i] = byte(i * 7)
	}
	cpk, csk := circl.NewKeyFromSeed(&seed)
	fsk, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed[:])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(fsk.PublicKey().Bytes(), cpk.Bytes()) {
		t.Fatal("public keys derived from the same seed differ")
	}
	msg := []byte("agentorca interop")

	// filippo signs, circl verifies.
	fsig, err := fsk.Sign(nil, msg, &mldsa.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !circl.Verify(cpk, msg, nil, fsig) {
		t.Fatal("circl rejected filippo signature")
	}
	// circl signs, filippo verifies (via our wrapper).
	csig := make([]byte, circl.SignatureSize)
	if err := circl.SignTo(csk, msg, nil, true, csig); err != nil {
		t.Fatal(err)
	}
	if err := VerifySignature(cpk.Bytes(), msg, csig); err != nil {
		t.Fatalf("filippo rejected circl signature: %v", err)
	}
	// Deterministic signatures must be byte-identical across implementations.
	dsig, err := fsk.SignDeterministic(msg, &mldsa.Options{})
	if err != nil {
		t.Fatal(err)
	}
	csig2 := make([]byte, circl.SignatureSize)
	if err := circl.SignTo(csk, msg, nil, false, csig2); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(dsig, csig2) {
		t.Fatal("deterministic ML-DSA-87 signatures differ between implementations")
	}
	// Tampering is rejected.
	csig[0] ^= 1
	if VerifySignature(cpk.Bytes(), msg, csig) == nil {
		t.Fatal("tampered signature accepted")
	}
}

func BenchmarkMLDSA87(b *testing.B) {
	var seed [circl.SeedSize]byte
	fsk, _ := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed[:])
	cpk, csk := circl.NewKeyFromSeed(&seed)
	msg := make([]byte, 48)
	fsig, _ := fsk.Sign(nil, msg, &mldsa.Options{})
	csig := make([]byte, circl.SignatureSize)
	b.Run("filippo/sign", func(b *testing.B) {
		for range b.N {
			_, _ = fsk.Sign(nil, msg, &mldsa.Options{})
		}
	})
	b.Run("filippo/verify", func(b *testing.B) {
		pk := fsk.PublicKey()
		for range b.N {
			_ = mldsa.Verify(pk, msg, fsig, &mldsa.Options{})
		}
	})
	b.Run("circl/sign", func(b *testing.B) {
		for range b.N {
			_ = circl.SignTo(csk, msg, nil, true, csig)
		}
	})
	b.Run("circl/verify", func(b *testing.B) {
		for range b.N {
			circl.Verify(cpk, msg, nil, fsig)
		}
	})
}
