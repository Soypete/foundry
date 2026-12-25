package component

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/catalystcommunity/foundry/v1/internal/component/seaweedfs"
	"github.com/catalystcommunity/foundry/v1/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeSeaweedFSStore struct {
	data     map[string]interface{}
	readErr  error
	writeErr error
	writes   int
}

func (f *fakeSeaweedFSStore) ReadSecretV2(ctx context.Context, mount, path string) (map[string]interface{}, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	return f.data, nil
}

func (f *fakeSeaweedFSStore) WriteSecretV2(ctx context.Context, mount, path string, data map[string]interface{}) error {
	if f.writeErr != nil {
		return f.writeErr
	}
	f.writes++
	f.data = data
	return nil
}

// useSeaweedFSStore points the resolver at store (or at err) for one test.
func useSeaweedFSStore(t *testing.T, store seaweedfs.SecretStore, err error) {
	t.Helper()
	orig := newSeaweedFSSecretStore
	newSeaweedFSSecretStore = func(*config.Config) (seaweedfs.SecretStore, error) { return store, err }
	t.Cleanup(func() { newSeaweedFSSecretStore = orig })
}

func seaweedfsStackConfig(key, secret string) *config.Config {
	return &config.Config{
		Components: config.ComponentMap{
			"seaweedfs": config.ComponentConfig{Config: map[string]any{"access_key": key, "secret_key": secret}},
		},
	}
}

// writeStackYAML saves cfg to a temporary stack.yaml and returns its path.
func writeStackYAML(t *testing.T, cfg *config.Config) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stack.yaml")
	require.NoError(t, config.Save(cfg, path))
	return path
}

// Literal keys are stored in OpenBAO and replaced with references in stack.yaml.
func TestResolveSeaweedFSCredentials_StoresLiteralKeys(t *testing.T) {
	store := &fakeSeaweedFSStore{}
	useSeaweedFSStore(t, store, nil)
	cfg := seaweedfsStackConfig("AKIA_TEST", "SECRET_TEST")
	path := writeStackYAML(t, cfg)

	key, secret, err := resolveSeaweedFSCredentials(context.Background(), path, cfg)
	require.NoError(t, err)
	assert.Equal(t, "AKIA_TEST", key)
	assert.Equal(t, "SECRET_TEST", secret)
	assert.Equal(t, 1, store.writes)

	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "SECRET_TEST", "plaintext key must leave stack.yaml")
	assert.Contains(t, string(raw), seaweedfs.SecretKeyRef)
}

// References are read from OpenBAO and never written back.
func TestResolveSeaweedFSCredentials_ReadsReferences(t *testing.T) {
	store := &fakeSeaweedFSStore{data: map[string]interface{}{"access_key": "AK", "secret_key": "SK"}}
	useSeaweedFSStore(t, store, nil)

	key, secret, err := resolveSeaweedFSCredentials(context.Background(), "", seaweedfsStackConfig(seaweedfs.AccessKeyRef, seaweedfs.SecretKeyRef))
	require.NoError(t, err)
	assert.Equal(t, "AK", key)
	assert.Equal(t, "SK", secret)
	assert.Zero(t, store.writes)
}

// Without OpenBAO, literal keys keep working as before.
func TestResolveSeaweedFSCredentials_LiteralWithoutOpenBAO(t *testing.T) {
	useSeaweedFSStore(t, nil, errors.New("no keys file"))

	key, secret, err := resolveSeaweedFSCredentials(context.Background(), "", seaweedfsStackConfig("AKIA_TEST", "SECRET_TEST"))
	require.NoError(t, err)
	assert.Equal(t, "AKIA_TEST", key)
	assert.Equal(t, "SECRET_TEST", secret)
}

// A sealed OpenBAO that refuses the write does not block an install with literal keys.
func TestResolveSeaweedFSCredentials_LiteralWhenWriteFails(t *testing.T) {
	useSeaweedFSStore(t, &fakeSeaweedFSStore{writeErr: errors.New("sealed")}, nil)

	key, _, err := resolveSeaweedFSCredentials(context.Background(), "", seaweedfsStackConfig("AKIA_TEST", "SECRET_TEST"))
	require.NoError(t, err)
	assert.Equal(t, "AKIA_TEST", key)
}

// References with OpenBAO unavailable are an error, not a silent empty key.
func TestResolveSeaweedFSCredentials_ReferencesWithoutOpenBAO(t *testing.T) {
	useSeaweedFSStore(t, nil, errors.New("no keys file"))

	_, _, err := resolveSeaweedFSCredentials(context.Background(), "", seaweedfsStackConfig(seaweedfs.AccessKeyRef, seaweedfs.SecretKeyRef))
	require.Error(t, err)
}

// TestGetSeaweedFSCredentials_FromStackConfig verifies the authoritative path:
// SeaweedFS S3 keys come from the seaweedfs component, with no Kubernetes client.
func TestGetSeaweedFSCredentials_FromStackConfig(t *testing.T) {
	useSeaweedFSStore(t, nil, errors.New("no openbao"))

	key, secret, err := getSeaweedFSCredentials(context.Background(), "", seaweedfsStackConfig("AKIA_TEST", "SECRET_TEST"), nil)
	require.NoError(t, err)
	assert.Equal(t, "AKIA_TEST", key)
	assert.Equal(t, "SECRET_TEST", secret)
}

// TestGetSeaweedFSCredentials_MissingErrors verifies the error path when neither
// the stack config, OpenBAO nor a k8s secret can supply credentials.
func TestGetSeaweedFSCredentials_MissingErrors(t *testing.T) {
	useSeaweedFSStore(t, &fakeSeaweedFSStore{}, nil)

	_, _, err := getSeaweedFSCredentials(context.Background(), "", &config.Config{Components: config.ComponentMap{}}, nil)
	require.Error(t, err)

	_, _, err = getSeaweedFSCredentials(context.Background(), "", seaweedfsStackConfig("", ""), nil)
	require.Error(t, err)

	useSeaweedFSStore(t, nil, errors.New("no openbao"))
	_, _, err = getSeaweedFSCredentials(context.Background(), "", nil, nil)
	require.Error(t, err)
}
