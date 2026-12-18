package main

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
)

// WebAuthn verification with the Go standard library only (D57 §1.2). No CBOR:
// assertions need none, and registration takes the SPKI from
// getPublicKey().

const (
	algES256 = -7
	algEdDSA = -8

	flagUP = 0x01
	flagUV = 0x04
	flagAT = 0x40

	challengePrefix = "workbench-opsd/v1\x00"
)

// AssertionError carries a short machine reason (audited) for a refusal.
type AssertionError struct{ Reason string }

func (e *AssertionError) Error() string { return "webauthn: " + e.Reason }

func fail(reason string) error { return &AssertionError{Reason: reason} }

// challengeFor = SHA256("workbench-opsd/v1\x00" || digest || nonce32).
func challengeFor(digestRaw, nonce []byte) []byte {
	h := sha256.New()
	h.Write([]byte(challengePrefix))
	h.Write(digestRaw)
	h.Write(nonce)
	return h.Sum(nil)
}

func b64u(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func unb64u(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }

// Assertion is the decoded browser response.
type Assertion struct {
	ClientDataJSON []byte
	AuthData       []byte
	Signature      []byte
}

type clientData struct {
	Type        string `json:"type"`
	Challenge   string `json:"challenge"`
	Origin      string `json:"origin"`
	CrossOrigin *bool  `json:"crossOrigin"`
}

type WebAuthn struct {
	RPID   string
	Origin string
	Creds  *CredStore
	mu     sync.Mutex // serialises verify + sign-count update
}

func allowedAlg(a int) bool { return a == algES256 || a == algEdDSA }

// ParseSPKI parses a DER SubjectPublicKeyInfo and checks it matches alg.
func ParseSPKI(spki []byte, alg int) (crypto.PublicKey, error) {
	if !allowedAlg(alg) {
		return nil, fail("alg_not_allowed")
	}
	pub, err := x509.ParsePKIXPublicKey(spki)
	if err != nil {
		return nil, fail("bad_public_key")
	}
	switch alg {
	case algES256:
		k, ok := pub.(*ecdsa.PublicKey)
		if !ok || k.Curve != elliptic.P256() {
			return nil, fail("bad_public_key")
		}
	case algEdDSA:
		if _, ok := pub.(ed25519.PublicKey); !ok {
			return nil, fail("bad_public_key")
		}
	}
	return pub, nil
}

func (w *WebAuthn) checkClientData(cdj []byte, wantType string, wantChallenge []byte) error {
	var cd clientData
	if err := json.Unmarshal(cdj, &cd); err != nil {
		return fail("client_data")
	}
	if cd.Type != wantType {
		return fail("type")
	}
	got, err := unb64u(cd.Challenge)
	if err != nil || subtle.ConstantTimeCompare(got, wantChallenge) != 1 {
		return fail("challenge")
	}
	if cd.Origin != w.Origin {
		return fail("origin")
	}
	if cd.CrossOrigin != nil && *cd.CrossOrigin {
		return fail("cross_origin")
	}
	return nil
}

func (w *WebAuthn) checkAuthData(ad []byte) (signCount uint32, err error) {
	if len(ad) < 37 {
		return 0, fail("authdata")
	}
	rp := sha256.Sum256([]byte(w.RPID))
	if !bytes.Equal(ad[:32], rp[:]) {
		return 0, fail("rp_id_hash")
	}
	if ad[32]&flagUP == 0 {
		return 0, fail("user_present")
	}
	if ad[32]&flagUV == 0 {
		return 0, fail("user_verified")
	}
	return binary.BigEndian.Uint32(ad[33:37]), nil
}

// VerifyAssertion verifies an approval assertion for credID against the
// recomputed challenge, and on success persists the new sign count.
func (w *WebAuthn) VerifyAssertion(credID string, a Assertion, wantChallenge []byte) (uint32, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	cred, ok := w.Creds.Get(credID)
	if !ok {
		return 0, fail("unknown_credential")
	}
	if cred.Revoked {
		return 0, fail("revoked_credential")
	}
	if !allowedAlg(cred.Alg) {
		return 0, fail("alg_not_allowed")
	}
	if err := w.checkClientData(a.ClientDataJSON, "webauthn.get", wantChallenge); err != nil {
		return 0, err
	}
	sc, err := w.checkAuthData(a.AuthData)
	if err != nil {
		return 0, err
	}
	if (sc != 0 || cred.SignCount != 0) && sc <= cred.SignCount {
		return 0, fail("sign_count")
	}
	spki, err := base64.StdEncoding.DecodeString(cred.SPKI)
	if err != nil {
		return 0, fail("bad_public_key")
	}
	pub, err := ParseSPKI(spki, cred.Alg)
	if err != nil {
		return 0, err
	}
	cdh := sha256.Sum256(a.ClientDataJSON)
	signed := append(append([]byte{}, a.AuthData...), cdh[:]...)
	switch k := pub.(type) {
	case *ecdsa.PublicKey:
		d := sha256.Sum256(signed)
		if !ecdsa.VerifyASN1(k, d[:], a.Signature) {
			return 0, fail("signature")
		}
	case ed25519.PublicKey:
		if !ed25519.Verify(k, signed, a.Signature) {
			return 0, fail("signature")
		}
	default:
		return 0, fail("alg_not_allowed")
	}
	if err := w.Creds.SetSignCount(credID, sc); err != nil {
		return 0, err
	}
	return sc, nil
}

// Registration is the decoded browser creation response.
type Registration struct {
	RawID          []byte
	ClientDataJSON []byte
	AuthData       []byte
	SPKI           []byte
	Alg            int
}

// VerifyRegistration checks a create() response and returns the credential
// (not yet stored). Attestation is not verified (D57 §1.2.3).
func (w *WebAuthn) VerifyRegistration(r Registration, wantChallenge []byte, label, now string) (Credential, error) {
	if !allowedAlg(r.Alg) {
		return Credential{}, fail("alg_not_allowed")
	}
	if err := w.checkClientData(r.ClientDataJSON, "webauthn.create", wantChallenge); err != nil {
		return Credential{}, err
	}
	sc, err := w.checkAuthData(r.AuthData)
	if err != nil {
		return Credential{}, err
	}
	if len(r.RawID) == 0 || len(r.RawID) > 1024 {
		return Credential{}, fail("credential_id")
	}
	// When attested credential data is present, its credential id must match.
	if r.AuthData[32]&flagAT != 0 {
		ad := r.AuthData
		if len(ad) < 55 {
			return Credential{}, fail("authdata")
		}
		n := int(binary.BigEndian.Uint16(ad[53:55]))
		if len(ad) < 55+n || !bytes.Equal(ad[55:55+n], r.RawID) {
			return Credential{}, fail("credential_id")
		}
	}
	if _, err := ParseSPKI(r.SPKI, r.Alg); err != nil {
		return Credential{}, err
	}
	return Credential{
		ID: b64u(r.RawID), Label: label, SPKI: base64.StdEncoding.EncodeToString(r.SPKI),
		Alg: r.Alg, SignCount: sc, CreatedAt: now,
	}, nil
}

var errNoNonce = errors.New("no live challenge")

func describe(err error) string {
	var ae *AssertionError
	if errors.As(err, &ae) {
		return ae.Reason
	}
	return fmt.Sprint(err)
}
