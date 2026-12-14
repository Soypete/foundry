package tailscale

import (
	"testing"
)

func TestConfig_Validate(t *testing.T) {
	tests := []struct {
		name    string
		config  *Config
		wantErr bool
		errMsg  string
	}{
		{
			name:    "nil config",
			config:  nil,
			wantErr: true,
			errMsg:  "config cannot be nil",
		},
		{
			name: "missing oauth_client_id",
			config: &Config{
				OAuthClientSecret: stringPtr("secret-456"),
			},
			wantErr: true,
			errMsg:  "oauth_client_id is required",
		},
		{
			name: "empty oauth_client_id",
			config: &Config{
				OAuthClientID:     stringPtr(""),
				OAuthClientSecret: stringPtr("secret-456"),
			},
			wantErr: true,
			errMsg:  "oauth_client_id is required",
		},
		{
			name: "missing oauth_client_secret",
			config: &Config{
				OAuthClientID: stringPtr("client-123"),
			},
			wantErr: true,
			errMsg:  "oauth_client_secret is required",
		},
		{
			name: "empty oauth_client_secret",
			config: &Config{
				OAuthClientID:     stringPtr("client-123"),
				OAuthClientSecret: stringPtr(""),
			},
			wantErr: true,
			errMsg:  "oauth_client_secret is required",
		},
		{
			name: "valid minimal config",
			config: &Config{
				OAuthClientID:     stringPtr("client-123"),
				OAuthClientSecret: stringPtr("secret-456"),
			},
			wantErr: false,
		},
		{
			name: "valid full config",
			config: &Config{
				OAuthClientID:     stringPtr("client-123"),
				OAuthClientSecret: stringPtr("secret-456"),
				OperatorImage:     stringPtr("tailscale/operator:v1.2.3"),
				AdvertiseRoutes:   []string{"10.0.0.0/8"},
				Tags:              []string{"tag:k8s-foundry", "tag:production"},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.config.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err != nil && tt.errMsg != "" && err.Error() != tt.errMsg {
				t.Errorf("Validate() error message = %q, want %q", err.Error(), tt.errMsg)
			}
		})
	}
}

// Helper function to create string pointers
func stringPtr(s string) *string {
	return &s
}
