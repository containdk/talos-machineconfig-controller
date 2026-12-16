package talos

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
)

type pki struct {
	ca, crt, key string
}

func newPKI(t *testing.T) pki {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "talos"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}

	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	crtTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "admin", Organization: []string{"os:admin"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}

	crtDER, err := x509.CreateCertificate(rand.Reader, crtTmpl, caTmpl, &key.PublicKey, caKey)
	require.NoError(t, err)

	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	enc := func(typ string, der []byte) string {
		return base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}))
	}

	return pki{
		ca:  enc("CERTIFICATE", caDER),
		crt: enc("CERTIFICATE", crtDER),
		key: enc("EC PRIVATE KEY", keyDER),
	}
}

func talosconfig(current string, contexts map[string]pki) []byte {
	var b strings.Builder

	fmt.Fprintf(&b, "context: %q\ncontexts:\n", current)

	for name, p := range contexts {
		fmt.Fprintf(&b, "  %s:\n    endpoints: [10.0.0.1]\n", name)

		if p.ca != "" {
			fmt.Fprintf(&b, "    ca: %s\n", p.ca)
		}

		if p.crt != "" {
			fmt.Fprintf(&b, "    crt: %s\n", p.crt)
		}

		if p.key != "" {
			fmt.Fprintf(&b, "    key: %s\n", p.key)
		}
	}

	return []byte(b.String())
}

func TestFactoryNew(t *testing.T) {
	good := newPKI(t)
	other := newPKI(t)

	tests := []struct {
		name        string
		config      []byte
		contextName string
		wantErr     string
		wantCrt     string
	}{
		{name: "current context", config: talosconfig("a", map[string]pki{"a": good, "b": other}), wantCrt: good.crt},
		{name: "named context", config: talosconfig("a", map[string]pki{"a": good, "b": other}), contextName: "b", wantCrt: other.crt},
		{name: "named context missing", config: talosconfig("a", map[string]pki{"a": good}), contextName: "x", wantErr: `context "x" not found`},
		{name: "current context missing", config: talosconfig("x", map[string]pki{"a": good}), wantErr: `context "x" not found`},
		{name: "no current context", config: talosconfig("", map[string]pki{"a": good}), wantErr: "names no current context"},
		{name: "empty", config: nil, wantErr: "talosconfig is empty"},
		{name: "invalid yaml", config: []byte("context: [" + good.key), wantErr: "not valid YAML"},
		{name: "no CA", config: talosconfig("a", map[string]pki{"a": {crt: good.crt, key: good.key}}), wantErr: "no CA certificate"},
		{name: "no client certificate", config: talosconfig("a", map[string]pki{"a": {ca: good.ca}}), wantErr: "no client certificate"},
		{name: "no client key", config: talosconfig("a", map[string]pki{"a": {ca: good.ca, crt: good.crt}}), wantErr: "no client certificate"},
		{name: "CA not base64", config: talosconfig("a", map[string]pki{"a": {ca: "not-base64*", crt: good.crt, key: good.key}}), wantErr: "not valid base64"},
		{name: "CA not PEM", config: talosconfig("a", map[string]pki{"a": {ca: base64.StdEncoding.EncodeToString([]byte("x")), crt: good.crt, key: good.key}}), wantErr: "no PEM certificate"},
		{name: "mismatched key", config: talosconfig("a", map[string]pki{"a": {ca: good.ca, crt: good.crt, key: other.key}}), wantErr: "client certificate"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := NewFactory().New(t.Context(), tt.config, tt.contextName)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.NotContains(t, err.Error(), good.key)
				assert.NotContains(t, err.Error(), other.key)

				return
			}

			require.NoError(t, err)

			impl, ok := c.(*client)
			require.True(t, ok)
			assert.Equal(t, impl.configContext.Crt, tt.wantCrt)
			assert.Empty(t, impl.configContext.Endpoints)
			assert.NoError(t, c.Close())
		})
	}
}

func TestFactoryNewDropsOtherAuth(t *testing.T) {
	p := newPKI(t)
	cfg := append(talosconfig("a", map[string]pki{"a": p}),
		[]byte("    proxy-url: http://proxy:3128\n    auth:\n      basic:\n        username: u\n        password: p\n")...)

	c, err := NewFactory().New(t.Context(), cfg, "")
	require.NoError(t, err)

	impl := c.(*client)
	assert.Nil(t, impl.configContext.Auth.Basic)
	assert.Equal(t, impl.configContext.ProxyURL, "")
}

