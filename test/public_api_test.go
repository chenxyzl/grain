package grain_test

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenxyzl/grain"
	"github.com/chenxyzl/grain/internal/message"
	"google.golang.org/grpc"
)

type noopActor struct{ grain.BaseActor }

func (*noopActor) Started()              {}
func (*noopActor) PreStop()              {}
func (*noopActor) Receive(grain.Context) {}

func TestNewSystemValidation(t *testing.T) {
	t.Run("cluster name and endpoints", func(t *testing.T) {
		if _, err := grain.NewSystem("", grain.WithEtcdEndpoints("127.0.0.1:2379")); err == nil {
			t.Fatal("empty cluster name accepted")
		}
		if _, err := grain.NewSystem("team/game", grain.WithEtcdEndpoints("127.0.0.1:2379")); err == nil {
			t.Fatal("cluster name with slash accepted")
		}
		if _, err := grain.NewSystem("cluster"); err == nil {
			t.Fatal("missing etcd endpoints accepted")
		}
		if _, err := grain.NewSystem("cluster", grain.WithEtcdEndpoints("")); err == nil {
			t.Fatal("empty etcd endpoint accepted")
		}
		if _, err := grain.NewSystem("cluster", grain.WithEtcdEndpoints("127.0.0.1:2379"), nil); err == nil {
			t.Fatal("nil option accepted")
		}
	})

	t.Run("rejects invalid options", func(t *testing.T) {
		cases := []struct {
			name string
			opt  grain.Option
			want string
		}{
			{"zero ask timeout", grain.WithAskTimeout(0), "WithAskTimeout"},
			{"negative ask timeout", grain.WithAskTimeout(-time.Second), "WithAskTimeout"},
			{"zero shutdown timeout", grain.WithShutdownTimeout(0), "WithShutdownTimeout"},
			{"zero request timeout", grain.WithEtcdRequestTimeout(0), "WithEtcdRequestTimeout"},
			{"negative request timeout", grain.WithEtcdRequestTimeout(-time.Second), "WithEtcdRequestTimeout"},
			{"zero dial timeout", grain.WithEtcdDialTimeout(0), "WithEtcdDialTimeout"},
			{"negative dial timeout", grain.WithEtcdDialTimeout(-time.Second), "WithEtcdDialTimeout"},
			{"zero lease ttl", grain.WithEtcdLeaseTTL(0), "WithEtcdLeaseTTL"},
			{"sub-second lease ttl", grain.WithEtcdLeaseTTL(time.Millisecond), "WithEtcdLeaseTTL"},
			{"negative lease ttl", grain.WithEtcdLeaseTTL(-5 * time.Second), "WithEtcdLeaseTTL"},
			{"empty listen addr", grain.WithGRPCListenAddr(""), "WithGRPCListenAddr"},
			{"small write stream mailbox", grain.WithWriteStreamMailboxMaxSize(4), "WithWriteStreamMailboxMaxSize"},
			{"zero register attempts", grain.WithClusterRegisterRetry(0, time.Millisecond), "WithClusterRegisterRetry"},
			{"zero register backoff", grain.WithClusterRegisterRetry(1, 0), "WithClusterRegisterRetry"},
			{"nil kind producer", grain.WithKind("bad", nil), "producer"},
			{"bad kind mailbox", grain.WithKind("bad", func() grain.Actor { return &noopActor{} }, grain.WithMailboxSize(100), grain.WithMailboxMaxSize(1)), "mailbox"},
			{"reserved kind", grain.WithKind("local", func() grain.Actor { return &noopActor{} }), "reserved"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := grain.NewSystem("cluster", grain.WithEtcdEndpoints("127.0.0.1:2379"), tc.opt)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("expected error containing %q, got %v", tc.want, err)
				}
			})
		}
	})

	t.Run("accepts valid full option set", func(t *testing.T) {
		tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
		sys, err := grain.NewSystem("cluster",
			grain.WithVersion("1.0.0"),
			grain.WithEtcdEndpoints("127.0.0.1:2379"),
			grain.WithGRPCListenAddr("127.0.0.1:0"),
			grain.WithGRPCAdvertiseAddr("203.0.113.10:19000"),
			grain.WithGRPCServerOptions(grpc.MaxRecvMsgSize(16<<20)),
			grain.WithEtcdTLS(tlsCfg),
			grain.WithEtcdAuth("user", "pass"),
			grain.WithWriteStreamMailboxMaxSize(32768),
			grain.WithClusterRegisterRetry(5, 50*time.Millisecond),
			grain.WithKind("player", func() grain.Actor { return &noopActor{} }, grain.WithIdleTimeout(time.Minute)),
		)
		if err != nil || sys == nil {
			t.Fatalf("valid options rejected: sys=%v err=%v", sys, err)
		}
	})
}

