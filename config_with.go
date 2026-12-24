package grain

import (
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
)

func WithVersion(version string) Option {
	return func(c *config) error { c.version = version; return nil }
}

func WithEtcdEndpoints(endpoints ...string) Option {
	urls := slices.Clone(endpoints)
	return func(c *config) error { c.clusterUrls = urls; return nil }
}

func WithAskTimeout(d time.Duration) Option {
	return func(config *config) error {
		if d <= 0 {
			return errors.New("grain: WithAskTimeout requires a positive duration")
		}
		config.askTimeout = d
		return nil
	}
}

// WithShutdownTimeout bounds each of two shutdown budgets (ordinary actors, then late actors and infrastructure), as a duration
// (default 10s). It is a ceiling, not a cost: shutdown continues as soon as every actor has stopped.
//
// Keep it above WithAskTimeout — an actor suspended in an Ask has to come back before it can
// run PreStop — and above the slowest PreStop in the process. Overrunning it is not merely slow:
// the node then refuses to revoke its etcd lease, so its grain locks stay held, and peers keep
// routing to it, until the lease TTL expires. That is deliberate — revoking while an activation is
// still running would hand its single-activation lock to a peer and let the grain run twice.
func WithShutdownTimeout(t time.Duration) Option {
	return func(config *config) error {
		if t <= 0 {
			return errors.New("grain: WithShutdownTimeout requires a positive duration")
		}
		config.shutdownTimeout = t
		return nil
	}
}

// WithEtcdDialTimeout bounds the initial etcd connect and the lease Revoke on shutdown.
// Default 10s. Returns an error on <= 0: clientv3 reads a zero DialTimeout as "no timeout", so a wrong
// endpoint hangs instead of failing at startup.
func WithEtcdDialTimeout(d time.Duration) Option {
	return func(config *config) error {
		if d <= 0 {
			return errors.New("grain: WithEtcdDialTimeout needs a positive duration, got " + d.String())
		}
		config.etcdDialTimeout = d
		return nil
	}
}

// WithEtcdLeaseTTL sets the TTL of the etcd lease this node's member key and
// event-stream subscriptions hang off, i.e. how long peers may keep routing to a node that died
// without unregistering. Default 10, unit seconds (what etcd's Grant takes). Returns an error on <= 0.
func WithEtcdLeaseTTL(d time.Duration) Option {
	return func(config *config) error {
		if d <= 0 || d%time.Second != 0 {
			return errors.New("grain: WithEtcdLeaseTTL requires positive whole seconds")
		}
		config.etcdLeaseTTLSecond = int64(d / time.Second)
		return nil
	}
}

// WithGRPCListenAddr sets the host:port the node's grpc server binds. Default ":0" —
// every interface, kernel-assigned port — so two nodes on one host can both start. Returns an error on "".
//
// When WithGRPCAdvertiseAddr is unset, the address advertised to peers derives from it:
// a specific host as given, a wildcard or empty one as the top inner IP (else 127.0.0.1),
// port 0 read back from the listener. Use WithGRPCAdvertiseAddr behind NAT/port mapping.
func WithGRPCListenAddr(addr string) Option {
	return func(config *config) error {
		if addr == "" {
			return errors.New(`grain: WithGRPCListenAddr needs a host:port, got "" (use ":0" for the default)`)
		}
		config.grpcListenAddr = addr
		return nil
	}
}

// WithGRPCDialOptions APPENDS dial options to the defaults; replacing them would drop
// newConfig's insecure.NewCredentials(). For other credentials pass yours — the later one wins.
func WithGRPCDialOptions(dialOptions ...grpc.DialOption) Option {
	dialOptions = slices.Clone(dialOptions)
	return func(config *config) error {
		config.dialOptions = append(config.dialOptions, dialOptions...)
		return nil
	}
}

// WithGRPCCallOptions appends grpc call options used for the outbound stream.
func WithGRPCCallOptions(callOptions ...grpc.CallOption) Option {
	callOptions = slices.Clone(callOptions)
	return func(config *config) error {
		config.callOptions = append(config.callOptions, callOptions...)
		return nil
	}
}

func WithKind(kindName string, producer Producer, opts ...ActorOption) Option {
	opts = slices.Clone(opts)
	return func(config *config) error {

		// a kind carrying '/' or '@' makes every id built from it unparsable, hence unroutable
		if err := validateKindName(kindName); err != nil {
			return err
		}
		if _, ok := config.kinds[kindName]; ok {
			return errors.New("duplicate kind name " + kindName)
		}
		if _, err := newOpts(producer, opts...); err != nil {
			return err
		}
		config.kinds[kindName] = kindConfig{producer: producer, opts: opts}
		return nil
	}
}

