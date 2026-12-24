package grain

import (
	"context"
	"errors"
	"log/slog"
	"slices"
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

	ids       *uuid.UUID
	lifecycle systemLifecycle

	// Publish the tagged logger as startup adds system and node attributes.
	logger      atomic.Pointer[slog.Logger]
	eventStream *ActorRef

	// askId is atomically incremented on Ask while addr and logger are READ per send;
	// keep askId on its own 64-byte cache line to avoid false sharing.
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
	sys := &System{
		config:    cfg,
		lifecycle: newSystemLifecycle(),
	}
	if l := sys.config.logger; l != nil {
		sys.logger.Store(l)
	}
	sys.registry = newRegistry()
	sys.clusterProvider = &providerEtcd{}
	sys.pending.init()
	return sys
}

func (x *System) nextSnId() uint64 { return atomic.AddUint64(&x.askId, 1) }

// NodeInfo is an immutable snapshot view of a cluster member.
type NodeInfo struct {
	NodeID  uint64
	Address string
	Version string
	Kinds   []string
}

// NodeID returns this node's assigned cluster ID once started (including during Draining),
// or 0 before Start or after Stop.
func (x *System) NodeID() uint64 {
	if !x.lifecycle.current().servicesAvailable() {
		return 0
	}
	return x.config.state.NodeId
}

// Addr returns the advertised gRPC host:port of this node once started, or "" before Start.
func (x *System) Addr() string {
	if !x.lifecycle.current().servicesAvailable() {
		return ""
	}
	return x.addr
}

// Members returns a copy of the currently known cluster members.
func (x *System) Members() []NodeInfo {
	if !x.lifecycle.current().servicesAvailable() {
		return nil
	}
	nodes, _ := x.clusterProvider.nodeSnapshot()
	out := make([]NodeInfo, len(nodes))
	for i := range nodes {
		out[i] = NodeInfo{
			NodeID:  nodes[i].NodeId,
			Address: nodes[i].Address,
			Version: nodes[i].Version,
			Kinds:   slices.Clone(nodes[i].Kinds),
		}
	}
	return out
}

// ActorCount returns the number of actors currently registered on this node.
func (x *System) ActorCount() int {
	return x.registry.processes.Count()
}

// PendingAskCount returns the number of in-flight Ask requests awaiting replies on this node.
func (x *System) PendingAskCount() int {
	return x.pending.count()
}

// LookupNodeExtData reads this node's ext data under subKey, distinguishing an absent key
// (found == false) from an empty stored value (found == true, val == "").
func (x *System) LookupNodeExtData(ctx context.Context, subKey string) (val string, found bool, err error) {
	if ctx == nil {
		return "", false, errors.New("grain: nil context")
	}
	if err := x.admissionError(); err != nil {
		return "", false, err
	}
	if err := validateNodeExtSubKey(subKey, false); err != nil {
		return "", false, err
	}
	return x.clusterProvider.nodeExtData(ctx, subKey)
}

func (x *System) NodeExtData(ctx context.Context, subKey string) (string, error) {
	val, _, err := x.LookupNodeExtData(ctx, subKey)
	return val, err
}

func (x *System) SetNodeExtData(ctx context.Context, subKey string, val string) error {
	if ctx == nil {
		return errors.New("grain: nil context")
	}
	if err := x.admissionError(); err != nil {
		return err
	}
	if err := validateNodeExtSubKey(subKey, false); err != nil {
		return err
	}
	return x.clusterProvider.setNodeExtData(ctx, subKey, val)
}

func (x *System) RemoveNodeExtData(ctx context.Context, subKey string) error {
	if ctx == nil {
		return errors.New("grain: nil context")
	}
	if err := x.admissionError(); err != nil {
		return err
	}
	if err := validateNodeExtSubKey(subKey, false); err != nil {
		return err
	}
	return x.clusterProvider.removeNodeExtData(ctx, subKey)
}

type NodeEventType uint8

const (
	NodePut NodeEventType = iota
	NodeDelete
)

type NodeEvent struct {
	Type       NodeEventType
	Key, Value string
	SubKey     string
	NodeID     uint64
}

// WatchNodeExtData blocks while delivering the initial snapshot and subsequent changes.
// Cancel ctx to release the watch. Handlers run serially on the calling goroutine.
func (x *System) WatchNodeExtData(ctx context.Context, subKey string, f func(NodeEvent)) error {
	if ctx == nil {
		return errors.New("grain: nil context")
	}
	if err := x.admissionError(); err != nil {
		return err
	}
	if err := validateNodeExtSubKey(subKey, true); err != nil {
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
func (x *System) Spawn(p Producer, opts ...ActorOption) (*ActorRef, error) {
	if err := x.admissionError(); err != nil {
		return nil, err
	}
	return x.SpawnNamed(p, strconv.FormatUint(x.ids.Generate(), 10), opts...)
}

// SpawnNamed creates an actor under an explicit name, unique per node.
func (x *System) SpawnNamed(p Producer, name string, opts ...ActorOption) (*ActorRef, error) {
	if err := x.admissionError(); err != nil {
		return nil, err
	}
	return x.spawnNamed(p, name, opts...)
}

func (x *System) spawnNamed(p Producer, name string, opts ...ActorOption) (*ActorRef, error) {
	if err := validateActorName(name); err != nil {
		return nil, err
	}
	options, err := newOpts(p, opts...)
	if err != nil {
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
func (x *System) ClusterRef(kind, name string) (*ActorRef, error) {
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
