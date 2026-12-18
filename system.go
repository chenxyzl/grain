package grain

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/chenxyzl/grain/internal/remote"
	"github.com/chenxyzl/grain/internal/uuid"
)

// System owns one cluster member, its actors and their resources. Use NewSystem.
type System struct {
	config          *config
	registry        *registry
	rpcService      *remote.RpcService
	clusterProvider clusterProvider
	timers          timerGroup
	addrHash        *addrHash

	ids       *uuid.UUID
	lifecycle systemLifecycle

	// Publish the tagged logger as startup adds system and node attributes.
	logger      atomic.Pointer[slog.Logger]
	eventStream ActorRef

	// askId is atomically incremented per send while addr and logger are READ per send; one
	// shared 64-byte line is false sharing (24.1 vs 14.2 ns/op, 16 cores). See system_test.go.
	_     [64]byte
	askId uint64
	_     [56]byte
	// addr caches rpcService.Addr(); immutable once grpc is listening, read after startup.
	addr              string
	pending           pendingRequests
	routing           routingResolver
	processorCreation processorCreator
}

// NewSystem validates configuration without opening any network connections.
// The cluster name must be a single nonempty etcd path segment.
func NewSystem(clusterName string, opts ...Option) (*System, error) {
	if clusterName == "" {
		return nil, errors.New("grain: missing cluster name")
	}
	if strings.Contains(clusterName, "/") {
		return nil, errors.New("grain: cluster name cannot contain /")
	}
	cfg, err := buildConfig(clusterName, opts...)
	if err != nil {
		return nil, err
	}
	if len(cfg.clusterUrls) == 0 {
		return nil, errors.New("grain: WithEtcdEndpoints is required")
	}
	for _, url := range cfg.clusterUrls {
		if url == "" {
			return nil, errors.New("grain: empty etcd endpoint")
		}
	}
	return newSystem(cfg), nil
}

func newSystem(cfg *config) *System {
	sys := &System{config: cfg, lifecycle: systemLifecycle{done: make(chan struct{})}}
	// left nil when unconfigured, so Logger() resolves the process default per call
	if l := sys.config.logger; l != nil {
		sys.logger.Store(l)
	}
	sys.registry = newRegistry()
	sys.clusterProvider = &providerEtcd{}

	sys.addrHash = newAddrHash()
	sys.pending = newPendingRequests()
	return sys
}
func (x *System) nextSnId() uint64 { return atomic.AddUint64(&x.askId, 1) }

// Cluster node info and per-node ext data, forwarded to the provider, which stays internal.
func (x *System) NodeID() uint64 {
	if !x.running() {
		return 0
	}
	return x.config.state.NodeId
}
func (x *System) NodeExtData(subKey string) (string, error) {
	if err := x.admissionError(); err != nil {
		return "", err
	}
	return x.clusterProvider.nodeExtData(subKey)
}
func (x *System) SetNodeExtData(subKey string, val string) error {
	if err := x.admissionError(); err != nil {
		return err
	}
	return x.clusterProvider.setNodeExtData(subKey, val)
}
func (x *System) RemoveNodeExtData(subKey string) error {
	if err := x.admissionError(); err != nil {
		return err
	}
	return x.clusterProvider.removeNodeExtData(subKey)
}

type NodeEventType uint8

const (
	NodePut NodeEventType = iota
	NodeDelete
)

type NodeEvent struct {
	Type       NodeEventType
	Key, Value string
}

// WatchNodeExtData blocks while delivering the initial snapshot and subsequent changes.
// Cancel ctx to release the watch. Handlers run serially on the calling goroutine.
func (x *System) WatchNodeExtData(ctx context.Context, subKey string, f func(NodeEvent)) error {
	if err := x.admissionError(); err != nil {
		return err
	}
	if f == nil {
		return errors.New("grain: nil node event handler")
	}
	return x.clusterProvider.watchNodeExtData(ctx, subKey, f)
}

// Logger returns the system logger. With no explicit logger, Start snapshots slog.Default().
func (x *System) Logger() *slog.Logger {
	if l := x.logger.Load(); l != nil {
		return l
	}
	return slog.Default()
}

// ErrNameExists is returned by SpawnNamed when the name is taken on this node (use errors.Is).
var ErrNameExists = errors.New("grain: actor name already exists")

// Spawn creates an actor under a generated unique name, returning any creation error.
func (x *System) Spawn(p Producer, opts ...ActorOption) (ActorRef, error) {
	// FormatUint, not Itoa(int(...)): the int conversion truncates on a 32-bit build.
	if err := x.admissionError(); err != nil {
		return nil, err
	}
	return x.SpawnNamed(p, strconv.FormatUint(x.ids.Generate(), 10), opts...)
}

// SpawnNamed creates an actor under an explicit name, unique per node. Returns ErrNameExists
// if it is taken: a respawn after a crash, or a race, is recoverable and must not kill the
// process. Returns ErrSystemStopping once actor creation closes during shutdown.
// Returns ErrInvalidName if the name contains an actor-id separator ('/' or '@').
func (x *System) SpawnNamed(p Producer, name string, opts ...ActorOption) (ActorRef, error) {
	if err := x.admissionError(); err != nil {
		return nil, err
	}
	return x.spawnNamed(p, name, opts...)
}
func (x *System) spawnNamed(p Producer, name string, opts ...ActorOption) (ActorRef, error) {
	if err := validateActorName(name); err != nil {
		return nil, err
	}
	options := newOpts(p, opts...)
	if err := options.validate(); err != nil {
		return nil, err
	}

	options.selfRef = newDirectActorRef(options.kind, name, x.addr, x)
	proc, err := spawnNewProcessor(x, options)
	if err != nil {
		return nil, err
	}
	return proc.self(), nil
}

// ClusterRef returns a reference to the cluster grain (kind, name), wherever the cluster
// currently hosts it. It does not activate anything: the first message does.
func (x *System) ClusterRef(kind, name string) (ActorRef, error) {
	if err := validateKindName(kind); err != nil {
		return nil, err
	}
	if err := validateActorName(name); err != nil {
		return nil, err
	}
	if err := x.admissionError(); err != nil {
		return nil, err
	}
	return newClusterActorRef(kind, name, x), nil
}
