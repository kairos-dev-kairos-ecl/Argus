package tui_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tui "github.com/argusxdr/argus/cmd/argus/tui"
	"github.com/argusxdr/argus/cmd/argus/tui/internal/fakeserver"
)

// editorDir is set for the process that plays the editor of the user: this program
// itself, so that the tests need no other.
const editorDir = "ARGUS_TEST_EDITOR_DIR"

func TestMain(m *testing.M) {
	if dir := os.Getenv(editorDir); dir != "" {
		if err := playEditor(dir, os.Args[len(os.Args)-1]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// opened is what the editor has found.
type opened struct {
	Path, Text        string
	FileMode, DirMode fs.FileMode
}

// playEditor says what it has opened, waits for the text to save, and saves it.
func playEditor(dir, path string) error {
	text, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	file, err := os.Stat(path)
	if err != nil {
		return err
	}
	parent, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return err
	}
	data, _ := json.Marshal(opened{path, string(text), file.Mode().Perm(), parent.Mode().Perm()})
	if err = put(filepath.Join(dir, "opened"), data); err != nil {
		return err
	}
	for range 1000 {
		if save, err := os.ReadFile(filepath.Join(dir, "save")); err == nil {
			if len(save) == 0 {
				return nil // :q
			}
			return os.WriteFile(path, save, 0o600)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fmt.Errorf("nothing to save")
}

// put writes a file that others see only when it is complete.
func put(path string, data []byte) error {
	if err := os.WriteFile(path+".new", data, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// program runs the application in the real Bubbletea, which starts the editor.
type program struct {
	t   *testing.T
	p   *tea.Program
	mu  sync.Mutex
	out bytes.Buffer
	now string // the screen
	// dir is where the editor leaves what it has opened, and home where the user lives
	dir, home string
}

func (p *program) Write(data []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out.Write(data)
}

type watched struct {
	tea.Model
	p *program
}

func (w watched) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	m, cmd := w.Model.Update(msg)
	return watched{m, w.p}, cmd
}

func (w watched) View() string {
	view := w.Model.View()
	w.p.mu.Lock()
	defer w.p.mu.Unlock()
	w.p.now = stripANSI(view)
	return view
}

func runProgram(t *testing.T, url string) *program {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)
	p := &program{t: t, dir: t.TempDir(), home: t.TempDir()}
	t.Setenv("HOME", p.home)
	t.Setenv("USERPROFILE", p.home)
	t.Setenv("EDITOR", self)
	t.Setenv(editorDir, p.dir)
	in, keys, err := os.Pipe() // nobody types: keys come with Send
	require.NoError(t, err)
	p.p = tea.NewProgram(watched{tui.New(tui.Config{BaseURL: url}), p}, tea.WithInput(in), tea.WithOutput(p),
		tea.WithAltScreen(), tea.WithoutSignalHandler())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = p.p.Run()
	}()
	t.Cleanup(func() {
		_ = keys.Close()
		p.p.Kill()
		<-done
		_ = in.Close()
	})
	p.p.Send(tea.WindowSizeMsg{Width: 140, Height: 50})
	return p
}

func (p *program) write(text string) {
	for _, r := range text {
		p.p.Send(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
}

func (p *program) press(key tea.KeyType) { p.p.Send(tea.KeyMsg{Type: key}) }

func (p *program) view() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.now
}

func (p *program) until(what string, done func() bool) {
	p.t.Helper()
	for end := time.Now().Add(10 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			p.t.Fatalf("not reached: %s. The screen:\n%s", what, p.view())
		}
	}
}

func (p *program) see(text string) {
	p.t.Helper()
	p.until("see "+text, func() bool { return strings.Contains(p.view(), text) })
}

// editor waits until the editor has opened a file.
func (p *program) editor() (found opened) {
	p.t.Helper()
	p.until("the editor", func() bool {
		data, err := os.ReadFile(filepath.Join(p.dir, "opened"))
		return err == nil && json.Unmarshal(data, &found) == nil
	})
	return found
}

// save lets the editor save the text, or nothing, and exit.
func (p *program) save(text string) {
	p.t.Helper()
	require.NoError(p.t, put(filepath.Join(p.dir, "save"), []byte(text)))
}

const (
	ruleOn  = `{"id":"r1","name":"Rate spike","tier":1,"enabled":true,"severity":4}`
	ruleOff = `{"id":"r1","name":"Rate spike","tier":1,"enabled":false,"severity":4}`
)

func rules(o *fakeserver.Options, rule string) {
	enabled := strings.Contains(rule, `"enabled":true`)
	o.Answers["GET /api/v1/rules"] = fmt.Sprintf(`{"rules":[{"id":"r1","name":"Rate spike","enabled":%v,"config":%s}]}`, enabled, rule)
	o.Answers["GET /api/v1/rules/r1"] = rule
	o.Answers["PUT /api/v1/rules/r1"] = rule
}

func openRules(t *testing.T) (*fakeserver.Server, *program) {
	t.Helper()
	o := fakeserver.Options{Answers: map[string]string{"GET /v1/signals": noSignals}}
	rules(&o, ruleOn)
	s := fakeserver.New(t, o)
	p := runProgram(t, s.URL)
	p.write(fakeserver.Email)
	p.press(tea.KeyTab)
	p.write(fakeserver.Password)
	p.press(tea.KeyEnter)
	p.see("Live Signals")
	p.write("4")
	p.see("Rate spike")
	p.press(tea.KeyEnter)
	return s, p
}

const putRule = "PUT /api/v1/rules/r1"

// An editor in which nothing is changed changes nothing: not even a toggle that
// happened just before.
func TestEditingAfterAToggle(t *testing.T) {
	s, p := openRules(t)
	p.write("t")
	p.see("Confirm disable")
	s.Set(func(o *fakeserver.Options) { rules(o, ruleOff) })
	p.write("y")
	p.see("disabled")
	require.Len(t, s.Requests(putRule), 1)

	p.write("e")
	assert.JSONEq(t, ruleOff, p.editor().Text, "the editor has an old copy")
	p.save("")
	p.see("not changed")
	assert.Len(t, s.Requests(putRule), 1, "the rule was sent although nothing was changed")
}

// The rule may have been changed by somebody else since the list was loaded.
func TestEditingARule(t *testing.T) {
	s, p := openRules(t)
	s.Set(func(o *fakeserver.Options) { rules(o, ruleOff) })
	p.write("e")
	file := p.editor()
	assert.JSONEq(t, ruleOff, file.Text)
	assert.Equal(t, p.home, filepath.Dir(filepath.Dir(file.Path)), "not in the home of the user")
	assert.True(t, strings.HasPrefix(filepath.Base(filepath.Dir(file.Path)), "argus-rule-"), file.Path)
	if runtime.GOOS != "windows" { // which has no such modes; the home of the user is private there
		assert.Equal(t, fs.FileMode(0o600), file.FileMode)
		assert.Equal(t, fs.FileMode(0o700), file.DirMode)
	}
	// Bubbletea has left the terminal to the editor, so it does not read its keys
	p.mu.Lock()
	assert.Contains(t, p.out.String(), "\x1b[?1049l", "the application still has the terminal")
	p.mu.Unlock()

	lists := len(s.Requests("GET /api/v1/rules"))
	changed := strings.Replace(ruleOff, "Rate spike", "Rate drop", 1)
	s.Set(func(o *fakeserver.Options) {
		rules(o, changed)
		o.Answers["GET /api/v1/rules/r1"] = ruleOff // until it is saved
		o.Answers["GET /api/v1/rules"] = strings.ReplaceAll(o.Answers["GET /api/v1/rules"], "Rate spike", "Rate drop")
	})
	p.save(changed)
	p.see("Rule updated")
	p.see("Rate drop")
	sent := s.Requests(putRule)
	require.Len(t, sent, 1)
	assert.JSONEq(t, changed, sent[0].Body)
	assert.Greater(t, len(s.Requests("GET /api/v1/rules")), lists, "the list is not loaded again")
	left, err := os.ReadDir(p.home)
	require.NoError(t, err)
	assert.Empty(t, left, "the file was not removed")
}

func TestEditingARuleThatIsNotSaved(t *testing.T) {
	t.Run("not JSON", func(t *testing.T) {
		s, p := openRules(t)
		p.write("e")
		p.editor()
		p.save(`{"id":`)
		p.see("not valid JSON")
		assert.Empty(t, s.Requests(putRule))
		left, err := os.ReadDir(p.home)
		require.NoError(t, err)
		assert.Empty(t, left, "the file was not removed")
	})
	t.Run("refused", func(t *testing.T) {
		s, p := openRules(t)
		p.write("e")
		p.editor()
		s.Set(func(o *fakeserver.Options) {
			o.Answers[putRule] = "severity is wrong"
			o.Statuses = map[string]int{putRule: http.StatusBadRequest}
		})
		p.save(`{"severity":99}`)
		p.see("severity is wrong")
	})
	t.Run("cannot be read", func(t *testing.T) {
		s, p := openRules(t)
		s.Set(func(o *fakeserver.Options) {
			o.Answers["GET /api/v1/rules/r1"] = "internal error"
			o.Statuses = map[string]int{"GET /api/v1/rules/r1": http.StatusInternalServerError}
		})
		p.write("e")
		p.see("internal error (500)")
		assert.NoFileExists(t, filepath.Join(p.dir, "opened"))
	})
}

// If the user has gone elsewhere before the rule comes, no editor takes their keys.
func TestEditorDoesNotOpenElsewhere(t *testing.T) {
	_, p := openRules(t)
	p.write("e1")
	p.see("Live Signals")
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(p.dir, "opened")); err == nil {
		t.Fatal("the editor is open")
	}
}

// resized sets the size of the window.
func (term *terminal) resized(width, height int) {
	term.handle(tea.WindowSizeMsg{Width: width, Height: height})
}

var sizes = [][2]int{{140, 50}, {140, 24}, {80, 24}}

// fits checks that no line is pushed off the screen.
func (term *terminal) fits(what string, height int) {
	term.t.Helper()
	assert.LessOrEqual(term.t, lipgloss.Height(term.view()), height, "%s:\n%s", what, term.view())
}

// The rule to which a key applies is always on the screen.
func TestSelectedRuleIsVisible(t *testing.T) {
	var list []string
	for i := range 60 {
		list = append(list, fmt.Sprintf(`{"id":"r%d","name":"Rule %d.","enabled":true,"config":{"name":"Config %d.","text":"%s","a":[1,2,3,4,5,6,7,8,9]}}`,
			i, i, i, strings.Repeat("long ", 40)))
	}
	s := fakeserver.New(t, fakeserver.Options{Answers: map[string]string{
		"GET /v1/signals": noSignals, "GET /api/v1/rules": `{"rules":[` + strings.Join(list, ",") + `]}`}})
	for _, size := range sizes {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			term := open(t, s.URL)
			term.resized(size[0], size[1])
			term.signIn()
			term.write("4")
			term.see("60 rules")
			at := 0
			check := func(what string) {
				t.Helper()
				term.fits(what, size[1])
				row, name := fmt.Sprintf("Rule %d.", at), fmt.Sprintf("Config %d.", at)
				assert.GreaterOrEqual(t, strings.Count(term.view(), row), 2, "%s: %s is not in the list and over its text:\n%s", what, row, term.view())
				assert.Contains(t, term.view(), name, what)
			}
			check("at first")
			for range 45 {
				term.press(tea.KeyDown)
				at++
				check("down")
			}
			for range 20 {
				term.press(tea.KeyUp)
				at--
				check("up")
			}
			term.press(tea.KeyEnter)
			check("enter")
			term.press(tea.KeyDown) // scrolls the text
			check("text")
			term.press(tea.KeyEsc)
			term.press(tea.KeyDown)
			at++
			check("list again")
			term.write("t")
			assert.Contains(t, term.view(), fmt.Sprintf(`"Rule %d."`, at))
			term.write("n")
			term.write("r")
			term.see("60 rules")
			term.until("loaded", func() bool { return !strings.Contains(term.view(), "loading") })
			check("loaded again")
		})
	}
}

