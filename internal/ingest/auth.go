package ingest

import (
	"context"
	"errors"
	"strings"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/argusxdr/argus/internal/auth"
)

// apiKeyRecheck is how old the last check of a stream's key may be when a signal
// arrives. A stream can stay open for days, and a key that is revoked, or whose
// owner is removed, has to stop working on it too.
const apiKeyRecheck = 30 * time.Second

// extractBearerToken extracts the bearer token from an Authorization header.
// Expected format: "Bearer {key}"
func extractBearerToken(authHeader string) string {
	parts := strings.SplitN(authHeader, " ", 2)
	if len(parts) != 2 || parts[0] != "Bearer" {
		return ""
	}
	return parts[1]
}

// GRPCKeyInterceptor lets in streams with an API key that may send signals, in the
// metadata "authorization: Bearer {key}". It is what auth.APIKeyMiddleware is for
// HTTP: the same lookup and scope, and the key ends up in the context.
func GRPCKeyInterceptor(keys auth.ApiKeyStore, log *zap.Logger) grpc.StreamServerInterceptor {
	return grpcKeyInterceptor(keys, apiKeyRecheck, log)
}

func grpcKeyInterceptor(keys auth.ApiKeyStore, recheck time.Duration, log *zap.Logger) grpc.StreamServerInterceptor {
	if log == nil {
		log = zap.NewNop()
	}
	return func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		md, _ := metadata.FromIncomingContext(ss.Context())
		header := md.Get("authorization")
		if len(header) == 0 || extractBearerToken(header[0]) == "" {
			return status.Error(codes.Unauthenticated, "missing api key")
		}
		s := &keyedStream{ServerStream: ss, keys: keys, rawKey: extractBearerToken(header[0]), recheck: recheck, log: log}
		key, err := s.check()
		if err != nil {
			return err
		}
		s.ctx = context.WithValue(ss.Context(), auth.APIKeyContextKey, key)
		return handler(srv, s)
	}
}

// keyedStream is a stream that ends when its API key no longer works.
type keyedStream struct {
	grpc.ServerStream
	ctx     context.Context
	keys    auth.ApiKeyStore
	rawKey  string
	recheck time.Duration
	checked time.Time
	log     *zap.Logger
}

func (s *keyedStream) Context() context.Context { return s.ctx }

// RecvMsg returns an error instead of the message if the key has stopped working.
func (s *keyedStream) RecvMsg(m any) error {
	if err := s.ServerStream.RecvMsg(m); err != nil {
		return err
	}
	if time.Since(s.checked) < s.recheck {
		return nil
	}
	_, err := s.check()
	return err
}

// check looks the key up. Its errors are for the client.
func (s *keyedStream) check() (*auth.APIKey, error) {
	began := time.Now()
	key, err := auth.ValidateAPIKey(s.ServerStream.Context(), s.keys, s.rawKey)
	switch {
	case errors.Is(err, auth.ErrAuthUnavailable):
		s.log.Error("API key could not be checked", zap.Error(err))
		return nil, status.Error(codes.Unavailable, "service unavailable")
	case err != nil:
		return nil, status.Error(codes.Unauthenticated, "invalid api key")
	case !key.HasScope(auth.ScopeSignalsWrite):
		return nil, status.Error(codes.PermissionDenied, "insufficient scope")
	}
	s.checked = began
	return key, nil
}
