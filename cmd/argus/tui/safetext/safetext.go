// Package safetext makes text from the server safe to show in a terminal.
//
// Whoever can send a signal chooses its text. In a terminal some characters are
// commands: they can rewrite the screen, set the title or write to the clipboard.
// The clients pass everything they receive through Clean or Error, so the screens
// never hold text that can do that.
package safetext

import (
	"fmt"
	"reflect"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// unsafe reports whether r is a control character (C0, DEL or C1), or one that
// changes the direction of text or cannot be seen. Joiners, which many scripts and
// emoji need, are not.
func unsafe(r rune) bool {
	switch {
	case r >= 0x20 && r < 0x7f, r == '\u200c', r == '\u200d':
		return false
	case unicode.IsControl(r):
		return true
	}
	return unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
}

func escape(s string, keep string, write func(b *strings.Builder, r rune)) string {
	bad := func(r rune) bool { return unsafe(r) && !strings.ContainsRune(keep, r) }
	if utf8.ValidString(s) && strings.IndexFunc(s, bad) < 0 {
		return s
	}
	var b strings.Builder
	for _, r := range s { // a byte that is not UTF-8 becomes U+FFFD
		if bad(r) {
			write(&b, r)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func visible(b *strings.Builder, r rune) {
	switch {
	case r == '\n':
		b.WriteString(`\n`)
	case r == '\r':
		b.WriteString(`\r`)
	case r == '\t':
		b.WriteString(`\t`)
	case r < 0x100:
		fmt.Fprintf(b, `\x%02x`, r)
	case r < 0x10000:
		fmt.Fprintf(b, `\u%04x`, r)
	default:
		fmt.Fprintf(b, `\U%08x`, r)
	}
}

// Line returns s with what is unsafe, and line breaks and tabs, written as escapes
// such as \x1b. So one can see that somebody tried.
func Line(s string) string { return escape(s, "", visible) }

// Text is Line for text of many lines: line breaks and tabs stay.
func Text(s string) string { return escape(s, "\n\t", visible) }

// JSON returns a JSON document with what is unsafe written as JSON escapes, so that
// it still means the same.
func JSON(doc string) string {
	return escape(doc, "\n\t", func(b *strings.Builder, r rune) {
		if hi, lo := utf16.EncodeRune(r); hi != unicode.ReplacementChar {
			fmt.Fprintf(b, `\u%04x\u%04x`, hi, lo)
			return
		}
		fmt.Fprintf(b, `\u%04x`, r)
	})
}

// Clean replaces every string in what v points to by its Line. Fields with the tag
// `safetext:"text"` get Text instead. Byte slices, such as json.RawMessage, stay as
// they are and must not be shown.
func Clean(v any) { clean(reflect.ValueOf(v), Line) }

func clean(v reflect.Value, with func(string) string) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			clean(v.Elem(), with)
		}
	case reflect.Interface:
		if !v.IsNil() && v.CanSet() {
			v.Set(cleaned(v.Elem(), with))
		}
	case reflect.String:
		if v.CanSet() {
			v.SetString(with(v.String()))
		}
	case reflect.Struct:
		for i := range v.NumField() {
			f := v.Type().Field(i)
			if f.Tag.Get("safetext") == "text" {
				clean(v.Field(i), Text)
			} else {
				clean(v.Field(i), with)
			}
		}
	case reflect.Slice, reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return
		}
		for i := range v.Len() {
			clean(v.Index(i), with)
		}
	case reflect.Map:
		if v.IsNil() || !v.CanInterface() {
			return
		}
		for _, key := range v.MapKeys() {
			value := cleaned(v.MapIndex(key), with)
			v.SetMapIndex(key, reflect.Value{})
			v.SetMapIndex(cleaned(key, with), value)
		}
	}
}

func cleaned(v reflect.Value, with func(string) string) reflect.Value {
	c := reflect.New(v.Type()).Elem()
	c.Set(v)
	clean(c, with)
	return c
}

// Error returns err with a safe text. errors.Is and errors.As see through it.
func Error(err error) error {
	if err == nil {
		return nil
	}
	return &safeError{Line(err.Error()), err}
}

type safeError struct {
	text string
	err  error
}

func (e *safeError) Error() string { return e.text }
func (e *safeError) Unwrap() error { return e.err }