func TestRulesThatCannotBeLoaded(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{
		Answers:  map[string]string{"GET /v1/signals": noSignals, "GET /api/v1/rules": "internal error"},
		Statuses: map[string]int{"GET /api/v1/rules": http.StatusInternalServerError},
	})
	term := open(t, s.URL)
	term.signIn()
	term.write("4")
	term.see("Error: internal error (500)")
	assert.NotContains(t, term.view(), "No rules found")
}

// Whether the list is live is visible in a small window too, as is everything else.
func TestScreensFitTheWindow(t *testing.T) {
	many := func(format string) string {
		var all []string
		for i := range 100 {
			all = append(all, strings.ReplaceAll(format, "#", fmt.Sprint(i)))
		}
		return strings.Join(all, ",")
	}
	s := fakeserver.New(t, fakeserver.Options{Answers: map[string]string{
		"GET /v1/signals":    `{"signals":[` + many(`{"signal_id":"s#","layer":7,"category":"c#"}`) + `]}`,
		"GET /api/v1/alerts": `{"alerts":[` + many(`{"id":"a#","title":"Alert #","status":"open"}`) + `]}`,
		"GET /api/v1/users":  `{"users":[` + many(`{"id":"u#","email":"u#@example.com","role":"viewer","status":"active"}`) + `]}`,
		"GET /api/v1/audit":  `{"entries":[` + many(`{"id":"e#","action":"user.create"}`) + `]}`,
	}}) // no stream
	for _, size := range sizes {
		term := open(t, s.URL)
		term.resized(size[0], size[1])
		term.signIn()
		term.see("100 signals")
		term.see("not live")
		term.fits("signals", size[1])
		for range 60 {
			term.press(tea.KeyDown)
		}
		term.write("/")
		term.fits("signals with a filter", size[1])
		term.press(tea.KeyEsc)
		for key, text := range map[string]string{"3": "100 open", "5": "100 users", "6": "100 entries"} {
			term.write(key)
			term.see(text)
			term.until("loaded", func() bool { return !strings.Contains(term.view(), "loading") })
			term.fits(text, size[1])
		}
	}
}

