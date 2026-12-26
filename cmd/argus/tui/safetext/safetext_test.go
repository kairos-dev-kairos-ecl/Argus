package safetext_test

import (
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argusxdr/argus/cmd/argus/tui/safetext"
)

func TestLine(t *testing.T) {
	for in, want := range map[string]string{
		"plain, größer, 日本, 👩‍💻":          "plain, größer, 日本, 👩‍💻",
		"\x1b[2J":                         `\x1b[2J`,
		"\x1b]52;c;ZXZpbA==\x07":          `\x1b]52;c;ZXZpbA==\x07`, // clipboard
		"\x1b]0;title\x1b\\":              `\x1b]0;title\x1b\`,
		"a\u009b2Jb":                      `a\x9b2Jb`,   // CSI as one character
		"a\x9b2Jb":                        "a\ufffd2Jb", // and as one byte
		"a\r\nb\tc\x7f\x00":               `a\r\nb\tc\x7f\x00`,
		"user\u202egpj.exe":               `user\u202egpj.exe`, // right to left
		"a\u200bb\u2028c\U000e0041\u00ad": `a\u200bb\u2028c\U000e0041\xad`,
	} {
		assert.Equal(t, want, safetext.Line(in), "%q", in)
	}
	assert.Equal(t, "a\n\tb"+`\r\x1b`, safetext.Text("a\n\tb\r\x1b"))
}

func TestJSON_MeansTheSame(t *testing.T) {
	doc := "{\n\t\"a\": \"\u009b\U000e0041\u202e\\u001b\"\n}"
	shown := safetext.JSON(doc)
	assert.Equal(t, "{\n\t\"a\": \"\\u009b\\udb40\\udc41\\u202e\\u001b\"\n}", shown)
	assert.JSONEq(t, doc, shown)
}

func TestClean(t *testing.T) {
	type inner struct{ S string }
	type outer struct {
		inner
		In      inner
		P       *string
		Nil     *string
		L       []inner
		A       any
		M       map[string]any
		Text    string `safetext:"text"`
		Raw     json.RawMessage
		private string
		N       int
	}
	s := "\x1b"
	v := outer{inner: inner{"\x1b"}, In: inner{"\x1b"}, P: &s, L: []inner{{"\x1b"}}, A: "\x1b",
		M:    map[string]any{"\x1b": []any{"\x1b", 1.5, nil, map[string]any{"k": "\x1b"}}},
		Text: "\n\x1b", Raw: json.RawMessage("\"\x1b\""), private: "\x1b", N: 3}
	safetext.Clean(&v)
	const esc = `\x1b`
	assert.Equal(t, inner{esc}, v.inner)
	assert.Equal(t, inner{esc}, v.In)
	assert.Equal(t, esc, *v.P)
	assert.Equal(t, []inner{{esc}}, v.L)
	assert.Equal(t, esc, v.A)
	assert.Equal(t, map[string]any{esc: []any{esc, 1.5, nil, map[string]any{"k": esc}}}, v.M)
	assert.Equal(t, "\n"+esc, v.Text)
	assert.Equal(t, "\"\x1b\"", string(v.Raw))
	assert.Equal(t, 3, v.N)
	_ = v.private
	safetext.Clean(nil)
}

func TestError(t *testing.T) {
	err := safetext.Error(errors.Join(io.EOF, errors.New("\x1b")))
	require.ErrorIs(t, err, io.EOF)
	assert.Equal(t, `EOF\n\x1b`, err.Error())
	assert.NoError(t, safetext.Error(nil))
}
