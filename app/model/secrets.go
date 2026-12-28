package model

import "strings"

// EnvQuoted reports whether the hub writes a value in single quotes
// (config.EnvQuoted, which the app's module cannot import; their test tables
// must stay the same).
func EnvQuoted(v string) bool {
	return !strings.Contains(v, "'") && strings.ContainsFunc(v, func(r rune) bool {
		return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-./:@%+=,", r)
	})
}
