/*
Package judge is the backend's side of the judge integration: the gRPC client
for the judge's JudgeService, the event stream (consumption, fan-out and
persistence) and the sweeper that settles commits the judge never finished.
*/
package judge

import (
	"context"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"

	judgev1 "github.com/runcodes-icmc/runcodes/proto/judge/v1"

	"github.com/runcodes-icmc/runcodes/config"
)

const (
	// readyTimeout bounds the readiness probe, which gates every submission and
	// runs from the backend's own readiness endpoint.
	readyTimeout = 2 * time.Second
)

// The connection is process-wide: a gRPC ClientConn multiplexes concurrent
// calls and reconnects on its own, so there is one per backend, not one per
// submission or per stream.
var (
	connMu sync.Mutex
	conn   *grpc.ClientConn
)

/*
client returns the shared judge client, creating the connection on first use.

grpc.NewClient is lazy: it validates the target and resolver configuration but
does not connect. A judge that is down therefore surfaces as a failed RPC
(Unavailable) instead of a startup error, which matches the HTTP client the
backend used before: a judge outage degrades submissions, not the API.
*/
func client() (judgev1.JudgeServiceClient, error) {
	connMu.Lock()
	defer connMu.Unlock()

	if conn != nil {
		return judgev1.NewJudgeServiceClient(conn), nil
	}

	judgeConfig := config.Get().Judge

	options := []grpc.DialOption{
		// The judge API is plaintext on a loopback or private network, exactly
		// like the HTTP API before it; the shared token authenticates callers.
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStatsHandler(otelgrpc.NewClientHandler()),
		grpc.WithDefaultCallOptions(
			grpc.MaxCallRecvMsgSize(judgev1.MaxMessageBytes),
			grpc.MaxCallSendMsgSize(judgev1.MaxMessageBytes),
		),
		// Streams are long-lived and mostly idle between events; keepalive
		// notices a peer that vanished without closing the stream.
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:    2 * time.Minute,
			Timeout: 20 * time.Second,
		}),
	}

	// Attach the shared token to every RPC as "authorization: Bearer <token>",
	// the same metadata the judge's interceptor checks. An unset token is left
	// off entirely so the judge reports its own fail-closed configuration error.
	if judgeConfig.Token != "" {
		options = append(options, grpc.WithPerRPCCredentials(tokenAuth{
			token: judgeConfig.Token,
		}))
	}

	connection, err := grpc.NewClient(judgeConfig.Addr, options...)
	if err != nil {
		return nil, fmt.Errorf("creating judge gRPC client: %w", err)
	}

	conn = connection

	return judgev1.NewJudgeServiceClient(connection), nil
}

// closeClient releases the shared judge connection. It is used by tests to
// reset the client between cases; the process itself keeps one connection for
// its lifetime, so there is no shutdown path to call it from.
func closeClient() {
	connMu.Lock()
	defer connMu.Unlock()

	if conn == nil {
		return
	}

	_ = conn.Close()
	conn = nil
}

// tokenAuth attaches the judge's shared bearer token to every RPC. The transport
// is plaintext on a private network, so it does not require TLS; the judge
// compares the token in constant time.
type tokenAuth struct {
	token string
}

func (t tokenAuth) GetRequestMetadata(
	context.Context, ...string,
) (map[string]string, error) {
	return map[string]string{
		"authorization": "Bearer " + t.token,
	}, nil
}

func (tokenAuth) RequireTransportSecurity() bool { return false }

/*
Ready checks the judge's readiness RPC (podman + postgres reachable). The
backend calls it before registering a submission.
*/
func Ready(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()

	judgeClient, err := client()
	if err != nil {
		return err
	}

	if _, err := judgeClient.Ready(ctx, &judgev1.ReadyRequest{}); err != nil {
		return fmt.Errorf("judge readiness check failed: %w", err)
	}

	return nil
}

/*
Wake nudges the judge to process a commit. It is idempotent.
*/
func Wake(ctx context.Context, commitID int64) error {
	judgeClient, err := client()
	if err != nil {
		return err
	}

	if _, err := judgeClient.Wake(ctx, &judgev1.WakeRequest{
		CommitId: commitID,
	}); err != nil {
		return fmt.Errorf("waking judge: %w", err)
	}

	return nil
}

/*
openEvents opens the judge event stream for a commit, resuming after "from" when
it is greater than zero. The judge replays the frames it still retains and then
streams live ones until the commit finishes.
*/
func openEvents(
	ctx context.Context, commitID int64, from int64,
) (judgev1.JudgeService_EventsClient, error) {
	judgeClient, err := client()
	if err != nil {
		return nil, err
	}

	stream, err := judgeClient.Events(ctx, &judgev1.EventsRequest{
		CommitId: commitID,
		FromSeq:  from,
	})
	if err != nil {
		return nil, fmt.Errorf("connecting to judge events stream: %w", err)
	}

	return stream, nil
}
