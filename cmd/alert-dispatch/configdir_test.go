package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestApplyConfigDir(t *testing.T) {
	dir := t.TempDir()
	rules := filepath.Join(dir, configRules)
	if err := os.WriteFile(rules, []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{configEnvKey, configRulesKey, configAggsKey} {
		t.Setenv(key, "")
	}

	// Unset: nothing is filled in.
	t.Setenv(configDirKey, "")
	applyConfigDir(false, configRulesKey, configAggsKey)
	if got := os.Getenv(configRulesKey); got != "" {
		t.Fatalf("ALERT_RULES = %q without ALERT_CONFIG_DIR", got)
	}

	// Set: a file that is there is used, one that is not leaves its variable unset.
	t.Setenv(configDirKey, dir)
	applyConfigDir(false, configRulesKey, configAggsKey)
	if got := os.Getenv(configRulesKey); got != rules {
		t.Fatalf("ALERT_RULES = %q, want %q", got, rules)
	}
	if got := os.Getenv(configAggsKey); got != "" {
		t.Fatalf("ALERT_AGGREGATES = %q for a missing aggregates.json", got)
	}
	if got := os.Getenv(configEnvKey); got != "" {
		t.Fatalf("ALERT_ENV_FILE = %q, was not asked for", got)
	}

	// --web asks for the path of a file it may still have to create.
	applyConfigDir(true, configAggsKey)
	if got := os.Getenv(configAggsKey); got != filepath.Join(dir, configAggs) {
		t.Fatalf("ALERT_AGGREGATES = %q for --web", got)
	}

	// A variable that is already set wins.
	t.Setenv(configRulesKey, "/elsewhere/rules.json")
	applyConfigDir(false, configRulesKey)
	if got := os.Getenv(configRulesKey); got != "/elsewhere/rules.json" {
		t.Fatalf("ALERT_RULES = %q, the explicit path lost", got)
	}
}