func TestLongErrorsAreWrapped(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{
		Answers:  map[string]string{"GET /v1/signals": strings.Repeat("long ", 40) + "END"},
		Statuses: map[string]int{"GET /v1/signals": http.StatusInternalServerError},
	})
	term := open(t, s.URL)
	term.resized(80, 24)
	term.signIn()
	flat := func(s string) string { return strings.NewReplacer("\n", "", " ", "", "│", "").Replace(s) }
	term.until("the end of the error", func() bool { return strings.Contains(flat(term.view()), "longEND") })
	for _, line := range strings.Split(term.view(), "\n") {
		assert.LessOrEqual(t, lipgloss.Width(line), 80, line)
	}
}

// A login that has not ended yet is not left behind as a session nobody knows of.
func TestQuittingDuringALogin(t *testing.T) {
	hold := make(chan struct{})
	s := fakeserver.New(t, fakeserver.Options{HoldLogin: hold})
	term := open(t, s.URL)
	term.write(fakeserver.Email)
	term.press(tea.KeyTab)
	term.write(fakeserver.Password)
	term.press(tea.KeyEnter)
	term.until("login", func() bool { return len(s.Requests("POST /api/v1/auth/login")) == 1 })
	term.press(tea.KeyCtrlC)
	time.AfterFunc(100*time.Millisecond, func() { close(hold) })
	require.NoError(t, term.m.(*tui.AppModel).EndSession())
	assert.Len(t, s.Requests("POST /api/v1/auth/logout"), 1)
	assert.False(t, s.HasSession())
}

