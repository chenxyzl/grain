package grain

import (
	"crypto/tls"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type Option func(*config) error

const (
	defaultAskTimeout = time.Second * 3
	//defaultShutdownTimeout bounds EACH of the two shutdown drain phases. Comfortably above
	//defaultAskTimeout on purpose: an actor suspended in an Ask has to come back before it can run
	//PreStop. It is a ceiling, not a cost — the loop returns as soon as the registry empties — and
	//exceeding it is expensive, because the node then declines to revoke its etcd lease.
	defaultShutdownTimeout = 10 * time.Second
	//defaultEtcdDialTimeout bounds the initial clientv3 connect and the lease Revoke on shutdown.
	defaultEtcdDialTimeout    = time.Second * 10
	defaultEtcdRequestTimeout = time.Second * 3
	//defaultEtcdLeaseTTLSecond: TTL of the lease this node's member key and every event-stream
	//subscription hang off — how long peers may route to a dead node. Whole seconds, as Grant takes.
	defaultEtcdLeaseTTLSecond = 10
	//defaultGrpcListenAddr: all interfaces, kernel-assigned port, so two nodes can share a host.
	defaultGrpcListenAddr            = ":0"
	defaultWriteStreamMailboxMaxSize = 16384
	defaultRegisterBackoff           = 100 * time.Millisecond
	//actor type
	defaultActDirect  = "direct"
	defaultActCluster = "cluster"

	//actor kind
	defaultLocalKind       = "local"
	defaultSystemKind      = "system"
	defaultReplyKind       = "reply"
	defaultWriteStreamKind = "write_stream"
	//actor name
	eventStreamWatchName = "event_stream"
)

type nodeState struct {
	NodeId  uint64
	Address string
	Version string
	Time    string
	Kinds   []string
}

type config struct {
	clusterName               string
	version                   string
	clusterUrls               []string
	askTimeout                time.Duration
	shutdownTimeout           time.Duration
	etcdDialTimeout           time.Duration
	etcdRequestTimeout        time.Duration
	etcdLeaseTTLSecond        int64
	etcdTLS                   *tls.Config
	etcdUsername              string
	etcdPassword              string
	grpcListenAddr            string
	grpcAdvertiseAddr         string
	dialOptions               []grpc.DialOption
	callOptions               []grpc.CallOption
	serverOptions             []grpc.ServerOption
	writeStreamMailboxMaxSize int
	clusterRegisterAttempts   int
	clusterRegisterBackoff    time.Duration
	kinds                     map[string]kindConfig
	state                     nodeState
	deadLetterHandler         DeadLetterHandler
	//logger, when non-nil, is what the system derives its loggers from instead of slog.Default().
	logger *slog.Logger
}

func buildConfig(clusterName string, opts ...Option) (*config, error) {
	conf := &config{
		clusterName: clusterName,

		askTimeout:                defaultAskTimeout,
		shutdownTimeout:           defaultShutdownTimeout,
		etcdDialTimeout:           defaultEtcdDialTimeout,
		etcdRequestTimeout:        defaultEtcdRequestTimeout,
		etcdLeaseTTLSecond:        defaultEtcdLeaseTTLSecond,
		grpcListenAddr:            defaultGrpcListenAddr,
		writeStreamMailboxMaxSize: defaultWriteStreamMailboxMaxSize,
		clusterRegisterAttempts:   defaultRegisterTimes,
		clusterRegisterBackoff:    defaultRegisterBackoff,
		kinds:                     make(map[string]kindConfig),
		dialOptions:               []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())},
	}
	for _, f := range opts {
		if f == nil {
			return nil, errors.New("grain: nil option")
		}
		if err := f(conf); err != nil {
			return nil, err
		}
	}
	return conf, nil
}

// init after register
func (x *config) init(addr string, nodeId uint64) nodeState {
	x.state = nodeState{NodeId: nodeId, Address: addr, Time: time.Now().Format(time.DateTime), Version: x.version, Kinds: x.getKinds()}
	return x.state
}

func (x *config) getKinds() []string {
	kinds := make([]string, 0, len(x.kinds))
	for kind := range x.kinds {
		kinds = append(kinds, kind)
	}
	return kinds
}

// The etcd key builders below concatenate rather than fmt.Sprintf: every argument is already a
// string or an integer, so formatting buys nothing and costs an allocation plus the reflection
// walk. getActorRegisterName in particular runs on every cluster-grain activation AND deactivation
// (133ns/80B/3allocs as Sprintf, 50ns/48B/1alloc concatenated).
func (x *config) getMemberPrefix() string {
	return "/" + x.clusterName + "/member/"
}
func (x *config) getMemberPath(memberId uint64) string {
	return "/" + x.clusterName + "/member/" + strconv.FormatUint(memberId, 10)
}
func (x *config) getMemberExtDataPath(subKey string, memberId ...uint64) string {
	if len(memberId) > 0 && memberId[0] != 0 {
		return "/" + x.clusterName + "/member_ext/" + subKey + "/" + strconv.FormatUint(memberId[0], 10)
	}
	return "/" + x.clusterName + "/member_ext/" + subKey
}
func (x *config) getEventStreamWatchPath() string {
	return "/" + x.clusterName + "/" + eventStreamWatchName + "/"
}
func (x *config) getActorRegisterName(ref ActorRef) string {
	return "/" + x.clusterName + "/" + ref.ID()
}
func (x *config) getClusterUrls() []string {
	return x.clusterUrls
}