func TestClientUnreachableNode(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	addr := l.Addr().String()
	require.NoError(t, l.Close())

	c, err := NewFactory(WithCallTimeout(5*time.Second)).New(t.Context(), talosconfig("a", map[string]pki{"a": newPKI(t)}), "")
	require.NoError(t, err)

	t.Cleanup(func() { _ = c.Close() })

	calls := []struct {
		name string
		call func(context.Context) error
	}{
		{name: "MachineConfig", call: func(ctx context.Context) error { _, err := c.MachineConfig(ctx, addr); return err }},
		{name: "PersistedConfig", call: func(ctx context.Context) error { _, err := c.PersistedConfig(ctx, addr); return err }},
		{name: "Apply", call: func(ctx context.Context) error {
			_, err := c.Apply(ctx, addr, []byte("x"), ApplyNoReboot, true)
			return err
		}},
		{name: "ApplyTry", call: func(ctx context.Context) error {
			_, err := c.ApplyTry(ctx, addr, []byte("x"), time.Minute)
			return err
		}},
		{name: "Reboot", call: func(ctx context.Context) error { return c.Reboot(ctx, addr) }},
		{name: "BootID", call: func(ctx context.Context) error { _, err := c.BootID(ctx, addr); return err }},
		{name: "Health", call: func(ctx context.Context) error { _, err := c.Health(ctx, addr); return err }},
		{name: "EtcdMembers", call: func(ctx context.Context) error { _, err := c.EtcdMembers(ctx, addr); return err }},
		{name: "EtcdHealthy", call: func(ctx context.Context) error { _, err := c.EtcdHealthy(ctx, addr); return err }},
		{name: "EtcdForfeitLeadership", call: func(ctx context.Context) error { return c.EtcdForfeitLeadership(ctx, addr) }},
		{name: "Version", call: func(ctx context.Context) error { _, err := c.Version(ctx, addr); return err }},
		{name: "MaintenanceMode", call: func(ctx context.Context) error { _, err := c.MaintenanceMode(ctx, addr); return err }},
	}

	for _, tt := range calls {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.call(t.Context())
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrUnreachable)
			assert.Contains(t, err.Error(), addr)
		})
	}
}

func TestClientConnCacheAndClose(t *testing.T) {
	c, err := NewFactory().New(t.Context(), talosconfig("a", map[string]pki{"a": newPKI(t)}), "")
	require.NoError(t, err)

	impl := c.(*client)

	first, err := impl.conn(t.Context(), "10.0.0.1")
	require.NoError(t, err)

	second, err := impl.conn(t.Context(), "10.0.0.1")
	require.NoError(t, err)
	assert.True(t, first == second)

	third, err := impl.conn(t.Context(), "10.0.0.2")
	require.NoError(t, err)
	assert.True(t, first != third)

	_, err = impl.conn(t.Context(), "")
	assert.Error(t, err)

	require.NoError(t, c.Close())
	assert.Len(t, impl.conns, 0)

	_, err = c.BootID(t.Context(), "10.0.0.1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "closed")
	assert.NoError(t, c.Close())
}

func TestApplyRejectsUnknownMode(t *testing.T) {
	c, err := NewFactory().New(t.Context(), talosconfig("a", map[string]pki{"a": newPKI(t)}), "")
	require.NoError(t, err)

	_, err = c.Apply(t.Context(), "10.0.0.1", nil, ApplyMode("Reboot"), false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported apply mode")
	assert.False(t, errors.Is(err, ErrRejected), "a local check is not a verdict from the node")
}

func TestApplyTryRejectsTimeout(t *testing.T) {
	c, err := NewFactory().New(t.Context(), talosconfig("a", map[string]pki{"a": newPKI(t)}), "")
	require.NoError(t, err)

	t.Cleanup(func() { _ = c.Close() })

	for _, timeout := range []time.Duration{0, -time.Second} {
		t.Run(timeout.String(), func(t *testing.T) {
			_, err := c.ApplyTry(t.Context(), "10.0.0.1", []byte("x"), timeout)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "timeout")
			assert.False(t, errors.Is(err, ErrRejected))
			assert.Empty(t, c.(*client).conns, "rejected before dialling")
		})
	}
}

func TestWrapApplyError(t *testing.T) {
	tests := []struct {
		name         string
		err          error
		wantRejected bool
		wantCode     codes.Code
	}{
		{
			name:         "invalid argument",
			err:          status.Error(codes.InvalidArgument, "yaml: cannot unmarshal `s3cr3t` into int\nline 2 \"more\""),
			wantRejected: true,
			wantCode:     codes.InvalidArgument,
		},
		{name: "failed precondition", err: status.Error(codes.FailedPrecondition, "another apply in progress"), wantCode: codes.FailedPrecondition},
		{name: "unavailable", err: status.Error(codes.Unavailable, "connection refused"), wantCode: codes.Unavailable},
		{name: "plain", err: errors.New("empty apply response"), wantCode: codes.Unknown},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := wrapApplyError("10.0.0.1", "apply configuration", tt.err)
			require.Error(t, err)
			assert.Equal(t, errors.Is(err, ErrRejected), tt.wantRejected)
			assert.Equal(t, status.Code(err), tt.wantCode)
			assert.Contains(t, err.Error(), "10.0.0.1")
			assert.NotContains(t, err.Error(), "s3cr3t")
			assert.NotContains(t, err.Error(), "more")
		})
	}

	assert.NoError(t, wrapApplyError("n", "op", nil))
	assert.False(t, errors.Is(wrapError("n", "op", status.Error(codes.InvalidArgument, "x")), ErrRejected),
		"only an apply classifies InvalidArgument as a rejection")
}

