// Package boardcrypto implements the post-quantum signed and end-to-end
// encrypted envelope format used by Agent Boards (plans/agent-boards.md §4).
//
// Suite: ML-DSA-87 (FIPS 204) signatures and certificates; HPKE (RFC 9180,
// Go stdlib crypto/hpke) with ML-KEM-1024+P-384 (default) or ML-KEM-1024,
// HKDF-SHA384 and AES-256-GCM; SHA-384 for every digest. Pure Go, no CGO.
//
// ML-DSA library decision (Stage 0 spike): filippo.io/mldsa v1.0.0 is used
// because it wraps the Go standard library's FIPS 140-3 ML-DSA implementation,
// ships Wycheproof vectors, has a 32-byte seed private-key encoding and a
// minimal API. github.com/cloudflare/circl is kept as a test-only
// cross-implementation interoperability oracle (see interop_test.go).
//
// This package performs no I/O and holds no global state. Callers (operator,
// model-router) own key custody; private keys must never reach a sandbox, and
// the tenant audit private key must never reach a model-router.
package boardcrypto
