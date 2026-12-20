package main

import "testing"

func TestShellNeedsHint(t *testing.T) {
	tests := []struct {
		name       string
		errorLevel int
		stderr     string
		want       bool
	}{
		{name: "dll initialization failed", errorLevel: -1073741502, want: true},
		{name: "access denied status", errorLevel: -1073741790, want: true},
		{name: "access denied text", errorLevel: 1, stderr: "Access is denied.", want: true},
		{name: "access denied code text", errorLevel: 1, stderr: "exit 0xC0000022", want: true},
		{name: "unrelated failure", errorLevel: 1, stderr: "file not found", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shellNeedsHint(tt.errorLevel, tt.stderr); got != tt.want {
				t.Fatalf("shellNeedsHint(%d, %q) = %v, want %v", tt.errorLevel, tt.stderr, got, tt.want)
			}
		})
	}
}
