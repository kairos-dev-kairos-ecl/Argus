package auth

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type touchedKeys struct {
	ApiKeyStore
	key     APIKey
	touched int
}

func (s *touchedKeys) GetByHash(context.Context, string) (*APIKey, error) { return &s.key, nil }
func (s *touchedKeys) TouchLastUsed(context.Context, uuid.UUID, time.Time) error {
	s.touched++
	return nil
}

// Thousands of requests a second must not all write to the same row.
func TestValidateAPIKey_NotesUseOnceAMinute(t *testing.T) {
	for ago, want := range map[time.Duration]int{0: 1, 2 * time.Minute: 1, 30 * time.Second: 0} {
		s := &touchedKeys{}
		if ago > 0 {
			used := time.Now().Add(-ago)
			s.key.LastUsedAt = &used
		}
		_, err := ValidateAPIKey(context.Background(), s, "key")
		require.NoError(t, err)
		assert.Equal(t, want, s.touched, ago)
	}
}
