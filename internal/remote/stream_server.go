package remote

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"

	"github.com/chenxyzl/grain/internal/ghelper"
	"github.com/chenxyzl/grain/internal/gonet"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// iRpcReceiver ...
type iRpcReceiver func(envelope *Envelope)

type RpcService struct {
	UnimplementedRemotingServer
	workerDone   chan struct{}
	iRpcReceiver iRpcReceiver
	// onFatal reports a Serve failure to the owner. Serve runs on its own goroutine with nothing
	// above it to recover, so the alternative was panic() — which kills the process instead of
	// letting the system shut down in order.
	onFatal func(error)
	//
	logger *slog.Logger
	//listenAddr is what Start() binds; addr is what peers are told to dial — deliberately
	//not the same string, see advertiseHost(). advertiseAddr, when set, overrides the peer address.
	listenAddr    string
	advertiseAddr string
	addr          string
	serverOptions []grpc.ServerOption
	gs            *grpc.Server
}

// NewRpcServer builds the node's inbound grpc server. listenAddr is the host:port to bind;
// "" means ":0" — every interface, kernel-assigned port. onFatal, when non-nil, is called if Serve
// returns an unexpected error; it must not block. A nil logger selects slog.Default().
func NewRpcServer(iRpcReceiver iRpcReceiver, listenAddr string, onFatal func(error), logger *slog.Logger, serverOptions ...grpc.ServerOption) *RpcService {
	if listenAddr == "" {
		listenAddr = ":0"
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &RpcService{
		iRpcReceiver:  iRpcReceiver,
		listenAddr:    listenAddr,
		onFatal:       onFatal,
		logger:        logger,
		serverOptions: serverOptions,
	}
}

// SetAdvertiseAddr sets an explicit host:port advertised to peers (useful behind NAT or port
// mapping). If its port is "0", the kernel-assigned listen port is substituted on Start().
func (x *RpcService) SetAdvertiseAddr(addr string) {
	x.advertiseAddr = addr
}

func (x *RpcService) Listen(server Remoting_ListenServer) error {
	for {
		msg, err := server.Recv()
		// Every Recv error is terminal — grpc caches it and returns it forever, so the loop must
		// exit or it spins on a dead peer. Test err != nil first: status.Code(nil) is codes.OK.
		if err != nil {
			switch {
			case errors.Is(err, io.EOF):
				// peer half-closed: the normal way a write stream shuts down
				x.Logger().Info("listen stream closed by peer")
				return nil
			case status.Code(err) == codes.Canceled:
				// peer's context died, e.g. graceful shutdown
				x.Logger().Info("listen stream cancelled by peer")
				return nil
			default:
				// Unavailable (peer died / TCP dropped), Unknown, etc.
				x.Logger().Warn("listen stream closed with error",
					"code", status.Code(err), "err", err)
				return err
			}
		}
		if msg == nil {
			// should be impossible with a nil error, but the receiver dereferences it
			x.Logger().Error("listen got a nil envelope without an error, ignoring")
			continue
		}
		x.recvEnvelope(msg)
	}
}

func (x *RpcService) Start() error {
	lis, err := net.Listen("tcp", x.listenAddr)
	if err != nil {
		return fmt.Errorf("grpc listen on %q err: %w", x.listenAddr, err)
	}
	_, port, err := net.SplitHostPort(lis.Addr().String())
	if err != nil {
		_ = lis.Close()
		return fmt.Errorf("parse listen addr err: %w", err)
	}
	x.addr, err = x.resolveAdvertiseAddr(port)
	if err != nil {
		_ = lis.Close()
		return err
	}
	x.logger = x.logger.With("rpcService", x.addr)
	// Server and err MUST stay in locals: Stop() nils x.gs concurrently, so reading the field
	// in the goroutine can hand Serve a nil *grpc.Server — a panic nothing recovers.
	gs := grpc.NewServer(x.serverOptions...)
	x.gs = gs
	RegisterRemotingServer(gs, x)
	x.workerDone = make(chan struct{})
	go func() {
		defer close(x.workerDone)

		// ErrServerStopped just means Stop() landed before Serve(); not a failure.
		err := gs.Serve(lis)
		if err == nil || errors.Is(err, grpc.ErrServerStopped) || err == io.EOF {
			return
		}
		// This node can no longer accept inbound traffic, so it must not keep serving cluster
		// traffic as if it could. Reported to the owner rather than panicked: a panic here is on
		// this goroutine with no recover above it, so it killed the process outright and skipped
		// the ordered shutdown (drain actors, then release the etcd lease).
		x.Logger().Error("grpc Serve failed; the node can no longer accept inbound traffic",
			"listen", x.listenAddr, "err", err)
		if x.onFatal != nil {
			x.onFatal(fmt.Errorf("grpc serve on %q failed: %w", x.listenAddr, err))
		}
	}()
	x.Logger().Info("RpcService Started ...", "listen", x.listenAddr)
	return nil
}

func (x *RpcService) resolveAdvertiseAddr(listenPort string) (string, error) {
	if x.advertiseAddr == "" {
		return net.JoinHostPort(x.advertiseHost(), listenPort), nil
	}
	host, port, err := net.SplitHostPort(x.advertiseAddr)
	if err != nil {
		return "", fmt.Errorf("invalid advertise addr %q: %w", x.advertiseAddr, err)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = x.advertiseHost()
	}
	if port == "" {
		return "", fmt.Errorf("invalid advertise addr %q: missing port", x.advertiseAddr)
	}
	portNum, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return "", fmt.Errorf("invalid advertise addr %q: invalid port %q", x.advertiseAddr, port)
	}
	if portNum == 0 {
		port = listenPort
	} else {
		port = strconv.FormatUint(portNum, 10)
	}
	return net.JoinHostPort(host, port), nil
}

// advertiseHost picks the host peers are told to dial. A wildcard bind reports "[::]", which
// no peer can dial, so a reachable inner IP is substituted (loopback if there is none); an
// explicit host is advertised as given.
func (x *RpcService) advertiseHost() string {
	switch host, _, err := net.SplitHostPort(x.listenAddr); {
	case err != nil:
		// unreachable: net.Listen already accepted this string
	case host != "" && host != "0.0.0.0" && host != "::":
		return host
	}
	if innerIP := gonet.GetTopInnerIP(); innerIP != nil {
		return innerIP.String()
	}
	return "127.0.0.1"
}

func (x *RpcService) Stop() error {
	if x.gs != nil {
		defer func() {
			if x.workerDone != nil {
				<-x.workerDone
			}
		}()
		x.gs.Stop()
		x.gs = nil
		x.Logger().Info("RpcService Stopped ...")

	}
	return nil
}

func (x *RpcService) Addr() string {
	return x.addr
}

func (x *RpcService) Logger() *slog.Logger {
	return x.logger
}

func (x *RpcService) recvEnvelope(envelope *Envelope) {
	defer func() {
		if err := recover(); err != nil {
			x.Logger().Error("panic recover", "err", err, "stack", ghelper.StackTrace())
		}
	}()
	x.iRpcReceiver(envelope)
}