// again makes the editor ready for the next file.
func (p *program) again() {
	p.t.Helper()
	for _, name := range []string{"opened", "save"} {
		require.NoError(p.t, os.Remove(filepath.Join(p.dir, name)))
	}
}

// nothingLeft checks that no text is on the disk.
func (p *program) nothingLeft() {
	p.t.Helper()
	left, err := os.ReadDir(p.home)
	require.NoError(p.t, err)
	assert.Empty(p.t, left, "a file was not removed")
}

// A change that somebody else has made meanwhile is not overwritten without a word.
func TestRuleChangedDuringTheEdit(t *testing.T) {
	s, p := openRules(t)
	p.write("e")
	p.editor()
	s.Set(func(o *fakeserver.Options) { rules(o, ruleOff) })
	mine := strings.Replace(ruleOn, "Rate spike", "My name", 1)
	p.save(mine)
	p.see("changed on the server")
	assert.Empty(t, s.Requests(putRule))
	p.see(`"enabled": false`) // the version of the server
	p.nothingLeft()

	p.again()
	p.write("e")
	assert.Equal(t, mine, p.editor().Text, "the text of the user is lost")
	p.save(mine) // now they know
	p.see("Rule updated")
	require.Len(t, s.Requests(putRule), 1)
	assert.JSONEq(t, mine, s.Requests(putRule)[0].Body)

	p.again()
	p.write("e")
	assert.JSONEq(t, ruleOff, p.editor().Text, "the text was saved, but is still kept")
	p.save("")
}

