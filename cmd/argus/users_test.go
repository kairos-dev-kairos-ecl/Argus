package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

// breaches is an auth.BreachChecker that knows the passwords in it.
type breaches map[string]bool

func (b breaches) Breached(_ context.Context, password string) bool { return b[password] }

func TestCheckNewPassword(t *testing.T) {
	const good, known = "correct horse battery", "password password password"
	for _, tc := range []struct{ password, confirm, refused string }{
		{good, good, ""},
		{good, "correct horse", "do not match"},
		{"14 characters!", "14 characters!", "at least 15"},
		{known, known, "breach"},
	} {
		err := checkNewPassword(context.Background(), tc.password, tc.confirm, breaches{known: true})
		if tc.refused == "" {
			assert.NoError(t, err)
		} else {
			assert.ErrorContains(t, err, tc.refused)
		}
	}
}
