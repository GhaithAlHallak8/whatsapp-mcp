package main

import "testing"

func TestResolveLogLevel(t *testing.T) {
	cases := map[string]string{"": "INFO", "debug": "DEBUG", " Warn ": "WARN", "ERROR": "ERROR", "verbose": "INFO"}
	for raw, want := range cases {
		if got := resolveLogLevel(raw); got != want {
			t.Errorf("resolveLogLevel(%q) = %q, want %q", raw, got, want)
		}
	}
}
