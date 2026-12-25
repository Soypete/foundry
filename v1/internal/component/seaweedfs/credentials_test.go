package seaweedfs

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeStore struct {
	data     map[string]interface{}
	readErr  error
	writeErr error
	writes   int
}

func (f *fakeStore) ReadSecretV2(ctx context.Context, mount, path string) (map[string]interface{}, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	if mount != SecretMount || path != SecretPath {
		return nil, errors.New("unexpected path")
	}
	return f.data, nil
}

func (f *fakeStore) WriteSecretV2(ctx context.Context, mount, path string, data map[string]interface{}) error {
	if f.writeErr != nil {
		return f.writeErr
	}
	f.writes++
	f.data = data
	return nil
}

func TestResolveCredentials_LiteralIsStored(t *testing.T) {
	store := &fakeStore{}
	k, s, stored, err := ResolveCredentials(context.Background(), store, "ak", "sk")
	require.NoError(t, err)
	assert.Equal(t, "ak", k)
	assert.Equal(t, "sk", s)
	assert.True(t, stored)
	assert.Equal(t, map[string]interface{}{AccessKeyField: "ak", SecretKeyField: "sk"}, store.data)
}

func TestResolveCredentials_RefsReadFromStore(t *testing.T) {
	store := &fakeStore{data: map[string]interface{}{AccessKeyField: "ak", SecretKeyField: "sk"}}
	k, s, stored, err := ResolveCredentials(context.Background(), store, AccessKeyRef, SecretKeyRef)
	require.NoError(t, err)
	assert.Equal(t, "ak", k)
	assert.Equal(t, "sk", s)
	assert.False(t, stored)
	assert.Zero(t, store.writes, "a reference must never be written to OpenBAO")
}

func TestResolveCredentials_EmptyReadsFromStore(t *testing.T) {
	store := &fakeStore{data: map[string]interface{}{AccessKeyField: "ak", SecretKeyField: "sk"}}
	k, _, stored, err := ResolveCredentials(context.Background(), store, "", "")
	require.NoError(t, err)
	assert.Equal(t, "ak", k)
	assert.False(t, stored)
}

func TestResolveCredentials_Missing(t *testing.T) {
	for name, store := range map[string]*fakeStore{
		"read error": {readErr: errors.New("sealed")},
		"no secret":  {},
		"empty keys": {data: map[string]interface{}{AccessKeyField: "", SecretKeyField: "sk"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, _, err := ResolveCredentials(context.Background(), store, AccessKeyRef, SecretKeyRef)
			assert.ErrorContains(t, err, "SeaweedFS S3 keys are missing")
		})
	}
}

func TestResolveCredentials_WriteError(t *testing.T) {
	_, _, _, err := ResolveCredentials(context.Background(), &fakeStore{writeErr: errors.New("denied")}, "ak", "sk")
	assert.ErrorContains(t, err, "failed to store SeaweedFS keys")
}

func TestResolveCredentials_NilStore(t *testing.T) {
	_, _, _, err := ResolveCredentials(context.Background(), nil, "ak", "sk")
	assert.Error(t, err)
}

func TestIsSecretRef(t *testing.T) {
	assert.True(t, IsSecretRef(AccessKeyRef))
	assert.False(t, IsSecretRef("plain"))
	assert.False(t, IsSecretRef(""))
}
