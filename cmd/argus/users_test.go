package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAskTwice(t *testing.T) {
	const good = "correct horse battery"
	broken := errors.New("broken")
	for _, tc := range []struct {
		first, second string
		err           error
		refused       string
	}{
		{good, good, nil, ""},
		{good, "correct horse", nil, "do not match"},
		{good, good, broken, "broken"},
	} {
		answers := []string{tc.first, tc.second}
		password, err := askTwice(func(string) (string, error) {
			answer := answers[0]
			answers = answers[1:]
			return answer, tc.err
		})
		if tc.refused == "" {
			assert.NoError(t, err)
			assert.Equal(t, good, password)
			assert.Empty(t, answers, "asked once")
		} else {
			assert.ErrorContains(t, err, tc.refused)
			assert.Empty(t, password)
		}
	}
}

func TestPasswordFrom(t *testing.T) {
	for in, want := range map[string]string{
		"correct horse":      "correct horse",
		"correct horse\n":    "correct horse",
		"correct horse\r\n":  "correct horse",
		"  spaces count  \n": "  spaces count  ",
		"Zoë":                "Zoë",
	} {
		got, err := passwordFrom(strings.NewReader(in))
		assert.NoError(t, err, "%q", in)
		assert.Equal(t, want, got)
	}
	for in, refused := range map[string]string{
		"": "empty", "\n": "empty", "\r\n": "empty",
		"two\nlines\n": "one line", "correct\n\n": "one line", "\ufeffcorrect": "one line",
		"c\x00o\x00": "one line", "\xff\xfe": "one line",
	} {
		_, err := passwordFrom(strings.NewReader(in))
		assert.ErrorContains(t, err, refused, "%q", in)
	}
	// Cut off, but still too long for the rules
	got, err := passwordFrom(strings.NewReader(strings.Repeat("a", 100<<10)))
	assert.NoError(t, err)
	assert.Greater(t, len(got), 72)
}

func TestPrintable(t *testing.T) {
	for in, want := range map[string]string{
		"Zoë O'Neill <z@example.com>": "Zoë O'Neill <z@example.com>",
		"\x1b[2J\r\n\t\u202e\u009b":   `\x1b[2J\r\n\t\u202e\u009b`,
		"\xff":                        `\xff`,
	} {
		assert.Equal(t, want, printable(in))
	}
}
