package ingest

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	v1 "github.com/argusxdr/argus/gen/go/argus/v1"
	"github.com/argusxdr/argus/internal/auth"
)

// withKey returns the request as auth.APIKeyMiddleware passes it on for a key of
// the app.
func withKey(r *http.Request, app string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), auth.APIKeyContextKey, &auth.APIKey{AppID: app}))
}

// fakeKeys is an auth.ApiKeyStore with the keys in it. Whatever changes keys panics.
type fakeKeys struct {
	auth.ApiKeyStore
	mu   sync.Mutex
	keys map[string]auth.APIKey // by the key itself
	err  error
}

func (f *fakeKeys) GetByHash(_ context.Context, hash string) (*auth.APIKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for raw, k := range f.keys {
		if auth.HashAPIKey(raw) == hash {
			return &k, f.err
		}
	}
	return nil, f.err
}

func (*fakeKeys) TouchLastUsed(context.Context, uuid.UUID, time.Time) error { return nil }

// change changes what the store finds from now on.
func (f *fakeKeys) change(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func newFakeKeys() *fakeKeys {
	past := time.Now().Add(-time.Hour)
	return &fakeKeys{keys: map[string]auth.APIKey{
		"key-a":   {AppID: "app-a", Scopes: []string{auth.ScopeSignalsWrite}},
		"reader":  {AppID: "app-a", Scopes: []string{auth.ScopeSignalsRead}},
		"none":    {AppID: "app-a"},
		"revoked": {AppID: "app-a", Scopes: auth.ValidScopes, RevokedAt: &past},
		"expired": {AppID: "app-a", Scopes: auth.ValidScopes, ExpiresAt: &past},
	}}
}

// grpcClient returns a client of a real server with the interceptor.
func grpcClient(t *testing.T, keys auth.ApiKeyStore, queue *Queue, recheck time.Duration) v1.IngestServiceClient {
	t.Helper()
	srv := grpc.NewServer(grpc.StreamInterceptor(grpcKeyInterceptor(keys, recheck, nil)))
	v1.RegisterIngestServiceServer(srv, NewGRPCReceiver(queue, nil, nil))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return v1.NewIngestServiceClient(conn)
}

func openStream(t *testing.T, client v1.IngestServiceClient, header ...string) v1.IngestService_StreamSignalsClient {
	t.Helper()
	stream, err := client.StreamSignals(metadata.AppendToOutgoingContext(t.Context(), header...))
	require.NoError(t, err)
	return stream
}

func namedSignal(id, app string) *v1.ArgusSignal {
	return &v1.ArgusSignal{SignalId: id, TraceId: "t", Source: &v1.Source{AppId: app}}
}

func TestGRPC_NeedsAKeyThatMayWrite(t *testing.T) {
	keys, queue := newFakeKeys(), NewQueue(10, nil)
	client := grpcClient(t, keys, queue, time.Hour)
	refused := func(want codes.Code, header ...string) {
		t.Helper()
		stream := openStream(t, client, header...)
		_ = stream.Send(namedSignal("s", "app-a"))
		_, err := stream.CloseAndRecv()
		assert.Equal(t, want, status.Code(err), "%v: %v", header, err)
	}
	refused(codes.Unauthenticated)
	refused(codes.Unauthenticated, "authorization", "Basic key-a")
	refused(codes.Unauthenticated, "authorization", "Bearer ")
	for key, want := range map[string]codes.Code{
		"unknown": codes.Unauthenticated, "revoked": codes.Unauthenticated, "expired": codes.Unauthenticated,
		"reader": codes.PermissionDenied, "none": codes.PermissionDenied,
	} {
		refused(want, "authorization", "Bearer "+key)
	}
	keys.change(func() { keys.err = errors.New("dial tcp 10.1.2.3: refused") })
	stream := openStream(t, client, "authorization", "Bearer key-a")
	_, err := stream.CloseAndRecv()
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.NotContains(t, err.Error(), "10.1.2.3")
	assert.Zero(t, queue.Depth())
}

func TestGRPC_MismatchEndsTheStream(t *testing.T) {
	for name, other := range map[string]string{"another app": "app-b", "letter case": "App-a", "spaces": " app-a "} {
		t.Run(name, func(t *testing.T) {
			queue := NewQueue(10, nil)
			stream := openStream(t, grpcClient(t, newFakeKeys(), queue, time.Hour), "authorization", "Bearer key-a")
			for _, sig := range []*v1.ArgusSignal{namedSignal("1", "app-a"), namedSignal("2", ""), {SignalId: "3", TraceId: "t"},
				namedSignal("4", other), namedSignal("5", "app-a")} {
				if stream.Send(sig) != nil {
					break // the server has ended the stream already
				}
			}
			_, err := stream.CloseAndRecv()
			assert.Equal(t, codes.PermissionDenied, status.Code(err))
			assert.ErrorContains(t, err, `belongs to app "app-a"`)
			assert.ErrorContains(t, err, "3 signals were accepted")
			assert.NotContains(t, err.Error(), "app-b")
			require.Equal(t, 3, queue.Depth())
			for range 3 {
				sig, err := queue.Dequeue(t.Context())
				require.NoError(t, err)
				assert.Equal(t, "app-a", sig.GetSource().GetAppId())
			}
		})
	}
}

// A stream can stay open for days.
func TestGRPC_KeyStopsWorkingOnAnOpenStream(t *testing.T) {
	assert.LessOrEqual(t, apiKeyRecheck, 30*time.Second)
	for name, tc := range map[string]struct {
		change func(*fakeKeys)
		want   codes.Code
	}{
		"revoked":           {func(k *fakeKeys) { delete(k.keys, "key-a") }, codes.Unauthenticated},
		"scope lost":        {func(k *fakeKeys) { k.keys["key-a"] = k.keys["reader"] }, codes.PermissionDenied},
		"cannot be checked": {func(k *fakeKeys) { k.err = errors.New("gone") }, codes.Unavailable},
		"still good":        {func(*fakeKeys) {}, codes.OK},
	} {
		t.Run(name, func(t *testing.T) {
			keys, queue := newFakeKeys(), NewQueue(10, nil)
			stream := openStream(t, grpcClient(t, keys, queue, 0), "authorization", "Bearer key-a")
			require.NoError(t, stream.Send(namedSignal("1", "app-a")))
			require.Eventually(t, func() bool { return queue.Depth() == 1 }, 10*time.Second, time.Millisecond)

			keys.change(func() { tc.change(keys) })
			_ = stream.Send(namedSignal("2", "app-a"))
			_, err := stream.CloseAndRecv()
			assert.Equal(t, tc.want, status.Code(err), "%v", err)
			if tc.want == codes.OK {
				assert.Equal(t, 2, queue.Depth())
				return
			}
			assert.ErrorContains(t, err, "1 signals were accepted")
			assert.Equal(t, 1, queue.Depth())
		})
	}
}
