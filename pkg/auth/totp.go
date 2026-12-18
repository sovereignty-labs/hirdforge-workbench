package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// TOTP is RFC 6238: HMAC-SHA1, 6 digits, 30-second period, ±1 window skew
// (RFC 6238 §5.2 recommendation) implemented purely on the stdlib (crypto/hmac,
// crypto/sha1, encoding/base32).
const (
	totpPeriod      = 30 * time.Second
	totpDigits      = 6
	totpWindowSkew  = 1 // accept codes from the previous and next period
	totpSecretBytes = 20
)

// ErrInvalidTOTP is returned when no code in the accept window verifies.
var ErrInvalidTOTP = errors.New("invalid TOTP code")

// ErrInvalidSecret is returned when a TOTP secret cannot be decoded.
var ErrInvalidSecret = errors.New("invalid TOTP secret")

// GenerateTOTPSecret returns a fresh 20-byte (160-bit) secret, base32-encoded
// without padding, as handed to an authenticator app.
func GenerateTOTPSecret() (string, error) {
	var b [totpSecretBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate totp secret: %w", err)
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:]), nil
}

// TOTPCode computes the 6-digit code for secret at time t.
func TOTPCode(secret string, t time.Time) (string, error) {
	key, err := decodeTOTPSecret(secret)
	if err != nil {
		return "", err
	}
	counter := uint64(t.Unix()) / uint64(totpPeriod/time.Second)
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], counter)
	mac := hmac.New(sha1.New, key)
	mac.Write(buf[:])
	sum := mac.Sum(nil)
	// RFC 4226 §5.3 dynamic truncation.
	off := sum[len(sum)-1] & 0x0f
	code := (uint32(sum[off])&0x7f)<<24 | uint32(sum[off+1])<<16 | uint32(sum[off+2])<<8 | uint32(sum[off+3])
	return fmt.Sprintf("%0*d", totpDigits, code%uint32(math.Pow10(totpDigits))), nil
}

// VerifyTOTP checks code against secret with ±1 period of skew around t
// (constant-time per candidate).
func VerifyTOTP(secret, code string, t time.Time) (bool, error) {
	key, err := decodeTOTPSecret(secret)
	if err != nil {
		return false, err
	}
	code = strings.TrimSpace(code)
	if len(code) != totpDigits {
		return false, nil
	}
	if _, err := strconv.Atoi(code); err != nil {
		return false, nil
	}
	counter := uint64(t.Unix()) / uint64(totpPeriod/time.Second)
	for _, drift := range []int64{-totpWindowSkew, 0, totpWindowSkew} {
		var buf [8]byte
		binary.BigEndian.PutUint64(buf[:], counter+uint64(drift))
		mac := hmac.New(sha1.New, key)
		mac.Write(buf[:])
		sum := mac.Sum(nil)
		off := sum[len(sum)-1] & 0x0f
		got := (uint32(sum[off])&0x7f)<<24 | uint32(sum[off+1])<<16 | uint32(sum[off+2])<<8 | uint32(sum[off+3])
		if subtle.ConstantTimeCompare([]byte(fmt.Sprintf("%0*d", totpDigits, got%uint32(math.Pow10(totpDigits)))), []byte(code)) == 1 {
			return true, nil
		}
	}
	return false, nil
}

// TOTPProvisioningURI returns the otpauth://totp/... URI for the account,
// percent-encoding the issuer/label per the Key URI Format spec.
func TOTPProvisioningURI(secret, issuer, account string) (string, error) {
	if _, err := decodeTOTPSecret(secret); err != nil {
		return "", err
	}
	label := account
	if issuer != "" {
		label = issuer + ":" + account
	}
	// Assemble the Key URI Format by hand: url.URL.String() unescapes Path
	// (turning a pre-escaped label's %40 back into "@") and url.Values
	// encodes spaces as "+" rather than %20. Manual assembly keeps the label
	// percent-escaped and the query canonical.
	var b strings.Builder
	b.WriteString("otpauth://totp/")
	b.WriteString(escapeTOTPLabel(label))
	b.WriteString("?secret=")
	b.WriteString(url.QueryEscape(secret))
	if issuer != "" {
		b.WriteString("&issuer=")
		b.WriteString(url.QueryEscape(issuer))
	}
	b.WriteString("&algorithm=SHA1&digits=")
	b.WriteString(strconv.Itoa(totpDigits))
	b.WriteString("&period=")
	b.WriteString(strconv.Itoa(int(totpPeriod / time.Second)))
	return b.String(), nil
}

// escapeTOTPLabel percent-encodes a label per the otpauth Key URI Format:
// everything outside the unreserved set is escaped (so the account's @ stays
// %40), without touching characters url.PathEscape would leave alone.
func escapeTOTPLabel(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}

func decodeTOTPSecret(secret string) ([]byte, error) {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(strings.TrimSpace(secret)))
	if err != nil || len(key) == 0 {
		return nil, fmt.Errorf("%w: base32 decode", ErrInvalidSecret)
	}
	return key, nil
}

// --- recovery codes -------------------------------------------------------------

// RecoveryCode is one hashed recovery code row. Only the SHA-256 hash is
// retained (codes are single-use, short-lived secrets); the plaintext is
// returned exactly once, at generation.
type RecoveryCode struct {
	Hash   [sha256.Size]byte
	UsedAt string
}

// GenerateRecoveryCodes returns count freshly generated codes (plaintext,
// dash-separated 10-char groups of 8 base32 chars) plus their SHA-256 hashes
// for storage. Plaintext is never persisted.
func GenerateRecoveryCodes(count int) (plain []string, hashes [][sha256.Size]byte, err error) {
	if count <= 0 {
		return nil, nil, nil
	}
	plain = make([]string, 0, count)
	hashes = make([][sha256.Size]byte, 0, count)
	for range count {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			return nil, nil, fmt.Errorf("generate recovery codes: %w", err)
		}
		raw := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:])
		code := raw[:5] + "-" + raw[5:]
		plain = append(plain, code)
		hashes = append(hashes, hashRecoveryCode(code))
	}
	return plain, hashes, nil
}

func hashRecoveryCode(code string) [sha256.Size]byte {
	return sha256.Sum256([]byte(strings.ToUpper(strings.TrimSpace(code))))
}

// VerifyRecoveryCode checks a code against the stored hashes in constant time,
// reporting the index it matched (so the caller can mark it used). Used
// entries (non-empty UsedAt) never match.
func VerifyRecoveryCode(code string, stored []RecoveryCode) (int, bool) {
	want := hashRecoveryCode(code)
	for i := range stored {
		if stored[i].UsedAt != "" {
			continue
		}
		if subtle.ConstantTimeCompare(stored[i].Hash[:], want[:]) == 1 {
			return i, true
		}
	}
	return -1, false
}
