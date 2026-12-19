package apivip

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/foundry/v1/internal/ssh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testClientID     = "example-client-id"
	testClientSecret = "example-client-secret"
	testToken        = "example-access-token"
	testVIP          = "100.64.0.50"
	offeredConfig    = `{"version":"0.0.1","services":{"svc:k8s-api":{"endpoints":{"tcp:6443":"tcp://127.0.0.1:6443"}}}}`
	otherConfig      = `{"version":"0.0.1","services":{"svc:web":{"endpoints":{"tcp:443":"http://127.0.0.1:8080"}}}}`
)

// fakeAPI is an in-memory Tailscale API. Every change to it is appended to the
// event log it shares with the fake nodes.
type fakeAPI struct {
	t        *testing.T
	events   *[]string
	service  *service
	approved map[string]bool
	// notFoundApprovals is how many approval reads fail before a host is known.
	notFoundApprovals int
	// failPath makes requests to matching paths fail with failStatus.
	failPath   string
	failStatus int
	failBody   string
	devices    []device
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.failPath != "" && strings.Contains(r.URL.Path, f.failPath) {
		w.WriteHeader(f.failStatus)
		io.WriteString(w, f.failBody)
		return
	}
	if r.URL.Path == "/oauth/token" {
		require.NoError(f.t, r.ParseForm())
		assert.Equal(f.t, testClientID, r.PostForm.Get("client_id"))
		assert.Equal(f.t, testClientSecret, r.PostForm.Get("client_secret"))
		fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600}`, testToken)
		return
	}
	assert.Equal(f.t, "Bearer "+testToken, r.Header.Get("Authorization"))
	const base = "/tailnet/-/services/svc:k8s-api"
	switch {
	case r.URL.Path == "/tailnet/-/devices":
		json.NewEncoder(w).Encode(map[string]any{"devices": f.devices})
	case r.URL.Path == base && r.Method == http.MethodGet:
		if f.service == nil {
			http.Error(w, `{"message":"no such service"}`, http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(f.service)
	case r.URL.Path == base && r.Method == http.MethodPut:
		var created service
		require.NoError(f.t, json.NewDecoder(r.Body).Decode(&created))
		assert.Empty(f.t, created.Addrs, "Tailscale must choose the address")
		*f.events = append(*f.events, "create "+created.Name+" "+strings.Join(created.Ports, ","))
		created.Addrs = []string{"fd7a:115c:a1e0::50", testVIP}
		f.service = &created
		json.NewEncoder(w).Encode(created)
	case strings.HasPrefix(r.URL.Path, base+"/device/"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, base+"/device/"), "/approved")
		if f.notFoundApprovals > 0 {
			f.notFoundApprovals--
			http.Error(w, `{}`, http.StatusNotFound)
			return
		}
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			assert.JSONEq(f.t, `{"approved":true}`, string(body))
			f.approved[id] = true
			*f.events = append(*f.events, "approve "+id)
		}
		json.NewEncoder(w).Encode(approval{Approved: f.approved[id]})
	default:
		f.t.Errorf("unexpected API request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
	}
}

// fakeNode answers the commands the package runs, and fails the test on others.
type fakeNode struct {
	t           *testing.T
	name        string
	events      *[]string
	status      string
	missing     bool
	serveConfig string
	probeExits  []int
	execErr     error
}

func (n *fakeNode) Exec(command string) (*ssh.ExecResult, error) {
	if n.execErr != nil {
		return nil, n.execErr
	}
	switch {
	case command == "command -v tailscale":
		if n.missing {
			return &ssh.ExecResult{ExitCode: 127}, nil
		}
		return &ssh.ExecResult{Stdout: "/usr/bin/tailscale"}, nil
	case command == statusCommand:
		return &ssh.ExecResult{Stdout: n.status}, nil
	case command == serveConfigCommand:
		return &ssh.ExecResult{Stdout: n.serveConfig}, nil
	case command == "sudo tailscale serve --service=svc:k8s-api --tcp=6443 tcp://127.0.0.1:6443",
		command == "sudo tailscale serve clear svc:k8s-api":
		*n.events = append(*n.events, n.name+": "+command)
		return &ssh.ExecResult{}, nil
	case strings.Contains(command, "/cacerts"):
		exit := 0
		if len(n.probeExits) > 0 {
			exit, n.probeExits = n.probeExits[0], n.probeExits[1:]
		}
		return &ssh.ExecResult{ExitCode: exit}, nil
	}
	n.t.Errorf("unexpected command on %s: %s", n.name, command)
	return &ssh.ExecResult{ExitCode: 1}, nil
}

func nodeStatus(address string) string {
	return fmt.Sprintf(`{"BackendState":"Running","MagicDNSSuffix":"example.ts.net","Self":{"TailscaleIPs":[%q],"Tags":["tag:k8s"]}}`, address)
}

type fixture struct {
	api    *fakeAPI
	node   *fakeNode
	events []string
	out    bytes.Buffer
}

func newFixture(t *testing.T, options Options) (*fixture, *Publisher) {
	f := &fixture{}
	f.api = &fakeAPI{
		t: t, events: &f.events, approved: map[string]bool{},
		// Two devices share a hostname in a real tailnet; only the address tells
		// them apart.
		devices: []device{
			{NodeID: "other-device", Addresses: []string{"100.64.0.9"}},
			{NodeID: "cp1-device", Addresses: []string{"100.64.0.1", "fd7a:115c:a1e0::1"}},
		},
	}
	f.node = &fakeNode{t: t, name: "cp1", events: &f.events, status: nodeStatus("100.64.0.1"), serveConfig: otherConfig}
	server := httptest.NewServer(f.api)
	t.Cleanup(server.Close)
	client := NewClient(testClientID, testClientSecret)
	client.BaseURL = server.URL
	options.Out = &f.out
	options.PollInterval, options.PollTimeout = time.Millisecond, 20*time.Millisecond
	return f, NewPublisher(client, "k8s-api", options)
}

func (f *fixture) target() Node { return Node{Hostname: f.node.name, Executor: f.node} }

func TestPublishFromScratch(t *testing.T) {
	ctx := context.Background()
	f, p := newFixture(t, Options{})
	f.api.notFoundApprovals = 2

	require.NoError(t, p.Inspect(ctx, f.target()))
	assert.Empty(t, f.events, "inspection must not change anything")
	endpoint, err := p.EnsureService(ctx, "")
	require.NoError(t, err)
	assert.Equal(t, Endpoint{Address: testVIP, DNSName: "k8s-api.example.ts.net"}, endpoint)
	require.NoError(t, p.Offer(ctx, f.target()))

	assert.Equal(t, []string{
		"create svc:k8s-api tcp:6443",
		"cp1: sudo tailscale serve --service=svc:k8s-api --tcp=6443 tcp://127.0.0.1:6443",
		"approve cp1-device",
	}, f.events)
}

func TestPublishIsIdempotent(t *testing.T) {
	ctx := context.Background()
	f, p := newFixture(t, Options{})
	f.api.service = &service{Name: "svc:k8s-api", Ports: []string{"tcp:6443"}, Addrs: []string{testVIP}}
	f.api.approved["cp1-device"] = true
	f.node.serveConfig = offeredConfig

	require.NoError(t, p.Inspect(ctx, f.target()))
	_, err := p.EnsureService(ctx, testVIP)
	require.NoError(t, err)
	require.NoError(t, p.Offer(ctx, f.target()))
	assert.Empty(t, f.events)
}

func TestDryRunChangesNothing(t *testing.T) {
	ctx := context.Background()
	f, p := newFixture(t, Options{DryRun: true})
	f.api.notFoundApprovals = 1

	require.NoError(t, p.Inspect(ctx, f.target()))
	endpoint, err := p.EnsureService(ctx, "")
	require.NoError(t, err)
	assert.Empty(t, endpoint.Address)
	require.NoError(t, p.Offer(ctx, f.target()))

	assert.Empty(t, f.events)
	for _, want := range []string{"Would create", "Would offer", "Would approve cp1"} {
		assert.Contains(t, f.out.String(), want)
	}
}

func TestInspectReportsWhatToFix(t *testing.T) {
	tests := map[string]struct {
		change func(*fixture)
		want   string
	}{
		"not installed": {func(f *fixture) { f.node.missing = true }, "not installed on cp1"},
		"stopped":       {func(f *fixture) { f.node.status = `{"BackendState":"Stopped"}` }, "not running on cp1"},
		"untagged": {func(f *fixture) {
			f.node.status = strings.Replace(f.node.status, `"Tags":["tag:k8s"]`, `"Tags":null`, 1)
		}, "not a tagged device"},
		"connection lost": {func(f *fixture) { f.node.execErr = errors.New("connection reset") }, "connection reset"},
		"another tailnet": {func(f *fixture) { f.api.devices = f.api.devices[:1] }, "same tailnet"},
		"missing scope": {func(f *fixture) {
			f.api.failPath, f.api.failStatus = "/devices", http.StatusForbidden
		}, "services and devices:core"},
		"other target": {func(f *fixture) {
			f.node.serveConfig = strings.Replace(offeredConfig, "127.0.0.1:6443", "127.0.0.1:9999", 1)
		}, "sudo tailscale serve clear svc:k8s-api"},
		"extra endpoint": {func(f *fixture) {
			f.node.serveConfig = strings.Replace(offeredConfig, `{"tcp:6443"`, `{"tcp:80":"tcp://127.0.0.1:80","tcp:6443"`, 1)
		}, "different configuration"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			f, p := newFixture(t, Options{})
			test.change(f)
			require.ErrorContains(t, p.Inspect(context.Background(), f.target()), test.want)
			assert.Empty(t, f.events)
		})
	}
}

func TestEnsureServiceRefusesToChangeWhatIsThere(t *testing.T) {
	existing := func(ports ...string) *service {
		return &service{Name: "svc:k8s-api", Ports: ports, Addrs: []string{testVIP}}
	}
	tests := map[string]struct {
		service *service
		vip     string
		want    string
	}{
		"other port":                {existing("tcp:443"), "", "already exists with ports"},
		"additional port":           {existing("tcp:6443", "tcp:443"), "", "already exists with ports"},
		"different VIP":             {existing("tcp:6443"), "192.168.1.100", "has the address " + testVIP},
		"VIP set before it exists":  {nil, "100.64.0.99", "does not exist"},
		"service without addresses": {&service{Name: "svc:k8s-api", Ports: []string{"tcp:6443"}}, "", "no IPv4 address"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			f, p := newFixture(t, Options{})
			f.api.service = test.service
			require.NoError(t, p.Inspect(context.Background(), f.target()))
			_, err := p.EnsureService(context.Background(), test.vip)
			require.ErrorContains(t, err, test.want)
			assert.Empty(t, f.events)
		})
	}
}

func TestOfferRestoresDrainedHost(t *testing.T) {
	ctx := context.Background()
	f, p := newFixture(t, Options{})
	f.node.serveConfig = strings.Replace(offeredConfig, `{"endpoints"`, `{"advertised":false,"endpoints"`, 1)
	require.NoError(t, p.Inspect(ctx, f.target()))
	require.NoError(t, p.Offer(ctx, f.target()))
	assert.Len(t, f.events, 2)
}

func TestEnsureServiceNeedsInspection(t *testing.T) {
	f, p := newFixture(t, Options{})
	_, err := p.EnsureService(context.Background(), "")
	require.ErrorContains(t, err, "no node was inspected")
	assert.Empty(t, f.events)
}

func TestOfferErrors(t *testing.T) {
	ctx := context.Background()
	f, p := newFixture(t, Options{})
	require.ErrorContains(t, p.Offer(ctx, f.target()), "was not inspected")

	require.NoError(t, p.Inspect(ctx, f.target()))
	f.api.notFoundApprovals = 1 << 20
	require.ErrorContains(t, p.Offer(ctx, f.target()), "gave up after")
}

func TestErrorsNeverContainCredentials(t *testing.T) {
	leak := fmt.Sprintf(`{"message":"bad %s %s %s"}`, testClientID, testClientSecret, testToken)
	for _, path := range []string{"/oauth/token", "/services/", "/devices"} {
		for _, status := range []int{400, 401, 403, 404, 500} {
			f, p := newFixture(t, Options{})
			require.NoError(t, p.Inspect(context.Background(), f.target()))
			p.client.token = ""
			f.api.failPath, f.api.failStatus, f.api.failBody = path, status, leak
			_, serviceErr := p.EnsureService(context.Background(), "100.64.0.99")
			err := errors.Join(p.Inspect(context.Background(), f.target()), serviceErr)
			require.Error(t, err)
			for _, secret := range []string{testClientID, testClientSecret, testToken} {
				assert.NotContains(t, err.Error(), secret, "%s %d", path, status)
				assert.NotContains(t, f.out.String(), secret)
			}
		}
	}
}

func TestWithdraw(t *testing.T) {
	tests := map[string]struct {
		config string
		want   bool
	}{
		"offered":         {offeredConfig, true},
		"other service":   {otherConfig, false},
		"nothing served":  {`{"version":"0.0.1"}`, false},
		"no Tailscale":    {"", false},
		"already drained": {strings.Replace(offeredConfig, `{"endpoints"`, `{"advertised":false,"endpoints"`, 1), false},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			f, _ := newFixture(t, Options{})
			f.node.serveConfig = test.config
			withdrawn, err := Withdraw(f.target(), "k8s-api")
			require.NoError(t, err)
			assert.Equal(t, test.want, withdrawn)
			assert.Equal(t, test.want, slices.Contains(f.events, "cp1: sudo tailscale serve clear svc:k8s-api"))
		})
	}
}

func TestWaitReachable(t *testing.T) {
	ctx := context.Background()
	attempts := 0
	server := httptest.NewTLSServer(http.NotFoundHandler()) // covers 127.0.0.1
	defer server.Close()
	_, p := newFixture(t, Options{Probe: func(ctx context.Context, address string) (*x509.Certificate, error) {
		assert.True(t, strings.HasSuffix(address, ":6443"))
		if attempts++; attempts < 3 {
			return nil, errors.New("connection refused")
		}
		return servedCertificate(ctx, server.Listener.Addr().String())
	}})
	covered, err := p.WaitReachable(ctx, "127.0.0.1")
	require.NoError(t, err)
	assert.True(t, covered)
	covered, err = p.WaitReachable(ctx, testVIP)
	require.NoError(t, err)
	assert.False(t, covered)

	_, p = newFixture(t, Options{Probe: func(context.Context, string) (*x509.Certificate, error) {
		return nil, errors.New("connection refused")
	}})
	_, err = p.WaitReachable(ctx, testVIP)
	require.ErrorContains(t, err, "--accept-routes")
	require.ErrorContains(t, err, "connection refused")
}

func TestWaitReachableFrom(t *testing.T) {
	ctx := context.Background()
	f, p := newFixture(t, Options{})
	f.node.probeExits = []int{7, 28, 0}
	require.NoError(t, p.WaitReachableFrom(ctx, f.target(), testVIP))

	f.node.probeExits = slices.Repeat([]int{60}, 1000)
	require.ErrorContains(t, p.WaitReachableFrom(ctx, f.target(), testVIP), "does not cover the VIP")
	f.node.probeExits = slices.Repeat([]int{7}, 1000)
	require.ErrorContains(t, p.WaitReachableFrom(ctx, f.target(), testVIP), "not reachable from cp1")

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, p.WaitReachableFrom(cancelled, f.target(), testVIP), context.Canceled)
}