func TestTextThatCannotBeSavedIsKept(t *testing.T) {
	valid := strings.Replace(ruleOn, "Rate spike", "My name", 1)
	for name, test := range map[string]struct {
		text   string
		status int
	}{
		"not JSON": {`{"name":"My name",`, 0},
		"refused":  {valid, http.StatusBadRequest},
		"trouble":  {valid, http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			s, p := openRules(t)
			if test.status != 0 {
				s.Set(func(o *fakeserver.Options) { o.Statuses = map[string]int{putRule: test.status} })
			}
			p.write("e")
			p.editor()
			p.save(test.text)
			p.see("Your text is kept")
			p.nothingLeft()

			p.again()
			p.write("e")
			assert.Equal(t, test.text, p.editor().Text, "the text of the user is lost")
			p.save("") // closed without saving
			p.see("your text was dropped")
			p.nothingLeft()

			p.again()
			p.write("e")
			assert.JSONEq(t, ruleOn, p.editor().Text)
			p.save("")
		})
	}
}

func TestKeptTextIsNotForTheNextUser(t *testing.T) {
	_, p := openRules(t)
	p.write("e")
	p.editor()
	p.save(`{"name":"My secret",`)
	p.see("not valid JSON")
	p.write("L")
	p.see("Signed out")
	p.write(fakeserver.Email)
	p.press(tea.KeyTab)
	p.write(fakeserver.Password)
	p.press(tea.KeyEnter)
	p.see("Live Signals")
	p.write("4")
	p.see("Rate spike")
	p.again()
	p.write("e")
	assert.JSONEq(t, ruleOn, p.editor().Text)
	p.save("")
}

func TestEditorSetting(t *testing.T) {
	t.Run("with arguments", func(t *testing.T) {
		_, p := openRules(t)
		self := os.Getenv("EDITOR")
		if strings.Contains(self, " ") {
			t.Skip("the path of the tests has a space")
		}
		t.Setenv("EDITOR", self+" --wait")
		p.write("e")
		assert.JSONEq(t, ruleOn, p.editor().Text)
		p.save("")
	})
	t.Run("not found", func(t *testing.T) {
		_, p := openRules(t)
		t.Setenv("EDITOR", "no-such-editor --wait")
		p.write("e")
		p.see("$EDITOR")
		assert.NoFileExists(t, filepath.Join(p.dir, "opened"))
	})
}