func TestAdvertiseAddrPortValidationTable(t *testing.T) {
	valid := []string{
		"127.0.0.1:9000",
		"203.0.113.10:0",
		"203.0.113.10:65535",
		"[::1]:9000",
		"[2001:db8::1]:0",
		"node-1.cluster.local:8080",
	}
	for _, addr := range valid {
		if _, err := grain.NewSystem("c", grain.WithEtcdEndpoints("127.0.0.1:2379"), grain.WithGRPCAdvertiseAddr(addr)); err != nil {
			t.Errorf("WithGRPCAdvertiseAddr(%q) failed unexpectedly: %v", addr, err)
		}
	}

	invalid := []string{
		"",
		"no-port",
		"0.0.0.0:9000",
		"[::]:9000",
		":9000",
		"127.0.0.1:",
		"127.0.0.1:abc",
		"127.0.0.1:-1",
		"127.0.0.1:+80",
		"127.0.0.1:65536",
		"127.0.0.1:99999",
		"[2001:db8::1]:abc",
	}
	for _, addr := range invalid {
		if _, err := grain.NewSystem("c", grain.WithEtcdEndpoints("127.0.0.1:2379"), grain.WithGRPCAdvertiseAddr(addr)); err == nil {
			t.Errorf("WithGRPCAdvertiseAddr(%q) accepted invalid address", addr)
		}
	}
}

func TestFailedStartReleasesListener(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	// The gRPC listener cannot process etcd requests.
	l.Close()
	s, err := grain.NewSystem("fail",
		grain.WithEtcdEndpoints(addr),
		grain.WithGRPCListenAddr(addr),
		grain.WithEtcdRequestTimeout(100*time.Millisecond),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Spawn(func() grain.Actor { return &noopActor{} }); !errors.Is(err, grain.ErrNotStarted) {
		t.Fatal(err)
	}
	if err := s.Start(t.Context()); err == nil {
		t.Fatal("expected startup error")
	}
	select {
	case <-s.Done():
	default:
		t.Fatal("startup did not finish cleanup")
	}
	l, err = net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
}

func TestPublicAPINilSafety(t *testing.T) {
	sys, err := grain.NewSystem("nil-safety", grain.WithEtcdEndpoints("127.0.0.1:2379"))
	if err != nil {
		t.Fatal(err)
	}

	sys.Poison(nil)
	sys.Subscribe(nil, nil)
	sys.Unsubscribe(nil, nil)
	sys.PublishLocal(nil)
	sys.PublishGlobal(nil)

	if err := sys.Start(nil); err == nil {
		t.Fatal("Start(nil) should return an error")
	}
	if err := sys.Shutdown(nil); err == nil {
		t.Fatal("Shutdown(nil) should return an error")
	}
	if err := sys.WatchNodeExtData(nil, "", func(grain.NodeEvent) {}); err == nil {
		t.Fatal("WatchNodeExtData(nil, ...) should return an error")
	}
	if _, err := grain.Ask[*message.Unsubscribe](nil, nil, &message.Subscribe{}); err == nil {
		t.Fatal("Ask(nil, ...) should return an error")
	}
	if _, err := grain.Ask[*message.Unsubscribe](context.Background(), nil, &message.Subscribe{}); err == nil {
		t.Fatal("Ask(ctx, nil, ...) should return an error")
	}

	// NewLogger must not panic if a log record includes a custom string attr named "source".
	logger := grain.NewLogger(filepath.Join(t.TempDir(), "test.log"), slog.LevelInfo)
	logger.Info("custom source attr", slog.String("source", "user-defined"))
}
