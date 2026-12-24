package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/hotp"
	"github.com/pquerna/otp/totp"
)

// GenerateTOTPSecret creates a new TOTP secret for the given account email and issuer.
// Returns a *otp.Key which can be converted to a QR code or displayed as a manual entry string.
func GenerateTOTPSecret(accountEmail, issuer string) (*otp.Key, error) {
	opts := totp.GenerateOpts{
		Issuer:      issuer,
		AccountName: accountEmail,
	}
	return totp.Generate(opts)
}

// matchTOTPStep returns the 30-second step that code belongs to. Only the current
// and the previous step are considered (RFC 6238 section 5.2).
func matchTOTPStep(base32Secret, code string, now time.Time) (int64, bool) {
	current := now.Unix() / 30
	for _, step := range []int64{current, current - 1} {
		if hotp.Validate(code, uint64(step), base32Secret) {
			return step, true
		}
	}
	return 0, false
}

// GenerateBackupCodes generates n unique backup codes.
// Each code is 8 characters from the alphabet [A-Z0-9].
// Regenerates any duplicates found within the batch.
func GenerateBackupCodes(n int) ([]string, error) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	const codeLen = 8

	codes := make([]string, 0, n)
	seen := make(map[string]bool)

	for len(codes) < n {
		code := make([]byte, codeLen)
		b := make([]byte, codeLen)
		if _, err := rand.Read(b); err != nil {
			return nil, fmt.Errorf("failed to read random bytes: %w", err)
		}
		for i := 0; i < codeLen; i++ {
			// Use modulo to select from alphabet (36 chars)
			code[i] = alphabet[int(b[i])%len(alphabet)]
		}

		codeStr := string(code)
		if !seen[codeStr] {
			codes = append(codes, codeStr)
			seen[codeStr] = true
		}
		// If duplicate, loop will regenerate
	}

	return codes, nil
}

// hashBackupCode returns the stored form of a backup code, ignoring case and
// spaces around it. It is keyed, because
// all possible codes could be tried against a plain hash in minutes.
func hashBackupCode(key []byte, userID uuid.UUID, code string) string {
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "backup-code:%s:%s", userID, strings.ToUpper(strings.TrimSpace(code)))
	return hex.EncodeToString(mac.Sum(nil))
}
