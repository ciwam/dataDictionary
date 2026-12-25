package config

import (
	"os"
	"testing"
)

func TestExpandEnvEmptyDefault(t *testing.T) {
	os.Unsetenv("TEST_MISSING_EMPTY")
	got, err := ExpandEnv("value: \"${TEST_MISSING_EMPTY:-}\"")
	if err != nil {
		t.Fatalf("explicit empty default should be legal: %v", err)
	}
	if got != "value: \"\"" {
		t.Errorf("got %q", got)
	}
}

func TestExpandEnvEmptyDefaultUnquoted(t *testing.T) {
	os.Unsetenv("TEST_MISSING_EMPTY2")
	if _, err := ExpandEnv("value: ${TEST_MISSING_EMPTY2:-}"); err != nil {
		t.Fatalf("empty default should not error: %v", err)
	}
}
