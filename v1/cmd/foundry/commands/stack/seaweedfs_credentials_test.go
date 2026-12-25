package stack

import (
	"context"
	"errors"
	"testing"

	"github.com/catalystcommunity/foundry/v1/internal/component/seaweedfs"
	"github.com/catalystcommunity/foundry/v1/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests in this package must never reach a real OpenBAO through ~/.foundry.
func init() {
	newStackSeaweedFSSecretStore = func(*config.Config) (seaweedfs.SecretStore, error) {
		return nil, errors.New("OpenBAO disabled in tests")
	}
}

type fakeStackStore struct {
	data   map[string]interface{}
	writes int
}

func (f *fakeStackStore) ReadSecretV2(ctx context.Context, mount, path string) (map[string]interface{}, error) {
	if f.data == nil {
		return nil, errors.New("not found")
	}
	return f.data, nil
}

func (f *fakeStackStore) WriteSecretV2(ctx context.Context, mount, path string, data map[string]interface{}) error {
	f.writes++
	f.data = data
	return nil
}

func useStackStore(t *testing.T, store seaweedfs.SecretStore) {
	t.Helper()
	orig := newStackSeaweedFSSecretStore
	newStackSeaweedFSSecretStore = func(*config.Config) (seaweedfs.SecretStore, error) { return store, nil }
	t.Cleanup(func() { newStackSeaweedFSSecretStore = orig })
}

func stackWithSeaweedFSKeys(key, secret string) *config.Config {
	return &config.Config{
		Cluster: config.ClusterConfig{PrimaryDomain: "example.local"},
		Components: config.ComponentMap{
			"seaweedfs": config.ComponentConfig{Config: map[string]any{"access_key": key, "secret_key": secret}},
		},
	}
}

// At setup, generated keys go to OpenBAO and stack.yaml keeps references,
// while the component itself still receives the real keys.
func TestBuildSeaweedFSConfig_StoresGeneratedKeysInOpenBAO(t *testing.T) {
	store := &fakeStackStore{}
	useStackStore(t, store)
	cfg := &config.Config{Cluster: config.ClusterConfig{PrimaryDomain: "example.local"}, Components: config.ComponentMap{}}

	componentConfig := buildSeaweedFSConfig(cfg)

	require.Equal(t, 1, store.writes)
	key := componentConfig["access_key"].(string)
	assert.NotEmpty(t, key)
	assert.False(t, seaweedfs.IsSecretRef(key), "the component needs the real key")
	assert.Equal(t, key, store.data["access_key"])
	assert.Equal(t, seaweedfs.AccessKeyRef, cfg.Components["seaweedfs"].Config["access_key"])
	assert.Equal(t, seaweedfs.SecretKeyRef, cfg.Components["seaweedfs"].Config["secret_key"])
}

// Without OpenBAO, setup keeps the old behaviour: literal keys in stack.yaml.
func TestBuildSeaweedFSConfig_KeepsLiteralKeysWithoutOpenBAO(t *testing.T) {
	cfg := stackWithSeaweedFSKeys("AK", "SK")

	componentConfig := buildSeaweedFSConfig(cfg)

	assert.Equal(t, "AK", componentConfig["access_key"])
	assert.Equal(t, "AK", cfg.Components["seaweedfs"].Config["access_key"])
}

// References are resolved for SeaweedFS and for Loki/Velero, and never rewritten.
func TestStackSeaweedFSCredentials_ResolveReferences(t *testing.T) {
	store := &fakeStackStore{data: map[string]interface{}{"access_key": "AK", "secret_key": "SK"}}
	useStackStore(t, store)
	cfg := stackWithSeaweedFSKeys(seaweedfs.AccessKeyRef, seaweedfs.SecretKeyRef)

	key, secret := getSeaweedFSCredentials(cfg)
	assert.Equal(t, "AK", key)
	assert.Equal(t, "SK", secret)

	componentConfig := buildSeaweedFSConfig(cfg)
	assert.Equal(t, "AK", componentConfig["access_key"])
	assert.Equal(t, seaweedfs.AccessKeyRef, cfg.Components["seaweedfs"].Config["access_key"])
	assert.Zero(t, store.writes)
}

// References that cannot be resolved give empty keys, never the reference text.
func TestStackSeaweedFSCredentials_UnresolvableReference(t *testing.T) {
	key, secret := getSeaweedFSCredentials(stackWithSeaweedFSKeys(seaweedfs.AccessKeyRef, seaweedfs.SecretKeyRef))
	assert.Empty(t, key)
	assert.Empty(t, secret)
}

// Unreadable references never trigger new keys at setup.
func TestGetOrCreateSeaweedFSCredentials_NoNewKeysForUnreadableReference(t *testing.T) {
	key, secret := getOrCreateSeaweedFSCredentials(stackWithSeaweedFSKeys(seaweedfs.AccessKeyRef, seaweedfs.SecretKeyRef))
	assert.Empty(t, key)
	assert.Empty(t, secret)
}
