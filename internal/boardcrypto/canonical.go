package boardcrypto

import (
	"bytes"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"time"
)

// Domain separation prefixes.
const (
	EnvelopeDomain = "agentorca-board-envelope-v1\x00"
	SigDomain      = "agentorca-board-sig-v1\x00"
	CertDomain     = "agentorca-board-cert-v1\x00"
	GrantDomain    = "agentorca-board-rewrap-v1\x00"
)

// Kinds of signed object.
const (
	KindMessage  = "message"
	KindArtifact = "artifact"
	KindRewrap   = "rewrap"
)

// Sender types.
const (
	SenderAgent = "agent"
	SenderHuman = "human"
)

// ArtifactRef pins an artifact version inside a signed message header.
type ArtifactRef struct {
	Name        string `json:"name"`
	Version     int32  `json:"version"`
	ContentType string `json:"content_type"`
	SHA384      string `json:"sha384"`
	SizeBytes   int64  `json:"size_bytes"`
}

// CanonicalHeader is the signed, deterministic header of a message or artifact.
type CanonicalHeader struct {
	Version         uint8
	Kind            string
	TenantID        string
	BoardID         string
	MsgID           string
	SenderType      string
	SenderID        string
	SenderRun       string
	SenderSeq       uint64
	Recipients      []string // sorted
	RecipientsHash  string   // hex SHA-384 of the canonical recipient list
	IsNarrowed      bool
	PlaintextSHA384 string
	Artifacts       []ArtifactRef
	ArtifactName    string
	ArtifactVersion int32
	ContentType     string
	SizeBytes       int64
	Timestamp       time.Time
}

type encoder struct{ b []byte }

func (e *encoder) u8(v uint8)   { e.b = append(e.b, v) }
func (e *encoder) u32(v uint32) { e.b = binary.BigEndian.AppendUint32(e.b, v) }
func (e *encoder) u64(v uint64) { e.b = binary.BigEndian.AppendUint64(e.b, v) }
func (e *encoder) i64(v int64)  { e.u64(uint64(v)) }
func (e *encoder) bool(v bool) {
	if v {
		e.u8(1)
	} else {
		e.u8(0)
	}
}
func (e *encoder) bytes(v []byte) { e.u32(uint32(len(v))); e.b = append(e.b, v...) }
func (e *encoder) str(v string)   { e.bytes([]byte(v)) }
func (e *encoder) strs(v []string) {
	e.u32(uint32(len(v)))
	for _, s := range v {
		e.str(s)
	}
}
func (e *encoder) time(t time.Time) { e.i64(t.UTC().UnixNano()) }

var errTrunc = errors.New("boardcrypto: truncated canonical encoding")

type decoder struct {
	b   []byte
	err error
}

func (d *decoder) take(n int) []byte {
	if d.err != nil {
		return nil
	}
	if n < 0 || n > len(d.b) {
		d.err = errTrunc
		return nil
	}
	out := d.b[:n]
	d.b = d.b[n:]
	return out
}
func (d *decoder) u8() uint8 {
	if b := d.take(1); b != nil {
		return b[0]
	}
	return 0
}
func (d *decoder) u32() uint32 {
	if b := d.take(4); b != nil {
		return binary.BigEndian.Uint32(b)
	}
	return 0
}
func (d *decoder) u64() uint64 {
	if b := d.take(8); b != nil {
		return binary.BigEndian.Uint64(b)
	}
	return 0
}
func (d *decoder) i64() int64 { return int64(d.u64()) }
func (d *decoder) bool() bool { return d.u8() == 1 }
func (d *decoder) bytes() []byte {
	n := d.u32()
	if d.err == nil && int64(n) > int64(len(d.b)) {
		d.err = errTrunc
		return nil
	}
	b := d.take(int(n))
	return append([]byte(nil), b...)
}
func (d *decoder) str() string { return string(d.bytes()) }
func (d *decoder) strs() []string {
	n := d.u32()
	if d.err == nil && int64(n) > int64(len(d.b)) { // each entry needs >= 4 bytes
		d.err = errTrunc
		return nil
	}
	out := make([]string, 0, n)
	for i := uint32(0); i < n && d.err == nil; i++ {
		out = append(out, d.str())
	}
	return out
}
func (d *decoder) time() time.Time { return time.Unix(0, d.i64()).UTC() }
func (d *decoder) done() error {
	if d.err != nil {
		return d.err
	}
	if len(d.b) != 0 {
		return errors.New("boardcrypto: trailing bytes in canonical encoding")
	}
	return nil
}

// RecipientsHash returns the hex SHA-384 of the sorted recipient list.
func RecipientsHash(recipients []string) string {
	s := append([]string(nil), recipients...)
	sort.Strings(s)
	var e encoder
	e.strs(s)
	sum := sha512.Sum384(e.b)
	return fmt.Sprintf("%x", sum[:])
}