// WithLogger sets the logger this system derives all of its own loggers from: the system
// logger (tagged system=<addr>, node=<id>), the cluster provider's and, via BaseActor.Logger,
// every actor's (actor=<ref>). A nil logger is ignored. slog.Default() is left untouched.
//
// Unset, the system reads slog.Default() when Start() builds its logger, so slog.SetDefault
// must happen BEFORE Start() — an ordering rule nothing enforces, and this option removes.
func WithLogger(l *slog.Logger) Option {
	return func(config *config) error {
		config.logger = l
		return nil
	}
}

// WithDeadLetter sets a system-wide handler for undeliverable messages (mailbox overflow,
// send to a stopped actor); unset they are logged at WARN. Runs on the sender's goroutine.
func WithDeadLetter(h DeadLetterHandler) Option {
	return func(config *config) error {
		config.deadLetterHandler = h
		return nil
	}
}

// WithGRPCAdvertiseAddr sets an explicit host:port advertised to peers (for NAT, Docker, or
// Kubernetes port mappings). Port must be a decimal uint16 (0..65535); port "0" adopts the
// actual bound listen port at Start().
func WithGRPCAdvertiseAddr(addr string) Option {
	return func(config *config) error {
		if addr == "" {
			return errors.New(`grain: WithGRPCAdvertiseAddr needs a host:port, got ""`)
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return errors.New("grain: WithGRPCAdvertiseAddr invalid host:port: " + err.Error())
		}
		if host == "" || host == "0.0.0.0" || host == "::" {
			return errors.New("grain: WithGRPCAdvertiseAddr requires an explicit non-wildcard host")
		}
		if strings.ContainsAny(host, invalidNameChars) {
			return errors.New("grain: WithGRPCAdvertiseAddr host cannot contain '/' or '@'")
		}
		if port == "" {
			return errors.New("grain: WithGRPCAdvertiseAddr requires a numeric port (0..65535)")
		}
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return errors.New("grain: WithGRPCAdvertiseAddr invalid port " + port + ": must be 0..65535")
		}
		config.grpcAdvertiseAddr = addr
		return nil
	}
}

// WithGRPCServerOptions appends server options to the node's inbound gRPC server (e.g. TLS
// credentials, MaxRecvMsgSize, or keepalive parameters).
func WithGRPCServerOptions(serverOptions ...grpc.ServerOption) Option {
	serverOptions = slices.Clone(serverOptions)
	return func(config *config) error {
		config.serverOptions = append(config.serverOptions, serverOptions...)
		return nil
	}
}

// WithEtcdTLS configures TLS for the etcd client connection.
func WithEtcdTLS(tlsConfig *tls.Config) Option {
	return func(config *config) error {
		config.etcdTLS = tlsConfig
		return nil
	}
}

// WithEtcdAuth configures username/password authentication for the etcd client connection.
func WithEtcdAuth(username, password string) Option {
	return func(config *config) error {
		config.etcdUsername = username
		config.etcdPassword = password
		return nil
	}
}

// WithWriteStreamMailboxMaxSize sets the maximum mailbox capacity for each outbound peer
// write_stream actor (default 16384). Must be at least 8.
func WithWriteStreamMailboxMaxSize(size int) Option {
	return func(config *config) error {
		if size < 8 {
			return errors.New("grain: WithWriteStreamMailboxMaxSize must be >= 8")
		}
		config.writeStreamMailboxMaxSize = size
		return nil
	}
}

// WithClusterRegisterRetry configures the maximum attempts and initial exponential backoff
// used when acquiring a cluster grain's etcd single-activation lock (default 3 attempts, 100ms).
func WithClusterRegisterRetry(attempts int, initialBackoff time.Duration) Option {
	return func(config *config) error {
		if attempts < 1 {
			return errors.New("grain: WithClusterRegisterRetry requires attempts >= 1")
		}
		if initialBackoff <= 0 {
			return errors.New("grain: WithClusterRegisterRetry requires a positive initial backoff")
		}
		config.clusterRegisterAttempts = attempts
		config.clusterRegisterBackoff = initialBackoff
		return nil
	}
}

// WithEtcdRequestTimeout bounds each ordinary etcd RPC (default 3s).
// Long-lived watches and keepalive use the client lifetime instead.
func WithEtcdRequestTimeout(d time.Duration) Option {
	return func(config *config) error {
		if d <= 0 {
			return errors.New("grain: WithEtcdRequestTimeout requires a positive duration")
		}
		config.etcdRequestTimeout = d
		return nil
	}
}
