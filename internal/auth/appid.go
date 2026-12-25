package auth

import "regexp"

var appIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}$`)

// ValidAppID reports whether a new app may have this ID, which is what signals
// carry. Apps from before this rule can have others.
func ValidAppID(id string) bool { return appIDPattern.MatchString(id) }
