package apivip

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const defaultBaseURL = "https://api.tailscale.com/api/v2"

// maxResponseBytes bounds how much of an API response is read.
const maxResponseBytes = 16 << 20

// errNotFound reports an HTTP 404 from the Tailscale API.
var errNotFound = errors.New("not found")

// service is a Tailscale Service definition as the API represents it.
type service struct {
	Name    string   `json:"name"`
	Addrs   []string `json:"addrs,omitempty"`
	Comment string   `json:"comment,omitempty"`
	Ports   []string `json:"ports"`
}

// device is the part of a tailnet device Foundry needs to approve it.
type device struct {
	NodeID    string   `json:"nodeId"`
	Addresses []string `json:"addresses"`
}

// Client calls the Tailscale control-plane API with OAuth client credentials.
// Errors it returns never contain the credentials or the access token.
type Client struct {
	// BaseURL is the API root, without a trailing slash.
	BaseURL      string
	httpClient   *http.Client
	clientID     string
	clientSecret string
	token        string
	tokenExpiry  time.Time
}

// NewClient returns a client for the tailnet that owns the OAuth credentials.
func NewClient(clientID, clientSecret string) *Client {
	return &Client{
		BaseURL:      defaultBaseURL,
		httpClient:   &http.Client{Timeout: 30 * time.Second},
		clientID:     clientID,
		clientSecret: clientSecret,
	}
}

// getService returns the named Service, or errNotFound.
func (c *Client) getService(ctx context.Context, name string) (*service, error) {
	var found service
	if err := c.call(ctx, http.MethodGet, servicePath(name), nil, &found); err != nil {
		return nil, err
	}
	return &found, nil
}

// createService defines a Service and lets Tailscale allocate its addresses.
func (c *Client) createService(ctx context.Context, definition service) (*service, error) {
	var created service
	if err := c.call(ctx, http.MethodPut, servicePath(definition.Name), definition, &created); err != nil {
		return nil, err
	}
	return &created, nil
}

// listDevices returns every device in the tailnet.
func (c *Client) listDevices(ctx context.Context) ([]device, error) {
	var response struct {
		Devices []device `json:"devices"`
	}
	if err := c.call(ctx, http.MethodGet, "/tailnet/-/devices", nil, &response); err != nil {
		return nil, err
	}
	return response.Devices, nil
}

// approval is both the approval request and its response.
type approval struct {
	Approved bool `json:"approved"`
}

// isApproved reports whether the device may host the Service.
func (c *Client) isApproved(ctx context.Context, serviceName, deviceID string) (bool, error) {
	var current approval
	if err := c.call(ctx, http.MethodGet, approvalPath(serviceName, deviceID), nil, &current); err != nil {
		return false, err
	}
	return current.Approved, nil
}

// approve lets the device host the Service.
func (c *Client) approve(ctx context.Context, serviceName, deviceID string) error {
	return c.call(ctx, http.MethodPost, approvalPath(serviceName, deviceID), approval{Approved: true}, nil)
}

func servicePath(name string) string {
	return "/tailnet/-/services/" + url.PathEscape(name)
}

func approvalPath(serviceName, deviceID string) string {
	return servicePath(serviceName) + "/device/" + url.PathEscape(deviceID) + "/approved"
}

func (c *Client) call(ctx context.Context, method, path string, body, result any) error {
	if err := c.authenticate(ctx); err != nil {
		return err
	}
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode Tailscale API request: %w", err)
		}
		payload = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, payload)
	if err != nil {
		return fmt.Errorf("build Tailscale API request: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	status, data, err := c.send(request)
	if err != nil {
		return err
	}
	if status < 200 || status > 299 {
		return c.statusError(method, path, status, data)
	}
	if result == nil {
		return nil
	}
	if err := json.Unmarshal(data, result); err != nil {
		return fmt.Errorf("Tailscale API %s %s returned an invalid response", method, path)
	}
	return nil
}

// authenticate exchanges the OAuth credentials for an access token when there
// is none, or the current one is about to expire.
func (c *Client) authenticate(ctx context.Context) error {
	if c.token != "" && time.Now().Before(c.tokenExpiry) {
		return nil
	}
	form := url.Values{"client_id": {c.clientID}, "client_secret": {c.clientSecret}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("build Tailscale token request: %w", err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	status, data, err := c.send(request)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		// The body is left out on purpose: it answers a request that carried
		// the client secret.
		return fmt.Errorf("Tailscale rejected the OAuth client credentials (HTTP %d); check the Tailscale component's oauth_client_id and oauth_client_secret", status)
	}
	var response struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(data, &response); err != nil || response.AccessToken == "" {
		return errors.New("Tailscale returned no access token for the OAuth client")
	}
	c.token = response.AccessToken
	// Renew a minute early so a token does not expire between the check and
	// the request.
	c.tokenExpiry = time.Now().Add(time.Duration(response.ExpiresIn)*time.Second - time.Minute)
	return nil
}

func (c *Client) send(request *http.Request) (int, []byte, error) {
	response, err := c.httpClient.Do(request)
	if err != nil {
		return 0, nil, fmt.Errorf("Tailscale API request failed: %w", err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes))
	if err != nil {
		return 0, nil, fmt.Errorf("read Tailscale API response: %w", err)
	}
	return response.StatusCode, data, nil
}

// statusError explains a failed call without repeating any credential.
func (c *Client) statusError(method, path string, status int, data []byte) error {
	var response struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(data, &response)
	message := response.Message
	for _, secret := range []string{c.clientSecret, c.token, c.clientID} {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[redacted]")
		}
	}
	if message != "" {
		message = ": " + message
	}
	switch status {
	case http.StatusNotFound:
		return fmt.Errorf("Tailscale API %s %s: %w%s", method, path, errNotFound, message)
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("Tailscale API %s %s was refused (HTTP %d)%s; give the OAuth client write access to the %s scopes in the Tailscale admin console under Settings > Trust credentials", method, path, status, message, RequiredScopes)
	case http.StatusBadRequest:
		// The Services API also answers 400 when a scope is missing.
		return fmt.Errorf("Tailscale API %s %s failed (HTTP %d)%s; if the request looks right, check that the OAuth client has write access to the %s scopes", method, path, status, message, RequiredScopes)
	default:
		return fmt.Errorf("Tailscale API %s %s failed (HTTP %d)%s", method, path, status, message)
	}
}
