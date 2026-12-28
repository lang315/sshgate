package model

import "testing"

// The same table is in internal/config/sanitize_test.go.
var envQuotedCases = []struct {
	value  string
	quoted bool
}{
	{"", false},
	{"abcXYZ019", false},
	{"_-./:@%+=,", false},
	{"sk/2+x=", false},
	{"has space", true},
	{"p$ss", true},
	{"a#b", true},
	{`a"b`, true},
	{`a\b`, true},
	{"a!b", true},
	{"é", true},
	{"a'b", false}, // refused, so never quoted
}

func TestEnvQuoted(t *testing.T) {
	for _, tc := range envQuotedCases {
		if got := EnvQuoted(tc.value); got != tc.quoted {
			t.Errorf("EnvQuoted(%q) = %v", tc.value, got)
		}
	}
}
