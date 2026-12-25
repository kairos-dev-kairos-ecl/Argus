package ingest

import (
	"errors"
	"fmt"
	"net/http"

	v1 "github.com/argusxdr/argus/gen/go/argus/v1"
	"github.com/argusxdr/argus/internal/auth"
)

// ErrAppMismatch means that a signal names another app than its API key is for.
var ErrAppMismatch = errors.New("a signal names another app")

// BindApp makes sure that a signal belongs to the app of the API key it came with.
// It fills in the app if the signal names none, and returns ErrAppMismatch if it
// names another, also if only letter case or spaces differ. The error is for the
// client: it has the app of the key and not the one in the signal.
func BindApp(sig *v1.ArgusSignal, keyApp string) error {
	if sig == nil || keyApp == "" {
		return errors.New("no signal, or an API key without an app")
	}
	if sig.Source == nil {
		sig.Source = &v1.Source{}
	}
	if sig.Source.AppId == "" {
		sig.Source.AppId = keyApp
	}
	if sig.Source.AppId != keyApp {
		return fmt.Errorf("%w: this API key belongs to app %q", ErrAppMismatch, keyApp)
	}
	return nil
}

// keyApp returns the app of the API key that a request to send signals came with.
// It answers the request itself if it reports false: without a key there is no app
// that the signals could belong to.
func keyApp(w http.ResponseWriter, r *http.Request) (string, bool) {
	key, ok := auth.APIKeyFromContext(r.Context())
	if !ok || key.AppID == "" {
		jsonError(w, "missing api key", http.StatusUnauthorized)
		return "", false
	}
	return key.AppID, true
}
