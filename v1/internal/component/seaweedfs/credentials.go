package seaweedfs

import (
	"context"
	"fmt"
	"strings"
)

const (
	// SecretMount is the OpenBAO KV v2 mount holding Foundry's secrets.
	SecretMount = "foundry-core"

	// SecretPath is the OpenBAO path holding the SeaweedFS S3 admin keys.
	SecretPath = "seaweedfs"

	// AccessKeyField and SecretKeyField are the keys within that secret.
	AccessKeyField = "access_key"
	SecretKeyField = "secret_key"

	// AccessKeyRef and SecretKeyRef are the stack.yaml references that replace
	// the plaintext keys once they are stored in OpenBAO.
	AccessKeyRef = "${secret:" + SecretPath + ":" + AccessKeyField + "}"
	SecretKeyRef = "${secret:" + SecretPath + ":" + SecretKeyField + "}"
)

// SecretStore reads and writes Foundry's secrets. *openbao.Client satisfies it.
type SecretStore interface {
	ReadSecretV2(ctx context.Context, mount, path string) (map[string]interface{}, error)
	WriteSecretV2(ctx context.Context, mount, path string, data map[string]interface{}) error
}

// IsSecretRef reports whether a config value is a ${secret:...} reference
// rather than a literal key.
func IsSecretRef(value string) bool {
	return strings.HasPrefix(value, "${secret:") && strings.HasSuffix(value, "}")
}

// ErrCredentialsMissing reports that no SeaweedFS keys are available.
func ErrCredentialsMissing() error {
	return fmt.Errorf("SeaweedFS S3 keys are missing: set components.seaweedfs.access_key and secret_key "+
		"in stack.yaml, or store them in OpenBAO at %s/%s", SecretMount, SecretPath)
}

// ResolveCredentials returns the SeaweedFS S3 admin keys, preferring literal
// values in the component config and falling back to OpenBAO.
//
// Literal keys are written to OpenBAO so it holds the authoritative copy, and
// storedNew is true; the caller then replaces them in stack.yaml with
// AccessKeyRef and SecretKeyRef. ${secret:...} references and empty values are
// read from OpenBAO.
func ResolveCredentials(ctx context.Context, store SecretStore, configKey, configSecret string) (accessKey, secretKey string, storedNew bool, err error) {
	if store == nil {
		return "", "", false, fmt.Errorf("secret store cannot be nil")
	}

	if configKey != "" && configSecret != "" && !IsSecretRef(configKey) && !IsSecretRef(configSecret) {
		data := map[string]interface{}{AccessKeyField: configKey, SecretKeyField: configSecret}
		if err := store.WriteSecretV2(ctx, SecretMount, SecretPath, data); err != nil {
			return "", "", false, fmt.Errorf("failed to store SeaweedFS keys in OpenBAO: %w", err)
		}
		return configKey, configSecret, true, nil
	}

	existing, readErr := store.ReadSecretV2(ctx, SecretMount, SecretPath)
	if readErr != nil || existing == nil {
		return "", "", false, ErrCredentialsMissing()
	}
	key, _ := existing[AccessKeyField].(string)
	secret, _ := existing[SecretKeyField].(string)
	if key == "" || secret == "" {
		return "", "", false, ErrCredentialsMissing()
	}
	return key, secret, false, nil
}
