package screens

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/argusxdr/argus/cmd/argus/tui/api"
	"github.com/argusxdr/argus/cmd/argus/tui/safetext"
	tea "github.com/charmbracelet/bubbletea"
)

// EditRuleMsg asks the application to run Editor with tea.Exec, so that the terminal
// belongs to the editor alone, and to pass on what Editor.Done returns.
type EditRuleMsg struct {
	Editor *RuleEditor
}

// ruleDraft is what the user has written for a rule. While it cannot be saved it is
// kept, in memory only.
type ruleDraft struct {
	text string
	base string // the rule on the server that the user knows of, as readRule returns it
}

// ruleEditedMsg is a rule that the user has changed in the editor.
type ruleEditedMsg struct {
	ruleID string
	draft  ruleDraft
}

var errRuleChanged = errors.New("the rule was changed on the server while you edited it, so it was not saved. " +
	"The version of the server is shown here. If you save yours again, it replaces that one")

// ForRules reports whether msg is for the rules screen.
func ForRules(msg tea.Msg) bool {
	switch msg.(type) {
	case RulesLoadedMsg, RuleUpdatedMsg, RuleToggleResultMsg, ruleEditedMsg:
		return true
	}
	return false
}

// RuleEditor runs the user's editor on a rule. It is a tea.ExecCommand.
//
// SECURITY: the file is in a directory of its own in the home of the user (0700), only
// they can read it (0600), and it exists only while Run does. The editor is started
// directly, never by a shell. No message contains the path.
type RuleEditor struct {
	ruleID         string
	draft          ruleDraft // its text is first what the editor opens, and then what it has saved
	written        bool      // the editor has saved the file
	stdin          io.Reader
	stdout, stderr io.Writer
}

// SetStdin implements tea.ExecCommand.
func (e *RuleEditor) SetStdin(r io.Reader) { e.stdin = r }

// SetStdout implements tea.ExecCommand.
func (e *RuleEditor) SetStdout(w io.Writer) { e.stdout = w }

// SetStderr implements tea.ExecCommand.
func (e *RuleEditor) SetStderr(w io.Writer) { e.stderr = w }

// Run implements tea.ExecCommand.
func (e *RuleEditor) Run() error {
	editor, args, err := resolveEditor()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return errors.New("you have no home directory for the file")
	}
	dir, err := os.MkdirTemp(home, "argus-rule-*") // with mode 0700
	if err != nil {
		return errors.New("cannot create a directory for the file in your home directory")
	}
	defer func() { _ = os.RemoveAll(dir) }()
	file := filepath.Join(dir, "rule.json")
	if err = os.WriteFile(file, []byte(e.draft.text), 0o600); err != nil {
		return errors.New("cannot write the file")
	}
	// An old time shows whether the editor saves the file, even if it is the same text
	old := time.Unix(1_000_000_000, 0)
	if err = os.Chtimes(file, old, old); err != nil {
		return errors.New("cannot write the file")
	}
	cmd := exec.Command(editor, append(args, file)...) // #nosec G204 -- the user's own choice
	cmd.Stdin, cmd.Stdout, cmd.Stderr = e.stdin, e.stdout, e.stderr
	if err = cmd.Run(); err != nil {
		return fmt.Errorf("the editor failed: %w", err)
	}
	info, err := os.Stat(file)
	if err != nil {
		return errors.New("cannot read the file")
	}
	text, err := os.ReadFile(file) // #nosec G304 -- created above
	if err != nil {
		return errors.New("cannot read the file")
	}
	e.draft.text, e.written = string(text), !info.ModTime().Equal(old)
	return nil
}