// CanonicalEncode returns the deterministic encoding of h. Recipients and
// artifacts are sorted so equal logical headers always encode identically.
func (h CanonicalHeader) CanonicalEncode() []byte {
	rec := append([]string(nil), h.Recipients...)
	sort.Strings(rec)
	arts := append([]ArtifactRef(nil), h.Artifacts...)
	sort.Slice(arts, func(i, j int) bool {
		if arts[i].Name != arts[j].Name {
			return arts[i].Name < arts[j].Name
		}
		return arts[i].Version < arts[j].Version
	})
	e := encoder{b: []byte(EnvelopeDomain)}
	e.u8(h.Version)
	e.str(h.Kind)
	e.str(h.TenantID)
	e.str(h.BoardID)
	e.str(h.MsgID)
	e.str(h.SenderType)
	e.str(h.SenderID)
	e.str(h.SenderRun)
	e.u64(h.SenderSeq)
	e.strs(rec)
	e.str(h.RecipientsHash)
	e.bool(h.IsNarrowed)
	e.str(h.PlaintextSHA384)
	e.u32(uint32(len(arts)))
	for _, a := range arts {
		e.str(a.Name)
		e.u32(uint32(a.Version))
		e.str(a.ContentType)
		e.str(a.SHA384)
		e.i64(a.SizeBytes)
	}
	e.str(h.ArtifactName)
	e.u32(uint32(h.ArtifactVersion))
	e.str(h.ContentType)
	e.i64(h.SizeBytes)
	e.time(h.Timestamp)
	return e.b
}

// DecodeHeader parses bytes produced by CanonicalEncode. The result re-encodes
// to exactly the input (checked), so stored header bytes are non-malleable.
func DecodeHeader(b []byte) (CanonicalHeader, error) {
	var h CanonicalHeader
	if len(b) < len(EnvelopeDomain) || string(b[:len(EnvelopeDomain)]) != EnvelopeDomain {
		return h, errors.New("boardcrypto: bad header domain")
	}
	d := decoder{b: b[len(EnvelopeDomain):]}
	h.Version = d.u8()
	h.Kind = d.str()
	h.TenantID = d.str()
	h.BoardID = d.str()
	h.MsgID = d.str()
	h.SenderType = d.str()
	h.SenderID = d.str()
	h.SenderRun = d.str()
	h.SenderSeq = d.u64()
	h.Recipients = d.strs()
	h.RecipientsHash = d.str()
	h.IsNarrowed = d.bool()
	h.PlaintextSHA384 = d.str()
	n := d.u32()
	if d.err == nil && int64(n) > int64(len(d.b)) {
		d.err = errTrunc
	}
	for i := uint32(0); i < n && d.err == nil; i++ {
		h.Artifacts = append(h.Artifacts, ArtifactRef{
			Name: d.str(), Version: int32(d.u32()), ContentType: d.str(),
			SHA384: d.str(), SizeBytes: d.i64(),
		})
	}
	h.ArtifactName = d.str()
	h.ArtifactVersion = int32(d.u32())
	h.ContentType = d.str()
	h.SizeBytes = d.i64()
	h.Timestamp = d.time()
	if err := d.done(); err != nil {
		return CanonicalHeader{}, err
	}
	if string(h.CanonicalEncode()) != string(b) {
		return CanonicalHeader{}, errors.New("boardcrypto: non-canonical header encoding")
	}
	return h, nil
}

// WrappedKey is one recipient's HPKE-wrapped DEK.
type WrappedKey struct {
	RecipientID string
	KEMID       uint16
	KeyVersion  int32
	WrappedDEK  []byte
}

func canonicalWrappedKeys(keys []WrappedKey) []byte {
	s := append([]WrappedKey(nil), keys...)
	// Re-wraps for one invitee share a RecipientID, so break ties on the key
	// bytes to keep the encoding (and any digest of it) order-independent.
	sort.Slice(s, func(i, j int) bool {
		if s[i].RecipientID != s[j].RecipientID {
			return s[i].RecipientID < s[j].RecipientID
		}
		return bytes.Compare(s[i].WrappedDEK, s[j].WrappedDEK) < 0
	})
	var e encoder
	e.u32(uint32(len(s)))
	for _, k := range s {
		e.str(k.RecipientID)
		e.u32(uint32(k.KEMID))
		e.u32(uint32(k.KeyVersion))
		e.bytes(k.WrappedDEK)
	}
	return e.b
}

func sha384Sum(b []byte) [48]byte { return sha512.Sum384(b) }

func hexEncode(b []byte) string { return hex.EncodeToString(b) }
