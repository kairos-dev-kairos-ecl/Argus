package secrets

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Files in the data directory, for keys that are not configured
const (
	jwtKeyFile = "jwt_private_key.pem"
	mfaKeyFile = "mfa_encryption.key"
)

// minRSABits is the least that RS256 allows (RFC 7518, section 3.3).
const minRSABits = 2048

// Keys are the secrets that the server cannot run without. Both are valid.
type Keys struct {
	JWTPrivatePEM string // RSA, for ParseRSAPrivateKey
	MFAKey        string // 32 bytes in base64

	// Created has the paths of the files that this call created. Where there
	// should have been keys, it means that they were lost.
	Created []string
}

// Bootstrap returns the server's keys. A configured key, from the secrets store
// or the environment, wins. Otherwise the key is read from dataDir, where it is
// created if there is none. A key that is there but not valid is an error: it is
// never replaced, since MFA secrets cannot be read without the right one.
func Bootstrap(dataDir string) (Keys, error) {
	// GetSecret would skip a store it cannot read
	if s := storePtr.Load(); s != nil {
		if _, err := s.LoadSecrets(); err != nil {
			return Keys{}, fmt.Errorf("secrets store: %w", err)
		}
	}
	var keys Keys
	var err error
	if keys.JWTPrivatePEM, err = loadOrCreate(KeyJWTPrivateKey, dataDir, jwtKeyFile, validateRSA, generateRSA, &keys.Created); err != nil {
		return Keys{}, fmt.Errorf("token signing key: %w", err)
	}
	if keys.MFAKey, err = loadOrCreate(KeyMFAEncryption, dataDir, mfaKeyFile, validateMFAKey, GenerateMasterKey, &keys.Created); err != nil {
		return Keys{}, fmt.Errorf("MFA encryption key: %w", err)
	}
	return keys, nil
}

func loadOrCreate(name, dataDir, file string, validate func(string) error, generate func() (string, error), created *[]string) (string, error) {
	if value, ok := GetSecret(name); ok {
		if err := validate(value); err != nil {
			return "", fmt.Errorf("the configured value is not valid: %w", err)
		}
		return value, nil
	}
	if dataDir == "" {
		return "", errors.New("not configured, and there is no data directory to keep one in")
	}

	path := filepath.Join(dataDir, file)
	value, err := readKey(path, validate)
	if !errors.Is(err, fs.ErrNotExist) {
		return value, err
	}
	if value, err = generate(); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return "", err
	}
	err = createFile(path, value)
	if err == nil {
		*created = append(*created, path)
	} else if !errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("save %s: %w", path, err)
	}
	// Another process may have been first, and then its key counts
	return readKey(path, validate)
}

// readKey returns the key in a file, and an error that matches fs.ErrNotExist if
// there is no such file.
func readKey(path string, validate func(string) error) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	// Windows has no modes and reports others. There the directory's ACL counts.
	if os.PathSeparator == '/' && info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(path, 0o600); err != nil {
			return "", fmt.Errorf("other users can read %s: %w", path, err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	value := strings.TrimSpace(string(data))
	if err := validate(value); err != nil {
		return "", fmt.Errorf("%s is not valid, restore it from a backup: %w", path, err)
	}
	return value, nil
}

// createFile writes a file that appears complete or not at all. If path exists,
// it is left alone and the error matches fs.ErrExist.
func createFile(path, content string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".new-key-*") // mode 0600
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.WriteString(content)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	// Not os.Rename: that would replace the key of a process that was faster
	if err := os.Link(tmp.Name(), path); err != nil {
		return err
	}
	// Make the new name last through a power cut. Windows cannot sync directories.
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

func generateRSA() (string, error) {
	key, err := rsa.GenerateKey(rand.Reader, minRSABits)
	if err != nil {
		return "", err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))), nil
}

func validateRSA(value string) error {
	_, err := ParseRSAPrivateKey(value)
	return err
}

// ParseRSAPrivateKey reads a PEM block with a PKCS #8 or PKCS #1 key of at least
// 2048 bits.
func ParseRSAPrivateKey(pemText string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, errors.New("not a PEM block")
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("not a PKCS #8 or PKCS #1 private key")
		}
		var ok bool
		if key, ok = parsed.(*rsa.PrivateKey); !ok {
			return nil, errors.New("not an RSA key")
		}
	}
	if key.N.BitLen() < minRSABits {
		return nil, fmt.Errorf("RSA key has %d bits, needs %d", key.N.BitLen(), minRSABits)
	}
	return key, nil
}

func validateMFAKey(value string) error {
	raw, err := base64.StdEncoding.DecodeString(value)
	if err != nil || len(raw) != 32 {
		return errors.New("must be 32 bytes in base64")
	}
	return nil
}
