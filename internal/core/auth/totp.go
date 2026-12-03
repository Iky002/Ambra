package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	totpSecretBytes        = 20
	totpPeriodSeconds      = 30
	totpDigits             = 6
	defaultRecoveryCount   = 8
	recoveryCodeAlphabet   = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // 32 unambiguous chars
	recoveryCodeGroupCount = 3
	recoveryCodeGroupLen   = 4
)

var (
	ErrInvalidTOTPSecret = errors.New("invalid TOTP secret")
)

// GenerateTOTPSecret generates a cryptographically random 20-byte secret encoded as
// unpadded uppercase base32 per RFC 6238 / Google Authenticator conventions.
func GenerateTOTPSecret() (string, error) {
	buf := make([]byte, totpSecretBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate TOTP secret: %w", err)
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(buf), nil
}

// BuildOTPAuthURI builds a standard otpauth://totp/ provisioning URI for QR code enrollment.
func BuildOTPAuthURI(issuer, account, secret string) string {
	issuer = strings.TrimSpace(issuer)
	if issuer == "" {
		issuer = "Ambra"
	}
	account = strings.TrimSpace(account)
	if account == "" {
		account = "user"
	}
	secret = normalizeTOTPSecret(secret)
	return fmt.Sprintf(
		"otpauth://totp/%s:%s?secret=%s&issuer=%s&algorithm=SHA1&digits=%d&period=%d",
		url.PathEscape(issuer),
		url.PathEscape(account),
		url.QueryEscape(secret),
		url.QueryEscape(issuer),
		totpDigits,
		totpPeriodSeconds,
	)
}

func normalizeTOTPSecret(secret string) string {
	s := strings.ToUpper(strings.TrimSpace(secret))
	s = strings.ReplaceAll(s, " ", "")
	s = strings.TrimRight(s, "=")
	return s
}

// GenerateTOTPCode computes the 6-digit RFC 6238 TOTP code for the given base32 secret and timestamp.
func GenerateTOTPCode(secret string, at time.Time) (string, error) {
	norm := normalizeTOTPSecret(secret)
	if norm == "" {
		return "", ErrInvalidTOTPSecret
	}
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(norm)
	if err != nil || len(key) == 0 {
		return "", ErrInvalidTOTPSecret
	}
	unixSec := at.Unix()
	if unixSec < 0 {
		return "", errors.New("timestamp before unix epoch")
	}
	counter := uint64(unixSec / totpPeriodSeconds)
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)

	mac := hmac.New(sha1.New, key)
	_, _ = mac.Write(msg[:])
	sum := mac.Sum(nil)

	offset := sum[len(sum)-1] & 0x0f
	binCode := (uint32(sum[offset]&0x7f) << 24) |
		(uint32(sum[offset+1]) << 16) |
		(uint32(sum[offset+2]) << 8) |
		uint32(sum[offset+3])

	otp := binCode % 1000000
	return fmt.Sprintf("%06d", otp), nil
}

// VerifyTOTPCodeStep verifies a 6-digit TOTP code against secret allowing +/-1 time step skew
// ([-30s, 0, +30s]) using constant-time comparison and returns the matched 30-second time step.
func VerifyTOTPCodeStep(secret, code string, now time.Time) (int64, bool) {
	clean := strings.ReplaceAll(strings.TrimSpace(code), " ", "")
	if len(clean) != totpDigits {
		return 0, false
	}
	for i := 0; i < len(clean); i++ {
		if clean[i] < '0' || clean[i] > '9' {
			return 0, false
		}
	}
	matched := 0
	var matchedStep int64
	for offset := int64(-1); offset <= 1; offset++ {
		t := now.Add(time.Duration(offset) * totpPeriodSeconds * time.Second)
		expected, err := GenerateTOTPCode(secret, t)
		if err != nil {
			return 0, false
		}
		if subtle.ConstantTimeCompare([]byte(expected), []byte(clean)) == 1 {
			matched = 1
			matchedStep = t.Unix() / totpPeriodSeconds
		}
	}
	if matched == 1 {
		return matchedStep, true
	}
	return 0, false
}

// VerifyTOTPCode verifies a 6-digit TOTP code against secret allowing +/-1 time step skew
// ([-30s, 0, +30s]) using constant-time comparison.
func VerifyTOTPCode(secret, code string, now time.Time) bool {
	_, ok := VerifyTOTPCodeStep(secret, code, now)
	return ok
}

// HashRecoveryCode normalizes a recovery code (uppercase, strips dashes/spaces) and returns
// its lowercase SHA-256 hex digest.
func HashRecoveryCode(code string) string {
	norm := strings.ToUpper(strings.TrimSpace(code))
	norm = strings.ReplaceAll(norm, "-", "")
	norm = strings.ReplaceAll(norm, " ", "")
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:])
}

// GenerateRecoveryCodes generates count human-readable one-time recovery codes (e.g. ABCD-1234-EFGH)
// along with their SHA-256 hex hashes. If count <= 0, defaults to 8.
func GenerateRecoveryCodes(count int) (plain []string, hashes []string, err error) {
	if count <= 0 {
		count = defaultRecoveryCount
	}
	plain = make([]string, 0, count)
	hashes = make([]string, 0, count)
	totalChars := recoveryCodeGroupCount * recoveryCodeGroupLen
	buf := make([]byte, totalChars)
	var b strings.Builder
	b.Grow(totalChars + recoveryCodeGroupCount - 1)

	for i := 0; i < count; i++ {
		if _, err := rand.Read(buf); err != nil {
			return nil, nil, fmt.Errorf("generate recovery code: %w", err)
		}
		b.Reset()
		for j := 0; j < totalChars; j++ {
			if j > 0 && j%recoveryCodeGroupLen == 0 {
				b.WriteByte('-')
			}
			// Alphabet length is 32 (power of 2), so & 0x1f has zero modulo bias.
			b.WriteByte(recoveryCodeAlphabet[buf[j]&0x1f])
		}
		code := b.String()
		plain = append(plain, code)
		hashes = append(hashes, HashRecoveryCode(code))
	}
	return plain, hashes, nil
}

// VerifyRecoveryCode checks code against stored SHA-256 hex hashes in constant time.
// If matched, returns the remaining hashes (with the consumed hash removed) and true.
func VerifyRecoveryCode(code string, hashes []string) (remaining []string, matched bool) {
	clean := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(code), "-", ""), " ", "")
	if clean == "" || len(hashes) == 0 {
		return hashes, false
	}
	target := HashRecoveryCode(clean)
	matchIdx := -1
	for i, h := range hashes {
		if subtle.ConstantTimeCompare([]byte(strings.ToLower(strings.TrimSpace(h))), []byte(target)) == 1 && matchIdx == -1 {
			matchIdx = i
		}
	}
	if matchIdx == -1 {
		return hashes, false
	}
	remaining = make([]string, 0, len(hashes)-1)
	remaining = append(remaining, hashes[:matchIdx]...)
	remaining = append(remaining, hashes[matchIdx+1:]...)
	return remaining, true
}
