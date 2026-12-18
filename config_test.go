package grain

import (
	"strings"
	"testing"
	"time"
)

// Defaults for the etcd/gRPC knobs: the lease TTL bounds how long a dead node keeps traffic.
func TestConfigDefaultsForEtcdAndGrpc(t *testing.T) {
	c := newConfig("cluster", "v1", []string{"127.0.0.1:2379"})
	if c.etcdDialTimeout != 10*time.Second {
		t.Errorf("etcdDialTimeout default = %v, want 10s", c.etcdDialTimeout)
	}
	if c.etcdLeaseTTLSecond != 10 {
		t.Errorf("etcdLeaseTTLSecond default = %d, want 10", c.etcdLeaseTTLSecond)
	}
	if c.grpcListenAddr != ":0" {
		t.Errorf("grpcListenAddr default = %q, want \":0\" (kernel-assigned port, so two "+
			"nodes on one host can both start)", c.grpcListenAddr)
	}
}

func TestConfigEtcdAndGrpcOptions(t *testing.T) {
	c := newConfig("cluster", "v1", nil,
		WithEtcdDialTimeout(3*time.Second),
		WithEtcdLeaseTTL(4*time.Second),
		WithGRPCListenAddr("10.0.0.7:9000"),
	)
	if c.etcdDialTimeout != 3*time.Second {
		t.Errorf("etcdDialTimeout = %v, want 3s", c.etcdDialTimeout)
	}
	if c.etcdLeaseTTLSecond != 4 {
		t.Errorf("etcdLeaseTTLSecond = %d, want 4", c.etcdLeaseTTLSecond)
	}
	if c.grpcListenAddr != "10.0.0.7:9000" {
		t.Errorf("grpcListenAddr = %q, want 10.0.0.7:9000", c.grpcListenAddr)
	}
}

// Each option rejects its degenerate value at config time, where the fix is obvious: a zero
// DialTimeout means "no timeout" to clientv3, and a zero TTL is only rejected later by etcd's
// Grant, with a message that never names the option.
func TestConfigRejectsDegenerateValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		opt  Option
		want string
	}{
		{"zero ask timeout", WithAskTimeout(0), "WithAskTimeout"},
		{"negative ask timeout", WithAskTimeout(-time.Second), "WithAskTimeout"},
		{"zero request timeout", WithEtcdRequestTimeout(0), "WithEtcdRequestTimeout"},
		{"negative request timeout", WithEtcdRequestTimeout(-time.Second), "WithEtcdRequestTimeout"},
		{"zero dial timeout", WithEtcdDialTimeout(0), "WithEtcdDialTimeout"},
		{"negative dial timeout", WithEtcdDialTimeout(-time.Second), "WithEtcdDialTimeout"},
		{"zero lease ttl", WithEtcdLeaseTTL(0), "WithEtcdLeaseTTL"},
		{"negative lease ttl", WithEtcdLeaseTTL(-5), "WithEtcdLeaseTTL"},
		{"empty listen addr", WithGRPCListenAddr(""), "WithGRPCListenAddr"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildConfig("cluster", tc.opt)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %s error, got %v", tc.want, err)
			}
		})
	}
}

func newConfig(name, version string, endpoints []string, opts ...Option) *config {
	cfg, err := buildConfig(name, append([]Option{WithVersion(version), WithEtcdEndpoints(endpoints...)}, opts...)...)
	if err != nil {
		panic(err)
	}
	return cfg
}