type notFoundErr struct{ error }

func (notFoundErr) NotFoundError() {}

func TestNotPersisted(t *testing.T) {
	other := errors.New("other")

	assert.ErrorIs(t, notPersisted(notFoundErr{errors.New("resource doesn't exist")}), ErrNotPersisted)
	assert.ErrorIs(t, notPersisted(fmt.Errorf("wrapped: %w", notFoundErr{errors.New("x")})), ErrNotPersisted)
	assert.ErrorIs(t, notPersisted(other), other)
	assert.False(t, errors.Is(notPersisted(other), ErrNotPersisted))

	err := wrapError("10.0.0.1", "read persisted machine config", ErrNotPersisted)
	assert.ErrorIs(t, err, ErrNotPersisted)
	assert.Contains(t, err.Error(), "10.0.0.1")
}

func TestMemberAlarmed(t *testing.T) {
	alarms := []*machineapi.EtcdAlarm{
		{MemberAlarms: []*machineapi.EtcdMemberAlarm{{MemberId: 7, Alarm: machineapi.EtcdMemberAlarm_NOSPACE}}},
		{MemberAlarms: []*machineapi.EtcdMemberAlarm{{MemberId: 9, Alarm: machineapi.EtcdMemberAlarm_CORRUPT}}},
	}

	assert.True(t, memberAlarmed(alarms, 7))
	assert.True(t, memberAlarmed(alarms, 9))
	assert.False(t, memberAlarmed(alarms, 8))
	assert.False(t, memberAlarmed(nil, 7))
	assert.False(t, memberAlarmed([]*machineapi.EtcdAlarm{{}}, 7))
}

func TestWrapError(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		unreachable bool
		code        codes.Code
		notContains string
	}{
		{name: "unavailable", err: status.Error(codes.Unavailable, "connection refused"), unreachable: true, code: codes.Unavailable},
		{name: "grpc deadline", err: status.Error(codes.DeadlineExceeded, "deadline"), unreachable: true, code: codes.DeadlineExceeded},
		{name: "context deadline", err: fmt.Errorf("x: %w", context.DeadlineExceeded), unreachable: true, code: codes.Unknown},
		{name: "net error", err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("refused")}, unreachable: true, code: codes.Unknown},
		{
			name: "tls handshake",
			err:  status.Error(codes.Unavailable, "connection error: desc = \"transport: authentication handshake failed: x509: unknown authority\""),
			code: codes.Unavailable,
		},
		{name: "permission denied", err: status.Error(codes.PermissionDenied, "not authorized"), code: codes.PermissionDenied},
		{
			name:        "invalid argument quoting config",
			err:         status.Error(codes.InvalidArgument, "yaml: cannot unmarshal !!str `s3cr3t` into int\nline 2 \"more\""),
			code:        codes.InvalidArgument,
			notContains: "s3cr3t",
		},
		{name: "canceled", err: context.Canceled, code: codes.Unknown},
		{name: "plain", err: errors.New("boot id is empty"), code: codes.Unknown},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := wrapError("10.0.0.1", "op", tt.err)
			require.Error(t, err)
			assert.Equal(t, errors.Is(err, ErrUnreachable), tt.unreachable)
			assert.Equal(t, status.Code(err), tt.code)
			assert.Contains(t, err.Error(), "10.0.0.1")

			if tt.notContains != "" {
				assert.NotContains(t, err.Error(), tt.notContains)
				assert.NotContains(t, err.Error(), "more")
			}
		})
	}

	assert.NoError(t, wrapError("n", "op", nil))
	assert.ErrorIs(t, wrapError("n", "op", context.Canceled), context.Canceled)
}

