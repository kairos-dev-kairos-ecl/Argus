package auth

import (
	"bufio"
	"context"
	"crypto/sha1" // the breach service is indexed by it; nothing is stored
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"
)

const (
	minPasswordChars = 15
	maxPasswordBytes = 72 // bcrypt takes no more

	// DefaultBreachCheckURL is the range API of Have I Been Pwned.
	DefaultBreachCheckURL = "https://api.pwnedpasswords.com/range/"
	breachCheckTimeout    = 3 * time.Second
	// An answer has about 40 KB
	maxBreachAnswer = 1 << 20
)

// InputError refuses a request for what is in it. Unlike other errors, its text
// is meant for the client.
type InputError struct{ Reason string }

func (e *InputError) Error() string { return e.Reason }

// BreachChecker knows passwords that were stolen elsewhere.
type BreachChecker interface {
	// Breached reports whether the password is known. If that cannot be found
	// out, it logs a warning and returns false: a service that is down must not
	// keep people from changing their password.
	Breached(ctx context.Context, password string) bool
}

// ValidatePassword decides whether a password may be set. If not, the error is an
// InputError. Passwords set under older rules go on working.
func ValidatePassword(ctx context.Context, password string, breached BreachChecker) error {
	if breached == nil {
		return errors.New("no breach checker for a new password")
	}
	if utf8.RuneCountInString(password) < minPasswordChars {
		return &InputError{fmt.Sprintf("password must have at least %d characters", minPasswordChars)}
	}
	if len(password) > maxPasswordBytes {
		return &InputError{fmt.Sprintf("password is too long: it can take %d bytes, which is %d plain letters "+
			"but fewer accented letters or emoji", maxPasswordBytes, maxPasswordBytes)}
	}
	if breached.Breached(ctx, password) {
		return &InputError{"password is known from a data breach elsewhere, choose another"}
	}
	return nil
}

// PwnedPasswords is a BreachChecker that asks a service with the range API of
// Have I Been Pwned. The service gets the first 5 characters of the SHA-1 hash,
// which hundreds of passwords share, and nothing else about anybody.
type PwnedPasswords struct {
	url    string
	client *http.Client
	log    *zap.Logger
}

// NewPwnedPasswords returns a checker that asks rangeURL, such as
// DefaultBreachCheckURL. Without TLS the URL must lead to this machine.
func NewPwnedPasswords(rangeURL string, log *zap.Logger) (*PwnedPasswords, error) {
	u, err := url.Parse(rangeURL)
	if err != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "https" && (u.Scheme != "http" || !isLoopback(u.Hostname()))) {
		return nil, errors.New("the breach check URL must be an https:// URL, such as " + DefaultBreachCheckURL)
	}
	return &PwnedPasswords{
		url: strings.TrimSuffix(rangeURL, "/") + "/",
		client: &http.Client{
			Timeout: breachCheckTimeout,
			// The service has no reason to send us anywhere else
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		log: log,
	}, nil
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// Breached implements BreachChecker.
func (p *PwnedPasswords) Breached(ctx context.Context, password string) bool {
	breached, err := p.ask(ctx, password)
	if err != nil {
		p.log.Warn("a new password was not checked against known breaches", zap.Error(err))
	}
	return breached
}

func (p *PwnedPasswords) ask(ctx context.Context, password string) (bool, error) {
	sum := sha1.Sum([]byte(password))
	hash := strings.ToUpper(hex.EncodeToString(sum[:]))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url+hash[:5], nil)
	if err != nil {
		return false, errors.New("cannot build the request")
	}
	req.Header.Set("User-Agent", "password-breach-check")
	// Without it the size of the answer tells an observer which one it is
	req.Header.Set("Add-Padding", "true")
	resp, err := p.client.Do(req)
	if err != nil {
		// The error quotes the URL, and so a part of the hash
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("the breach service answered %d", resp.StatusCode)
	}

	// Lines are "rest of the hash:count". Padding has the count 0.
	lines := bufio.NewScanner(io.LimitReader(resp.Body, maxBreachAnswer))
	valid := false
	for lines.Scan() {
		rest, count, ok := strings.Cut(strings.TrimSpace(lines.Text()), ":")
		valid = valid || (ok && len(rest) == len(hash)-5)
		if ok && strings.EqualFold(rest, hash[5:]) {
			return strings.TrimLeft(count, "0") != "", nil
		}
	}
	if err := lines.Err(); err != nil {
		return false, err
	}
	if !valid { // such as the login page of a network
		return false, errors.New("the breach service sent something else than hashes")
	}
	return false, nil
}
