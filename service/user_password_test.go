package service

import "testing"

func TestPasswordStrengthWarning(t *testing.T) {
	for _, tc := range []struct {
		password string
		weak     bool
	}{
		{"admin", true},
		{"short1A", true},
		{"alllowercase1", true},
		{"ALLUPPERCASE1", true},
		{"NoDigitsHere", true},
		{"Strong1Password", false},
		{" Spaced 1Pass ", false},
	} {
		if got := PasswordStrengthWarning(tc.password) != ""; got != tc.weak {
			t.Errorf("%q: weak=%v, want %v", tc.password, got, tc.weak)
		}
	}
}
