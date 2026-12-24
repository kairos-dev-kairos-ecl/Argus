package secrets

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noConfiguredKeys keeps keys of the machine that runs the tests out of them.
func noConfiguredKeys(t *testing.T) {
	t.Helper()
	SetStore(nil)
	t.Setenv("ARGUS_JWT_PRIVATE_KEY_PEM", "")
	t.Setenv("ARGUS_MFA_ENCRYPTION_KEY", "")
}

func rsaPEM(t *testing.T, bits int) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, bits)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

func TestBootstrap_KeysSurviveARestart(t *testing.T) {
	noConfiguredKeys(t)
	dir := filepath.Join(t.TempDir(), "not", "yet", "there")

	first, err := Bootstrap(dir)
	require.NoError(t, err)
	_, err = ParseRSAPrivateKey(first.JWTPrivatePEM)
	assert.NoError(t, err)
	mfa, err := base64.StdEncoding.DecodeString(first.MFAKey)
	require.NoError(t, err)
	assert.Len(t, mfa, 32)

	second, err := Bootstrap(dir)
	require.NoError(t, err)
	assert.Equal(t, []string{filepath.Join(dir, jwtKeyFile), filepath.Join(dir, mfaKeyFile)}, first.Created)
	assert.Empty(t, second.Created)
	first.Created = nil
	assert.Equal(t, first, second)

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 2, "temporary files left")

	other, err := Bootstrap(t.TempDir())
	require.NoError(t, err)
	assert.NotEqual(t, first.JWTPrivatePEM, other.JWTPrivatePEM)
	assert.NotEqual(t, first.MFAKey, other.MFAKey)
}

func TestBootstrap_FileModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no file modes")
	}
	noConfiguredKeys(t)
	dir := filepath.Join(t.TempDir(), "data")
	_, err := Bootstrap(dir)
	require.NoError(t, err)
	mode := func(path string) os.FileMode {
		info, err := os.Stat(path)
		require.NoError(t, err)
		return info.Mode().Perm()
	}
	assert.Equal(t, os.FileMode(0o700), mode(dir))
	for _, name := range []string{jwtKeyFile, mfaKeyFile} {
		path := filepath.Join(dir, name)
		assert.Equal(t, os.FileMode(0o600), mode(path), name)

		require.NoError(t, os.Chmod(path, 0o644))
		_, err := Bootstrap(dir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), mode(path), "%s, after it was readable by others", name)
	}
}

func TestBootstrap_UnwritableDirectory(t *testing.T) {
	noConfiguredKeys(t)
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	for name, dir := range map[string]string{"is a file": file, "below a file": filepath.Join(file, "data"), "not set": ""} {
		_, err := Bootstrap(dir)
		assert.Error(t, err, name)
	}

	if runtime.GOOS != "windows" && os.Getuid() != 0 {
		dir := t.TempDir()
		require.NoError(t, os.Chmod(dir, 0o500))
		_, err := Bootstrap(dir)
		assert.Error(t, err, "read-only")
	}
}

func TestBootstrap_KeepsAnInvalidKey(t *testing.T) {
	noConfiguredKeys(t)
	for name, contents := range map[string]map[string]string{
		"empty":        {jwtKeyFile: "", mfaKeyFile: ""},
		"garbage":      {jwtKeyFile: "n0t-a-key", mfaKeyFile: "n0t-a-key"},
		"wrong length": {jwtKeyFile: rsaPEM(t, 1024), mfaKeyFile: base64.StdEncoding.EncodeToString(make([]byte, 16))},
	} {
		for file, content := range contents {
			t.Run(name+"/"+file, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, file)
				require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

				_, err := Bootstrap(dir)
				require.Error(t, err)
				assert.Contains(t, err.Error(), file)
				if content != "" {
					assert.NotContains(t, err.Error(), content)
				}
				after, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, content, string(after))
			})
		}
	}
}

func TestBootstrap_ConfiguredKeysWin(t *testing.T) {
	noConfiguredKeys(t)
	jwt, mfa := rsaPEM(t, 2048), base64.StdEncoding.EncodeToString(make([]byte, 32))
	dir := t.TempDir()
	_, err := Bootstrap(dir)
	require.NoError(t, err)

	t.Setenv("ARGUS_JWT_PRIVATE_KEY_PEM", jwt)
	keys, err := Bootstrap(dir)
	require.NoError(t, err)
	assert.Equal(t, jwt, keys.JWTPrivatePEM)

	t.Setenv("ARGUS_MFA_ENCRYPTION_KEY", mfa)
	keys, err = Bootstrap("") // needs no directory then
	require.NoError(t, err)
	assert.Equal(t, Keys{JWTPrivatePEM: jwt, MFAKey: mfa}, keys)

	t.Setenv("ARGUS_MFA_ENCRYPTION_KEY", "garbage")
	_, err = Bootstrap(dir)
	assert.Error(t, err, "an invalid configured key must not be replaced by a file")
}

// With the wrong master key the secrets are there but unreadable. New keys would
// lock out every user with MFA.
func TestBootstrap_UnreadableSecretsFile(t *testing.T) {
	noConfiguredKeys(t)
	defer SetStore(nil)
	path := filepath.Join(t.TempDir(), "argus.key")
	store, err := NewStore(path, make([]byte, 32))
	require.NoError(t, err)
	require.NoError(t, store.SaveSecrets(map[string]string{KeyMFAEncryption: "x"}))
	wrong := make([]byte, 32)
	wrong[0] = 1
	store, err = NewStore(path, wrong)
	require.NoError(t, err)
	SetStore(store)

	dir := t.TempDir()
	_, err = Bootstrap(dir)
	assert.Error(t, err)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestBootstrap_TwoAtOnce(t *testing.T) {
	noConfiguredKeys(t)
	for range 5 {
		dir := filepath.Join(t.TempDir(), "data")
		got := make([]Keys, 8)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range got {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				var err error
				got[i], err = Bootstrap(dir)
				assert.NoError(t, err)
			}()
		}
		close(start)
		wg.Wait()
		saved, err := Bootstrap(dir)
		require.NoError(t, err)
		created := 0
		for _, keys := range got {
			created += len(keys.Created)
			keys.Created = nil
			assert.Equal(t, saved, keys, "uses a key that was not saved")
		}
		assert.Equal(t, 2, created)
	}
}
