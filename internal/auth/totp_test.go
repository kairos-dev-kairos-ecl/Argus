package auth

import (
	"regexp"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateTOTPSecret(t *testing.T) {
	key, err := GenerateTOTPSecret("user@example.com", "ArgusXDR")
	require.NoError(t, err)
	require.NotNil(t, key)

	// Verify the URL contains the expected format: otpauth://totp/ArgusXDR:user@example.com
	assert.Contains(t, key.URL(), "otpauth://totp/ArgusXDR:user@example.com")
}

func TestMatchTOTPStep(t *testing.T) {
	const secret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ" // RFC 6238
	now := time.Unix(1_800_000_000, 0)                // the start of a step
	current := now.Unix() / 30

	for offset, want := range map[int64]bool{-3: false, -2: false, -1: true, 0: true, 1: false, 2: false} {
		code, err := totp.GenerateCode(secret, now.Add(time.Duration(offset)*30*time.Second))
		require.NoError(t, err)
		for _, at := range []time.Time{now, now.Add(29 * time.Second)} {
			step, ok := matchTOTPStep(secret, code, at)
			assert.Equal(t, want, ok, "offset %d at %d", offset, at.Unix())
			if ok {
				assert.Equal(t, current+offset, step)
			}
		}
	}
	for _, code := range []string{"", "12345", "abcdef"} {
		_, ok := matchTOTPStep(secret, code, now)
		assert.False(t, ok, code)
	}
}

func TestGenerateBackupCodes(t *testing.T) {
	codes, err := GenerateBackupCodes(8)
	require.NoError(t, err)
	require.Equal(t, 8, len(codes))

	// Verify all codes are 8 characters of [A-Z0-9]
	pattern := regexp.MustCompile(`^[A-Z0-9]{8}$`)
	for i, code := range codes {
		assert.True(t, pattern.MatchString(code), "code %d should be 8 [A-Z0-9] chars, got %s", i, code)
	}

	// Verify all codes are unique
	seen := make(map[string]bool)
	for _, code := range codes {
		assert.False(t, seen[code], "code %s is duplicated", code)
		seen[code] = true
	}
}

func TestHashBackupCode(t *testing.T) {
	key, user := []byte("key"), uuid.New()
	hash := hashBackupCode(key, user, "ABCD1234")

	assert.Equal(t, hash, hashBackupCode(key, user, "ABCD1234"))
	assert.Regexp(t, `^[0-9a-f]{64}$`, hash)
	assert.NotEqual(t, hash, hashBackupCode(key, user, "ABCD1235"), "code")
	assert.NotEqual(t, hash, hashBackupCode(key, uuid.New(), "ABCD1234"), "user")
	assert.NotEqual(t, hash, hashBackupCode([]byte("other"), user, "ABCD1234"), "key")
}