func TestSanitize(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{in: "plain message", want: "plain message"},
		{in: "first\nsecond", want: "first"},
		{in: `bad value "secret" here`, want: `bad value "..." here`},
		{in: "bad `secret` here", want: "bad `...` here"},
		{in: `unterminated "secret`, want: `unterminated "..."`},
		{in: "", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			assert.Equal(t, sanitize(tt.in), tt.want)
		})
	}
}

func TestApplyResult(t *testing.T) {
	tests := []struct {
		name string
		in   *machineapi.ApplyConfiguration
		want ApplyResult
	}{
		{
			name: "no reboot",
			in:   &machineapi.ApplyConfiguration{Mode: machineapi.ApplyConfigurationRequest_NO_REBOOT, ModeDetails: "Applied configuration without a reboot"},
			want: ApplyResult{Mode: "NoReboot", ModeDetails: "Applied configuration without a reboot"},
		},
		{
			name: "dry run keeps first line only",
			in: &machineapi.ApplyConfiguration{
				Mode:        machineapi.ApplyConfigurationRequest_STAGED,
				ModeDetails: "Dry run summary:\nConfig diff:\n+ token: secret",
				Warnings:    []string{"w1"},
			},
			want: ApplyResult{Mode: "Staged", ModeDetails: "Dry run summary:", Warnings: []string{"w1"}},
		},
		{
			name: "other mode",
			in:   &machineapi.ApplyConfiguration{Mode: machineapi.ApplyConfigurationRequest_TRY},
			want: ApplyResult{Mode: "TRY"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, applyResult(tt.in), tt.want)
		})
	}
}

func TestVersionTag(t *testing.T) {
	tests := []struct {
		name    string
		in      []*machineapi.Version
		want    string
		wantErr bool
	}{
		{name: "tag", in: []*machineapi.Version{{Version: &machineapi.VersionInfo{Tag: "v1.14.1"}}}, want: "v1.14.1"},
		{name: "first message wins", in: []*machineapi.Version{{Version: &machineapi.VersionInfo{Tag: " v1.13.5 "}}, {Version: &machineapi.VersionInfo{Tag: "v1.14.1"}}}, want: "v1.13.5"},
		{name: "no messages", wantErr: true},
		{name: "no version", in: []*machineapi.Version{{}}, wantErr: true},
		{name: "empty tag", in: []*machineapi.Version{{Version: &machineapi.VersionInfo{}}}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := versionTag(tt.in)
			if tt.wantErr {
				require.Error(t, err)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, got, tt.want)
		})
	}
}

func TestUnhealthyServices(t *testing.T) {
	svc := func(id, state string, h *machineapi.ServiceHealth) *machineapi.ServiceInfo {
		return &machineapi.ServiceInfo{Id: id, State: state, Health: h}
	}

	got := unhealthyServices([]*machineapi.ServiceInfo{
		svc("apid", "Running", &machineapi.ServiceHealth{Healthy: true}),
		svc("udevd", "Running", &machineapi.ServiceHealth{Unknown: true}),
		svc("kubelet", "Running", &machineapi.ServiceHealth{Healthy: false}),
		svc("etcd", "Preparing", &machineapi.ServiceHealth{Unknown: true}),
		svc("cri", "Failed", nil),
		svc("trustd", "Running", nil),
		svc("ext-zpool-creator", "Finished", &machineapi.ServiceHealth{Unknown: true}),
		svc("ext-oneshot", "Finished", nil),
		svc("ext-waiting", "Waiting", &machineapi.ServiceHealth{Unknown: true}),
		svc("ext-skipped", "Skipped", nil),
	})

	assert.Equal(t, []string{"cri", "etcd", "ext-skipped", "ext-waiting", "kubelet", "trustd"}, got)
	assert.Empty(t, unhealthyServices(nil))
}
