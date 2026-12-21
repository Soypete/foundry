package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestKubeconfigIsIsolated(t *testing.T) {
	path := os.Getenv("KUBECONFIG")
	assert.True(t, strings.HasPrefix(path, os.TempDir()) || strings.HasPrefix(filepath.Clean(path), filepath.Clean(os.TempDir())),
		"KUBECONFIG should be a temporary file, got %q", path)
	home, err := os.UserHomeDir()
	if err == nil {
		assert.NotEqual(t, filepath.Join(home, ".kube", "config"), path)
	}
}
