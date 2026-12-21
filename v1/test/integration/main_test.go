package integration

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestMain points KUBECONFIG at an empty file of its own before any test runs.
// Kind writes a created cluster into whatever KUBECONFIG names, and on delete
// it removes that cluster and clears current-context. Without this, running
// these tests changes the developer's real kubeconfig.
func TestMain(m *testing.M) {
	os.Exit(runIsolated(m))
}

func runIsolated(m *testing.M) int {
	dir, err := os.MkdirTemp("", "foundry-integration-kubeconfig-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create a temporary kubeconfig directory: %v\n", err)
		return 1
	}
	defer os.RemoveAll(dir)
	if err := os.Setenv("KUBECONFIG", filepath.Join(dir, "config")); err != nil {
		fmt.Fprintf(os.Stderr, "set KUBECONFIG: %v\n", err)
		return 1
	}
	return m.Run()
}
