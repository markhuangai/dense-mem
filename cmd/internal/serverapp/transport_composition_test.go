package serverapp

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/domain"
	densehttp "github.com/markhuangai/dense-mem/internal/http"
	"github.com/markhuangai/dense-mem/internal/observability"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/tools/registry"
)

func TestTransportCompositionRegistersAuthenticatedRoutes(t *testing.T) {
	backend, err := buildInMemoryBackend(config.Config{SSEMaxConcurrentStreams: 2})
	if err != nil {
		t.Fatalf("build in-memory backend: %v", err)
	}
	teamID := uuid.New()
	credential := &domain.Credential{
		ID:              uuid.New(),
		ActorIdentityID: uuid.New(),
		MembershipID:    uuid.New(),
		OwnerID:         uuid.New(),
		TeamID:          teamID,
		KeyPrefix:       "dm_live_transport-test",
		Scopes:          []string{"read", "write"},
		Role:            "manager",
	}
	e, err := buildPublicServer(transportCompositionInputs{
		cfg:                      config.Config{},
		backend:                  backend,
		logger:                   observability.New(slog.LevelInfo),
		credentialLookupPrefixes: crypto.GetLookupPrefixes,
		toolRegistry:             registry.New(),
		directoryIdentity:        accessservice.NewDirectoryIdentityService(nil, accessservice.DirectoryIdentityConfig{}),
		credentialRepo:           transportCredentialRepository{credential: credential},
		credentialVerifier:       transportCredentialVerifier{},
		teamService:              transportTeamService{team: &domain.Team{ID: teamID, Name: "transport-test"}},
	}, densehttp.HealthConfig{})
	require.NoError(t, err)
	routes := e.Router().Routes()
	mcpRegistered := false
	sessionRegistered := false
	for _, route := range routes {
		require.False(t, route.Method == http.MethodGet && route.Path == "/")
		require.False(t, route.Method == http.MethodPost && route.Path == "/ui/api/demo/session")
		if route.Path == "/mcp" && route.Method == http.MethodPost {
			mcpRegistered = true
		}
		if route.Path == "/ui/api/session" && route.Method == http.MethodGet {
			sessionRegistered = true
		}
	}
	require.True(t, mcpRegistered)
	require.True(t, sessionRegistered)
	landing := httptest.NewRecorder()
	e.ServeHTTP(landing, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Equal(t, http.StatusNotFound, landing.Code)
	require.Empty(t, landing.Header().Values("Set-Cookie"))

	// The portal authenticates its catch-all before returning a missing route.
	session := httptest.NewRecorder()
	e.ServeHTTP(session, httptest.NewRequest(http.MethodPost, "/ui/api/demo/session", nil))
	require.Equal(t, http.StatusUnauthorized, session.Code)
	require.Contains(t, session.Body.String(), `"code":"AUTH_MISSING"`)
	require.Empty(t, session.Header().Values("Set-Cookie"))
}

type transportCredentialRepository struct {
	accessservice.CredentialStore
	credential *domain.Credential
}

func (r transportCredentialRepository) GetActiveByPrefix(context.Context, string) (*domain.Credential, error) {
	return r.credential, nil
}

type transportCredentialVerifier struct{}

func (transportCredentialVerifier) Verify(context.Context, string, string) (bool, error) {
	return true, nil
}

type transportTeamService struct {
	accessservice.TeamService
	team *domain.Team
}

func (s transportTeamService) GetByID(context.Context, uuid.UUID) (*domain.Team, error) {
	return s.team, nil
}

var _ crypto.CredentialVerifier = transportCredentialVerifier{}

func TestTransportCompositionWiresPostHeartbeat(t *testing.T) {
	for _, heartbeatSeconds := range []int{30, 1} {
		t.Run(fmt.Sprint(heartbeatSeconds), func(t *testing.T) {
			cfg := config.Config{RateLimitPerMinute: 100, SSEHeartbeatSeconds: heartbeatSeconds, SSEMaxDurationSeconds: 10, SSEMaxConcurrentStreams: 1}
			backend, err := buildInMemoryBackend(cfg)
			require.NoError(t, err)
			teamID := uuid.New()
			credential := &domain.Credential{ID: uuid.New(), ActorIdentityID: uuid.New(), MembershipID: uuid.New(), OwnerID: uuid.New(),
				TeamID: teamID, KeyPrefix: "dm_live_transport-test", Scopes: []string{"read"}, Role: "manager"}
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			entered := make(chan struct{})
			reg := registry.New()
			active, err := registry.BuildActive(registry.Dependencies{})
			require.NoError(t, err)
			tool, ok := active.Get(registry.ToolRecallMemory)
			require.True(t, ok)
			tool.Invoke = func(ctx context.Context, _ string, _ map[string]any) (map[string]any, error) {
				close(entered)
				select {
				case <-release:
					return map[string]any{"completed": true}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			require.NoError(t, reg.Register(tool))
			e, err := buildPublicServer(transportCompositionInputs{
				cfg: cfg, backend: backend, logger: observability.New(slog.LevelError),
				credentialLookupPrefixes: crypto.GetLookupPrefixes, toolRegistry: reg,
				directoryIdentity: accessservice.NewDirectoryIdentityService(nil, accessservice.DirectoryIdentityConfig{}),
				credentialRepo:    transportCredentialRepository{credential: credential}, credentialVerifier: transportCredentialVerifier{},
				teamService: transportTeamService{team: &domain.Team{ID: teamID, Name: "heartbeat-test"}},
			}, densehttp.HealthConfig{})
			require.NoError(t, err)
			serverConn, clientConn := net.Pipe()
			listener := &transportPipeListener{connection: serverConn, closed: make(chan struct{})}
			server := &http.Server{Handler: e}
			serveDone := make(chan struct{})
			go func() { defer close(serveDone); _ = server.Serve(listener) }()
			t.Cleanup(func() {
				unblock()
				_ = clientConn.Close()
				_ = server.Close()
				select {
				case <-serveDone:
				case <-time.After(time.Second):
					t.Error("composed HTTP server did not stop")
				}
			})
			require.NoError(t, clientConn.SetDeadline(time.Now().Add(4*time.Second)))
			request, err := http.NewRequest(http.MethodPost, "http://pipe/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"recall_memory","arguments":{"query":"wait"}}}`))
			require.NoError(t, err)
			request.Header.Set("Authorization", "Bearer dm_live_transport-test-key-1234567890")
			request.Header.Set("MCP-Protocol-Version", "2025-06-18")
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Accept", "text/event-stream")
			require.NoError(t, request.Write(clientConn))
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("authenticated composed route did not invoke the tool")
			}
			if heartbeatSeconds == 30 {
				require.NoError(t, clientConn.SetReadDeadline(time.Now().Add(150*time.Millisecond)))
				var first [1]byte
				n, err := clientConn.Read(first[:])
				require.Zero(t, n)
				var timeout net.Error
				require.ErrorAs(t, err, &timeout)
				require.True(t, timeout.Timeout(), "the validated 30-second config default must not emit a premature heartbeat")
				require.NoError(t, clientConn.SetReadDeadline(time.Now().Add(4*time.Second)))
				unblock()
			}
			response, err := http.ReadResponse(bufio.NewReader(clientConn), request)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, response.StatusCode)
			require.Contains(t, response.Header.Get("Content-Type"), "text/event-stream")
			reader := bufio.NewReader(response.Body)
			if heartbeatSeconds == 1 {
				comment, err := reader.ReadString('\n')
				require.NoError(t, err)
				require.Equal(t, ":\n", comment)
				terminator, err := reader.ReadString('\n')
				require.NoError(t, err)
				require.Equal(t, "\n", terminator)
				unblock()
			}
			body, err := io.ReadAll(reader)
			require.NoError(t, err)
			require.Equal(t, 1, strings.Count(string(body), "event: message"))
			require.Contains(t, string(body), `"completed":true`)
			require.Contains(t, string(body), `"id":1`)
		})
	}
}

type transportPipeListener struct {
	connection net.Conn
	closed     chan struct{}
	once       sync.Once
}

func (l *transportPipeListener) Accept() (net.Conn, error) {
	if l.connection != nil {
		conn := l.connection
		l.connection = nil
		return conn, nil
	}
	<-l.closed
	return nil, net.ErrClosed
}
func (l *transportPipeListener) Close() error { l.once.Do(func() { close(l.closed) }); return nil }
func (l *transportPipeListener) Addr() net.Addr {
	return &net.UnixAddr{Name: "heartbeat-pipe", Net: "unix"}
}
