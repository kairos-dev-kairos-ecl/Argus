//go:build unix

package tui_test

import (
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tui "github.com/argusxdr/argus/cmd/argus/tui"
	"github.com/argusxdr/argus/cmd/argus/tui/internal/fakeserver"
)

// Closing the terminal ends the session and leaves no file behind.
func TestHangUp(t *testing.T) {
	for name, editing := range map[string]bool{"in the application": false, "in the editor": true} {
		t.Run(name, func(t *testing.T) {
			o := fakeserver.Options{Answers: map[string]string{"GET /v1/signals": noSignals}}
			rules(&o, ruleOn)
			s := fakeserver.New(t, o)
			p := &program{t: t, dir: t.TempDir(), home: t.TempDir()}
			self, err := os.Executable()
			require.NoError(t, err)
			t.Setenv("HOME", p.home)
			t.Setenv("EDITOR", self)
			t.Setenv(editorDir, p.dir)
			in, keys, err := os.Pipe()
			require.NoError(t, err)
			defer func() { _, _ = in.Close(), keys.Close() }()
			write := func(text string) {
				_, err := keys.WriteString(text)
				require.NoError(t, err)
				time.Sleep(200 * time.Millisecond) // keys that come together are one text
			}
			done := make(chan error, 1)
			go func() {
				done <- tui.Run(tui.New(tui.Config{BaseURL: s.URL}), io.Discard, tea.WithInput(in), tea.WithOutput(p))
			}()

			for _, text := range []string{fakeserver.Email, "\t", fakeserver.Password, "\r"} {
				write(text)
			}
			p.until("the login", s.HasSession)
			if editing {
				write("4")
				p.until("the rules", func() bool { return len(s.Requests("GET /api/v1/rules")) == 1 })
				time.Sleep(200 * time.Millisecond)
				write("e")
				p.editor()
			}
			require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGHUP))
			if editing {
				require.NoError(t, put(filepath.Join(p.dir, "save"), nil)) // the terminal is closed for it as well
			}
			select {
			case err := <-done:
				assert.NoError(t, err)
			case <-time.After(10 * time.Second):
				t.Fatal("it goes on")
			}
			assert.False(t, s.HasSession())
			p.nothingLeft()
		})
	}
}
