//go:build integration

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// built is argus as the tests run it. The first test that needs it builds it.
var built struct {
	once sync.Once
	dir  string
	path string
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	removeProgram()
	os.Exit(code)
}

// buildProgram returns the path of argus, which all tests share.
func buildProgram(t *testing.T) string {
	t.Helper()
	built.once.Do(func() {
		if built.dir, built.err = os.MkdirTemp("", "argus-test-"); built.err != nil {
			return
		}
		built.path = filepath.Join(built.dir, "argus")
		if runtime.GOOS == "windows" {
			built.path += ".exe"
		}
		if out, err := exec.Command("go", "build", "-o", built.path, ".").CombinedOutput(); err != nil {
			built.err = fmt.Errorf("go build: %w\n%s", err, out)
		}
	})
	require.NoError(t, built.err)
	return built.path
}

// startCommand starts cmd, for which the test must wait. If the test fails before that,
// the program does not outlive it.
func startCommand(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
}

// removeProgram removes what buildProgram made. Windows can refuse that for a while
// after the last process has ended, which is no reason for the tests to fail.
func removeProgram() {
	if built.dir == "" {
		return
	}
	var err error
	for range 20 {
		if err = os.RemoveAll(built.dir); err == nil {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	fmt.Fprintln(os.Stderr, "could not remove the program of the tests:", err)
}