// Done returns the message for the rules screen after Run, or after err if Run was
// not possible.
func (e *RuleEditor) Done(err error) tea.Msg {
	if err != nil {
		return RuleUpdatedMsg{RuleID: e.ruleID, Err: err} // a text that was kept still is
	}
	var before, after bytes.Buffer
	invalid := json.Compact(&after, e.draft.json())
	switch {
	case !e.written:
	case invalid != nil:
		return RuleUpdatedMsg{RuleID: e.ruleID, draft: &e.draft, Err: errors.New("the rule is not valid JSON, so it was not saved")}
	case json.Compact(&before, []byte(e.draft.base)) != nil || !bytes.Equal(before.Bytes(), after.Bytes()):
		return ruleEditedMsg{e.ruleID, e.draft}
	}
	return RuleUpdatedMsg{RuleID: e.ruleID, Unchanged: true}
}

// json returns the text without the mark that some editors on Windows put before it.
func (d ruleDraft) json() []byte { return []byte(strings.TrimPrefix(d.text, "\ufeff")) }

func rulePath(ruleID string) string { return "/api/v1/rules/" + url.PathEscape(ruleID) }

// readRule returns a rule as it is now on the server, as text for the editor. The one
// in the list can be old, and saving it would undo what has changed since.
func readRule(client *api.Client, ruleID string) (string, error) {
	if client == nil {
		return "", errors.New("not connected")
	}
	var rule json.RawMessage
	if err := client.Get(context.Background(), rulePath(ruleID), &rule); err != nil {
		return "", err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, rule, "", "  "); err != nil || string(rule) == "null" {
		return "", errors.New("the server has no definition of this rule")
	}
	// An editor could pass control characters on to the terminal
	return safetext.JSON(pretty.String()) + "\n", nil
}

// openRule opens a rule, or the text that the user has written for it before.
func openRule(client *api.Client, ruleID string, kept *ruleDraft) tea.Cmd {
	return func() tea.Msg {
		if kept != nil {
			return EditRuleMsg{&RuleEditor{ruleID: ruleID, draft: *kept}}
		}
		rule, err := readRule(client, ruleID)
		if err != nil {
			return RuleUpdatedMsg{RuleID: ruleID, Err: err}
		}
		return EditRuleMsg{&RuleEditor{ruleID: ruleID, draft: ruleDraft{text: rule, base: rule}}}
	}
}

// saveRule saves a draft, unless the rule is no longer the one that the user knows.
func saveRule(client *api.Client, edited ruleEditedMsg) tea.Cmd {
	return func() tea.Msg {
		draft := edited.draft
		failed := func(err error) tea.Msg { return RuleUpdatedMsg{RuleID: edited.ruleID, draft: &draft, Err: err} }
		now, err := readRule(client, edited.ruleID)
		if err != nil {
			return failed(fmt.Errorf("not saved: %w", err))
		}
		if now != draft.base {
			draft.base = now // from here on they know
			return failed(errRuleChanged)
		}
		if err = client.Put(context.Background(), rulePath(edited.ruleID), json.RawMessage(draft.json()), nil); err != nil {
			return failed(fmt.Errorf("not saved: %w", err))
		}
		return RuleUpdatedMsg{RuleID: edited.ruleID, NewYAML: safetext.JSON(string(draft.json()))}
	}
}

// resolveEditor returns the path of the editor and its arguments. That is $EDITOR, or
// if it is not set vi, nano or notepad.
func resolveEditor() (path string, args []string, err error) {
	if editor := strings.TrimSpace(os.Getenv("EDITOR")); editor != "" {
		if path, err = exec.LookPath(editor); err == nil { // it can have spaces in it
			return path, nil, nil
		}
		words := strings.Fields(editor)
		if path, err = exec.LookPath(words[0]); err == nil {
			return path, words[1:], nil
		}
		return "", nil, errors.New("the program in $EDITOR was not found. Set it to a name in your PATH or a full path")
	}
	for _, candidate := range []string{"vi", "nano", "notepad"} {
		if path, err = exec.LookPath(candidate); err == nil {
			return path, nil, nil
		}
	}
	return "", nil, errors.New("no editor found, set $EDITOR")
}
