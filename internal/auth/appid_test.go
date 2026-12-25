package auth

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidAppID(t *testing.T) {
	for _, id := range []string{"my-app", "ab", "0a", "a-", "0-", strings.Repeat("a", 63)} {
		assert.True(t, ValidAppID(id), id)
	}
	for _, id := range []string{"", "a", "-ab", "My-app", "my app", "my_app", " my-app", "my-app\n", "é-app", "a.b", strings.Repeat("a", 64)} {
		assert.False(t, ValidAppID(id), "%q", id)
	}
}
