package boardcrypto

import (
	"bytes"
	"crypto/hpke"
	"errors"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

type kemPrincipal struct {
	cert *BoardIdentityCert
	key  hpke.PrivateKey
	id   string
}

type fixture struct {
	ca      *CA
	caPub   []byte
	senderK *SigningKey
	sender  *BoardIdentityCert
	audit   kemPrincipal
	bob     kemPrincipal
	carol   kemPrincipal
	tenant  string
	board   string
}

func newKEM(t *testing.T, ca *CA, kemName, ptype, ns, name string, ver int32, tenant string) kemPrincipal {
	t.Helper()
	k, err := GenerateKEMKey(kemName)
	if err != nil {
		t.Fatal(err)
	}
	c, err := ca.Issue(BoardIdentityCert{
		CertID: "c-" + name, PrincipalType: ptype, TenantID: tenant, Namespace: ns, AgentName: name,
		KEMID: k.KEM().ID(), KeyVersion: ver, PublicKey: k.PublicKey().Bytes(),
		NotBefore: t0.Add(-time.Hour), NotAfter: t0.Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	id, _ := RecipientID(c)
	return kemPrincipal{c, k, id}
}

func newFixture(t *testing.T, kemName string) *fixture {
	t.Helper()
	caKey, _ := GenerateSigningKey()
	ca := NewCA("ca1", caKey)
	sk, _ := GenerateSigningKey()
	sender, err := ca.Issue(BoardIdentityCert{
		CertID: "s1", PrincipalType: PrincipalAgent, TenantID: "t1", Namespace: "ns", AgentName: "alice", RunID: "run1",
		PublicKey: sk.PublicKey(), NotBefore: t0.Add(-time.Hour), NotAfter: t0.Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{
		ca: ca, caPub: ca.PublicKey(), senderK: sk, sender: sender, tenant: "t1", board: "b1",
		audit: newKEM(t, ca, kemName, PrincipalKEMAudit, "", "audit", 3, "t1"),
		bob:   newKEM(t, ca, kemName, PrincipalKEMAgent, "ns", "bob", 1, "t1"),
		carol: newKEM(t, ca, kemName, PrincipalKEMAgent, "ns", "carol", 1, "t1"),
	}
}

func (f *fixture) params(pt string, rcpts ...*BoardIdentityCert) SealParams {
	return SealParams{
		Header: CanonicalHeader{Kind: KindMessage, TenantID: f.tenant, BoardID: f.board, MsgID: "m1",
			SenderType: SenderAgent, SenderID: "ns/alice", SenderRun: "run1", SenderSeq: 1, Timestamp: t0},
		Plaintext: []byte(pt), Recipients: rcpts, SenderCert: f.sender, SenderKey: f.senderK, CAPub: f.caPub, Now: t0,
	}
}

func (f *fixture) open(p kemPrincipal) OpenParams {
	return OpenParams{CAPub: f.caPub, TenantID: f.tenant, BoardID: f.board, SelfID: p.id, SelfKey: p.key}
}

func TestRoundTripBothKEMs(t *testing.T) {
	for _, kem := range []string{KEMNameHybrid, KEMNamePure} {
		t.Run(kem, func(t *testing.T) {
			f := newFixture(t, kem)
			env, err := Seal(f.params("hello board", f.bob.cert, f.audit.cert))
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range []kemPrincipal{f.bob, f.audit} {
				pt, h, err := Open(env, f.open(p))
				if err != nil || string(pt) != "hello board" || h.MsgID != "m1" {
					t.Fatalf("open %s: %v %q", p.id, err, pt)
				}
			}
			if _, _, err := Open(env, f.open(f.carol)); !errors.Is(err, ErrNotRecipient) {
				t.Fatalf("carol should not be a recipient: %v", err)
			}
			if _, _, err := VerifyForWrite(env, WriteParams{CAPub: f.caPub, TenantID: "t1", BoardID: "b1", ActiveAuditVersion: 3, Now: t0}); err != nil {
				t.Fatalf("write verify: %v", err)
			}
		})
	}
}

func TestMissingAuditRejected(t *testing.T) {
	f := newFixture(t, "")
	if _, err := Seal(f.params("x", f.bob.cert)); !errors.Is(err, ErrMissingAudit) {
		t.Fatalf("seal without audit must fail: %v", err)
	}
	// A server must also reject an envelope sealed for a stale audit version.
	env, _ := Seal(f.params("x", f.bob.cert, f.audit.cert))
	_, _, err := VerifyForWrite(env, WriteParams{CAPub: f.caPub, TenantID: "t1", BoardID: "b1", ActiveAuditVersion: 4, Now: t0})
	if !errors.Is(err, ErrMissingAudit) {
		t.Fatalf("stale audit version must be rejected: %v", err)
	}
	// Envelope with the audit wrap stripped (and re-signed by a hostile but valid sender).
	env2, _ := Seal(f.params("x", f.bob.cert, f.audit.cert))
	h, _ := env2.Header()
	h.Recipients = []string{f.bob.id}
	h.RecipientsHash = RecipientsHash(h.Recipients)
	stripped := &Envelope{HeaderBytes: h.CanonicalEncode(), Ciphertext: env2.Ciphertext, SenderCert: f.sender}
	for _, k := range env2.WrappedKeys {
		if k.RecipientID == f.bob.id {
			stripped.WrappedKeys = append(stripped.WrappedKeys, k)
		}
	}
	hh := sha384Sum(stripped.HeaderBytes)
	stripped.Signature, _ = f.senderK.Sign(sigInput(hh[:], stripped.Ciphertext, stripped.WrappedKeys))
	if _, _, err := VerifyForWrite(stripped, WriteParams{CAPub: f.caPub, TenantID: "t1", BoardID: "b1", ActiveAuditVersion: 3, Now: t0}); !errors.Is(err, ErrMissingAudit) {
		t.Fatalf("stripped audit must be rejected: %v", err)
	}
}

func TestTamperAndBinding(t *testing.T) {
	f := newFixture(t, "")
	seal := func() *Envelope {
		e, err := Seal(f.params("secret", f.bob.cert, f.audit.cert))
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	cases := map[string]func(e *Envelope, o *OpenParams){
		"ciphertext bit flip": func(e *Envelope, _ *OpenParams) { e.Ciphertext[len(e.Ciphertext)-1] ^= 1 },
		"signature bit flip":  func(e *Envelope, _ *OpenParams) { e.Signature[10] ^= 1 },
		"wrapped dek flip":    func(e *Envelope, _ *OpenParams) { e.WrappedKeys[0].WrappedDEK[5] ^= 1 },
		"header byte flip":    func(e *Envelope, _ *OpenParams) { e.HeaderBytes[len(e.HeaderBytes)-1] ^= 1 },
		"swapped board id":    func(_ *Envelope, o *OpenParams) { o.BoardID = "other-board" },
		"swapped tenant":      func(_ *Envelope, o *OpenParams) { o.TenantID = "t2" },
		"wrong CA":            func(_ *Envelope, o *OpenParams) { k, _ := GenerateSigningKey(); o.CAPub = k.PublicKey() },
		"extra wrapped key": func(e *Envelope, _ *OpenParams) {
			e.WrappedKeys = append(e.WrappedKeys, WrappedKey{RecipientID: "agent:ns/mallory:1", KEMID: 1, WrappedDEK: []byte{1}})
		},
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			e := seal()
			o := f.open(f.bob)
			mut(e, &o)
			if pt, _, err := Open(e, o); err == nil || pt != nil {
				t.Fatalf("expected failure, got %q err=%v", pt, err)
			}
		})
	}
}

func TestExpiredAndForeignCerts(t *testing.T) {
	f := newFixture(t, "")
	p := f.params("x", f.bob.cert, f.audit.cert)
	p.Now = t0.Add(2 * time.Hour)
	if _, err := Seal(p); err == nil {
		t.Fatal("expired sender cert must not seal")
	}
	// Message timestamp outside cert validity.
	p = f.params("x", f.bob.cert, f.audit.cert)
	p.Header.Timestamp = t0.Add(3 * time.Hour)
	env, err := Seal(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := Open(env, f.open(f.bob)); !errors.Is(err, ErrVerifyFailed) {
		t.Fatalf("message after cert expiry must fail: %v", err)
	}
	// Cross-tenant recipient.
	other := newKEM(t, f.ca, "", PrincipalKEMAgent, "ns", "eve", 1, "t2")
	if _, err := Seal(f.params("x", f.bob.cert, f.audit.cert, other.cert)); !errors.Is(err, ErrBadRecipients) {
		t.Fatalf("cross-tenant recipient: %v", err)
	}
	// Sender identity mismatch with header.
	p = f.params("x", f.bob.cert, f.audit.cert)
	p.Header.SenderID = "ns/mallory"
	if _, err := Seal(p); err == nil {
		t.Fatal("sender spoof must fail")
	}
	// Self-issued (non-CA) recipient cert.
	rogueKey, _ := GenerateSigningKey()
	rogueCA := NewCA("rogue", rogueKey)
	rogue := newKEM(t, rogueCA, "", PrincipalKEMAgent, "ns", "rogue", 1, "t1")
	if _, err := Seal(f.params("x", f.audit.cert, rogue.cert)); !errors.Is(err, ErrBadRecipients) {
		t.Fatalf("rogue-CA recipient: %v", err)
	}
}

func TestKEMDowngradeRejected(t *testing.T) {
	caKey, _ := GenerateSigningKey()
	ca := NewCA("ca", caKey)
	_, err := ca.Issue(BoardIdentityCert{CertID: "x", PrincipalType: PrincipalKEMAgent, TenantID: "t", KEMID: hpke.MLKEM768().ID(),
		PublicKey: []byte{1}, NotBefore: t0, NotAfter: t0.Add(time.Hour)})
	if err == nil {
		t.Fatal("ML-KEM-768 must not be issuable")
	}
}

func TestDecompressionBombBounded(t *testing.T) {
	f := newFixture(t, "")
	big := strings.Repeat("A", 4<<20)
	env, err := Seal(f.params(big, f.bob.cert, f.audit.cert))
	if err != nil {
		t.Fatal(err)
	}
	if len(env.Ciphertext) > 1<<16 {
		t.Fatalf("compression ineffective: %d", len(env.Ciphertext))
	}
	o := f.open(f.bob)
	o.MaxPlaintext = 1 << 20
	if _, _, err := Open(env, o); err == nil {
		t.Fatal("oversize plaintext must be rejected on open")
	}
	o.MaxPlaintext = 8 << 20
	if pt, _, err := Open(env, o); err != nil || len(pt) != len(big) {
		t.Fatalf("within-limit open: %v", err)
	}
	p := f.params(big, f.bob.cert, f.audit.cert)
	p.MaxPlaintext = 1 << 20
	if _, err := Seal(p); err == nil {
		t.Fatal("oversize plaintext must be rejected on seal")
	}
}

func TestHumanGatewaySender(t *testing.T) {
	f := newFixture(t, "")
	hk, _ := GenerateSigningKey()
	hc, err := f.ca.Issue(BoardIdentityCert{CertID: "h", PrincipalType: PrincipalHumanGateway, TenantID: "t1", Subject: "alice@acme.com",
		PublicKey: hk.PublicKey(), NotBefore: t0.Add(-time.Hour), NotAfter: t0.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	p := f.params("steer", f.bob.cert, f.audit.cert)
	p.SenderCert, p.SenderKey = hc, hk
	p.Header.SenderType, p.Header.SenderID, p.Header.SenderRun = SenderHuman, "alice@acme.com", ""
	env, err := Seal(p)
	if err != nil {
		t.Fatal(err)
	}
	if pt, h, err := Open(env, f.open(f.bob)); err != nil || string(pt) != "steer" || h.SenderType != SenderHuman {
		t.Fatalf("%v", err)
	}
	// An agent cert cannot claim to be human.
	p = f.params("x", f.bob.cert, f.audit.cert)
	p.Header.SenderType, p.Header.SenderID, p.Header.SenderRun = SenderHuman, "alice@acme.com", ""
	if _, err := Seal(p); err == nil {
		t.Fatal("agent cert must not post as human")
	}
}

func TestRewrapForInvite(t *testing.T) {
	f := newFixture(t, "")
	env, _ := Seal(f.params("history", f.bob.cert, f.audit.cert))
	// carol is not a recipient: no access before invite.
	if _, _, err := Open(env, f.open(f.carol)); !errors.Is(err, ErrNotRecipient) {
		t.Fatal("carol must not read pre-invite")
	}
	wk, err := RewrapDEK(env, f.open(f.bob), f.carol.cert, t0)
	if err != nil {
		t.Fatal(err)
	}
	o := f.open(f.carol)
	o.Rewrapped = &wk
	if pt, _, err := Open(env, o); err != nil || string(pt) != "history" {
		t.Fatalf("carol after rewrap: %v", err)
	}
	// A key re-wrapped for carol cannot be used by someone else.
	o2 := f.open(f.bob)
	o2.Rewrapped = &wk
	o2.SelfID = f.carol.id
	if _, _, err := Open(env, o2); err == nil {
		t.Fatal("bob's key must not open carol's wrap")
	}
	// Grant signing / verification.
	g := &RewrapGrant{TenantID: "t1", BoardID: "b1", TargetID: f.carol.id, MsgIDs: []string{"m1"}, KeysSHA384: RewrapKeysDigest([]WrappedKey{wk}), Timestamp: t0, SenderCert: f.sender}
	if err := SignGrant(g, f.senderK); err != nil {
		t.Fatal(err)
	}
	if err := VerifyGrant(g, f.caPub, "t1", "b1", t0); err != nil {
		t.Fatal(err)
	}
	g.MsgIDs = append(g.MsgIDs, "m2")
	if err := VerifyGrant(g, f.caPub, "t1", "b1", t0); err == nil {
		t.Fatal("tampered grant must fail")
	}
	// Narrowed messages are never auto re-wrapped.
	p := f.params("private", f.bob.cert, f.audit.cert)
	p.Header.IsNarrowed = true
	nenv, _ := Seal(p)
	if _, err := RewrapDEK(nenv, f.open(f.bob), f.carol.cert, t0); err == nil {
		t.Fatal("narrowed rewrap must be refused")
	}
}

func TestCertAndHeaderCodecRoundTrip(t *testing.T) {
	f := newFixture(t, "")
	c2, err := DecodeCert(f.sender.Encode())
	if err != nil || VerifyCert(f.caPub, c2, t0) != nil {
		t.Fatalf("cert codec: %v", err)
	}
	enc := f.sender.Encode()
	if _, err := DecodeCert(append(enc, 0)); err == nil {
		t.Fatal("trailing bytes must fail")
	}
	if _, err := DecodeCert(enc[:len(enc)-3]); err == nil {
		t.Fatal("truncation must fail")
	}
	h := CanonicalHeader{Version: 1, Kind: KindMessage, Recipients: []string{"b", "a"}, Timestamp: t0,
		Artifacts: []ArtifactRef{{Name: "z", Version: 1}, {Name: "a", Version: 2}}}
	h2, err := DecodeHeader(h.CanonicalEncode())
	if err != nil || !bytes.Equal(h2.CanonicalEncode(), h.CanonicalEncode()) || h2.Recipients[0] != "a" {
		t.Fatalf("header codec: %v", err)
	}
	if _, err := DecodeHeader(h.CanonicalEncode()[:20]); err == nil {
		t.Fatal("truncated header must fail")
	}
}

func TestSigningKeySeedRoundTrip(t *testing.T) {
	k, _ := GenerateSigningKey()
	k2, err := SigningKeyFromSeed(k.Seed())
	if err != nil || !bytes.Equal(k.PublicKey(), k2.PublicKey()) {
		t.Fatal("seed round trip")
	}
	if len(k.PublicKey()) != 2592 {
		t.Fatalf("ML-DSA-87 public key must be 2592 bytes, got %d", len(k.PublicKey()))
	}
	sig, _ := k.Sign([]byte("m"))
	if len(sig) != 4627 {
		t.Fatalf("ML-DSA-87 signature must be 4627 bytes, got %d", len(sig))
	}
}

func TestKEMKeySerializationRoundTrip(t *testing.T) {
	for _, n := range []string{KEMNameHybrid, KEMNamePure} {
		k, _ := GenerateKEMKey(n)
		b, err := k.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		k2, err := ParseKEMPrivateKey(k.KEM().ID(), b)
		if err != nil || !bytes.Equal(k2.PublicKey().Bytes(), k.PublicKey().Bytes()) {
			t.Fatalf("%s: %v", n, err)
		}
	}
	if _, err := KEMByName("x25519"); err == nil {
		t.Fatal("unknown KEM")
	}
	if hpke.MLKEM1024P384().ID() != 0x0051 || hpke.MLKEM1024().ID() != 0x0042 {
		t.Logf("KEM ids: hybrid=%#x pure=%#x", hpke.MLKEM1024P384().ID(), hpke.MLKEM1024().ID())
	}
}

func BenchmarkSealOpen(b *testing.B) {
	t := &testing.T{}
	f := newFixture(t, "")
	pt := strings.Repeat("design discussion ", 200)
	b.Run("seal", func(b *testing.B) {
		for range b.N {
			if _, err := Seal(f.params(pt, f.bob.cert, f.audit.cert)); err != nil {
				b.Fatal(err)
			}
		}
	})
	env, _ := Seal(f.params(pt, f.bob.cert, f.audit.cert))
	b.Run("open", func(b *testing.B) {
		for range b.N {
			if _, _, err := Open(env, f.open(f.bob)); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// TestCanonicalHeaderGolden pins the canonical wire format: any accidental
// change to field order/encoding breaks signature compatibility and must be a
// deliberate version bump.
func TestCanonicalHeaderGolden(t *testing.T) {
	h := CanonicalHeader{Version: 1, Kind: KindMessage, TenantID: "t1", BoardID: "b1", MsgID: "m1",
		SenderType: SenderAgent, SenderID: "ns/alice", SenderRun: "run1", SenderSeq: 7,
		Recipients: []string{"audit:t1:3", "agent:ns/bob:1"}, IsNarrowed: true,
		PlaintextSHA384: "ab", Timestamp: time.Unix(1796558400, 123).UTC()}
	h.RecipientsHash = RecipientsHash(h.Recipients)
	sum := sha384Sum(h.CanonicalEncode())
	const want = "c4330a695ef5e2e68823d2b613c4278c99945702bfd090cccbd163ccb5e03114fbd24ca1c742ca2afcee85a64547412c"
	if got := hexOf(sum[:]); got != want {
		t.Fatalf("canonical header digest changed: %s", got)
	}
}

func hexOf(b []byte) string { return strings.ToLower(hexEncode(b)) }
