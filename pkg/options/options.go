/*
Copyright 2022 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package options

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"fmt"
	"math"
	"math/big"
	"net"
	"net/url"
	"sync"
	"time"

	grpc_prometheus "github.com/grpc-ecosystem/go-grpc-middleware/providers/prometheus"
	grpc_retry "github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/retry"
	"github.com/kelseyhightower/envconfig"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"

	"chainguard.dev/go-grpc-kit/pkg/interceptors/clientid"
	kitmetrics "chainguard.dev/go-grpc-kit/pkg/metrics"
	"chainguard.dev/go-grpc-kit/pkg/trace"
	"github.com/chainguard-dev/clog"
)

type envStruct struct {
	EnableClientHandlingTimeHistogram      bool `envconfig:"ENABLE_CLIENT_HANDLING_TIME_HISTOGRAM" default:"true"`
	EnableClientStreamReceiveTimeHistogram bool `envconfig:"ENABLE_CLIENT_STREAM_RECEIVE_TIME_HISTOGRAM" default:"false"`
	EnableClientStreamSendTimeHistogram    bool `envconfig:"ENABLE_CLIENT_STREAM_SEND_TIME_HISTOGRAM" default:"false"`
	GrpcClientMaxRetry                     uint `envconfig:"GRPC_CLIENT_MAX_RETRY" default:"0"`
}

type initStuff struct {
	env           envStruct
	clientMetrics *grpc_prometheus.ClientMetrics
}

var (
	state = sync.OnceValue(func() initStuff {
		init := initStuff{}

		logger := clog.FromContext(context.Background())
		if err := envconfig.Process("", &init.env); err != nil {
			logger.Warn("Failed to process environment variables", "error", err)
		}

		init.clientMetrics = newClientMetrics(init.env)
		prometheus.MustRegister(init.clientMetrics)

		return init
	})
)

// newClientMetrics builds the client metrics with the histograms that env
// enables. It does not register them, so tests can call it more than once.
func newClientMetrics(env envStruct) *grpc_prometheus.ClientMetrics {
	hopt := grpc_prometheus.WithHistogramBuckets(
		[]float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1200, 2400, 3666},
	)

	cmOpts := []grpc_prometheus.ClientMetricsOption{}

	if env.EnableClientHandlingTimeHistogram {
		cmOpts = append(cmOpts, grpc_prometheus.WithClientHandlingTimeHistogram(hopt))
	}
	if env.EnableClientStreamReceiveTimeHistogram {
		cmOpts = append(cmOpts, grpc_prometheus.WithClientStreamRecvHistogram(hopt))
	}
	if env.EnableClientStreamSendTimeHistogram {
		cmOpts = append(cmOpts, grpc_prometheus.WithClientStreamSendHistogram(hopt))
	}

	return grpc_prometheus.NewClientMetrics(cmOpts...)
}

// ListenerForTest is to support bufnet in our testing.
var ListenerForTest DialableListener

type DialableListener interface {
	net.Listener

	Dial() (net.Conn, error)
}

var listenersForTest sync.Map

// Register a test listener and get a provided scheme.
func RegisterListenerForTest(listener DialableListener) string {
	for {
		val, err := rand.Int(rand.Reader, big.NewInt(int64(math.MaxInt64)))
		if err != nil {
			panic(err)
		}
		scheme := fmt.Sprintf("test%d", val.Int64())
		if _, conflicted := listenersForTest.LoadOrStore(scheme, listener); !conflicted {
			return scheme
		}
	}
}

// Unregister a test listener.
func UnregisterTestListener(scheme string) {
	listenersForTest.Delete(scheme)
}

func getTestListener(scheme string) (DialableListener, bool) {
	v, ok := listenersForTest.Load(scheme)
	if !ok {
		return nil, ok
	}
	return v.(DialableListener), true
}

// These are defined as global variables, so that folks can expose them as flags
// in their entrypoints, if they choose.
var (
	RecvMsgSize = 100 * 1024 * 1024 // 100MB
	SendMsgSize = 100 * 1024 * 1024 // 100MB
)

const (
	// keepaliveTime is how long a connection may be idle before the client
	// pings it, so a black-holed connection is noticed between RPCs.
	keepaliveTime = 30 * time.Second

	// keepaliveTimeout is how long the client waits for a ping ack before it
	// closes the connection and reconnects.
	keepaliveTimeout = 20 * time.Second

	// dialReadyTimeout is the default deadline DialReady waits for a transport
	// to reach a ready state.
	dialReadyTimeout = 30 * time.Second
)

// KeepaliveDialOption returns a dial option that pings an idle connection, so a
// transport that has silently stopped passing traffic is closed and redialled
// rather than holding the next RPC open until it times out. It pings even with
// no active RPCs (PermitWithoutStream), so the server must be configured with a
// matching keepalive.EnforcementPolicy (MinTime no greater than the ping
// interval, and PermitWithoutStream true). A server using gRPC's defaults
// rejects these pings with a GOAWAY, which is why this is offered as an opt-in
// option rather than folded into GRPCDialOptions.
func KeepaliveDialOption() grpc.DialOption {
	return grpc.WithKeepaliveParams(keepalive.ClientParameters{
		Time:                keepaliveTime,
		Timeout:             keepaliveTimeout,
		PermitWithoutStream: true,
	})
}

// ClientOptions wraps GRPCDialOptions as google.golang.org/api/option.ClientOption
// for use with Google API clients.
func ClientOptions() []option.ClientOption {
	do := GRPCDialOptions()
	cos := make([]option.ClientOption, 0, len(do))

	for _, o := range do {
		cos = append(cos, option.WithGRPCDialOption(o))
	}
	return cos
}

// LoopbackDialOptions returns a minimal set of dial options suitable for
// grpc-gateway loopback connections. It includes the clientid interceptor
// (so the server sees who originated the REST call) but omits client-side
// Prometheus metrics, OTEL tracing, and retries which would double-count
// or create noisy self-referential telemetry.
func LoopbackDialOptions() []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithChainUnaryInterceptor(clientid.UnaryClientInterceptor()),
		grpc.WithChainStreamInterceptor(clientid.StreamClientInterceptor()),
	}
}

// GRPCDialOptions returns the standard set of gRPC dial options for production
// use, including OTEL tracing, Prometheus client metrics, client identity
// propagation, and retry support. That retry, enabled by GRPC_CLIENT_MAX_RETRY,
// covers every method on the connection, while IdempotentRetryDialOptions
// retries only the methods a service's proto marks safe to repeat.
func GRPCDialOptions() []grpc.DialOption {
	retryOpts := []grpc_retry.CallOption{
		grpc_retry.WithBackoff(grpc_retry.BackoffExponential(100 * time.Millisecond)),
		grpc_retry.WithMax(state().env.GrpcClientMaxRetry),
	}

	return []grpc.DialOption{
		grpc.WithStatsHandler(otelgrpc.NewClientHandler()),
		grpc.WithStatsHandler(kitmetrics.ClientStatsHandler()),
		grpc.WithStatsHandler(trace.PreserveTraceParentHandler),
		grpc.WithChainUnaryInterceptor(clientid.UnaryClientInterceptor(), state().clientMetrics.UnaryClientInterceptor(), grpc_retry.UnaryClientInterceptor(retryOpts...)),
		grpc.WithChainStreamInterceptor(clientid.StreamClientInterceptor(), state().clientMetrics.StreamClientInterceptor(), grpc_retry.StreamClientInterceptor(retryOpts...)),
	}
}

func grpcCallOptions() []grpc.CallOption {
	return []grpc.CallOption{
		grpc.WaitForReady(true),
		grpc.MaxCallRecvMsgSize(RecvMsgSize),
		grpc.MaxCallSendMsgSize(SendMsgSize),
	}
}

// GRPCOptions returns a target address and dial options appropriate for the
// given URL scheme (http, https, unix, bufnet, or registered test listeners).
func GRPCOptions(delegate url.URL) (string, []grpc.DialOption) {
	switch delegate.Scheme {
	case "http":
		port := "80"
		// Explicit port from the user signifies we should override the scheme-based defaults.
		if delegate.Port() != "" {
			port = delegate.Port()
		}
		return net.JoinHostPort(delegate.Hostname(), port), append(GRPCDialOptions(), []grpc.DialOption{
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithDefaultCallOptions(
				grpcCallOptions()...,
			)}...)
	case "https":
		port := "443"
		// Explicit port from the user signifies we should override the scheme-based defaults.
		if delegate.Port() != "" {
			port = delegate.Port()
		}
		return net.JoinHostPort(delegate.Hostname(), port), append(GRPCDialOptions(), []grpc.DialOption{
			grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
				MinVersion: tls.VersionTLS12,
			})),
			grpc.WithDefaultCallOptions(
				grpcCallOptions()...,
			)}...)

	case "unix": // Local Unix domain socket, e.g. unix:///path/to/sock.
		return delegate.String(), append(GRPCDialOptions(), []grpc.DialOption{
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithDefaultCallOptions(
				grpcCallOptions()...,
			)}...)

	case "bufnet": // This is to support testing, it will not pass webhook validation.
		return "bufnet", []grpc.DialOption{
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
				return ListenerForTest.Dial()
			}),
		}

	default:
		listener, ok := getTestListener(delegate.Scheme)
		if !ok {
			panic("unreachable for valid delegates.")
		}
		return delegate.Scheme, []grpc.DialOption{
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
				return listener.Dial()
			}),
		}
	}
}

// DialReady opens a gRPC client connection to the target described by delegate
// and blocks until its transport reaches a ready state, within timeout. A
// timeout of zero applies the default deadline. The dial options for the
// target's scheme (from GRPCOptions) are applied first, then opts. A target
// that cannot be reached fails here rather than hanging the first RPC; the
// returned connection is closed on failure.
func DialReady(ctx context.Context, delegate url.URL, timeout time.Duration, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
	if timeout <= 0 {
		timeout = dialReadyTimeout
	}

	target, dialOpts := GRPCOptions(delegate)

	conn, err := grpc.NewClient(target, append(dialOpts, opts...)...)
	if err != nil {
		return nil, err
	}

	conn.Connect()

	deadline, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		state := conn.GetState()
		if state == connectivity.Ready {
			return conn, nil
		}

		if !conn.WaitForStateChange(deadline, state) {
			conn.Close()
			return nil, fmt.Errorf("connect to %s: not ready within %s (last state %q): %w", target, timeout, state, deadline.Err())
		}
	}
}
