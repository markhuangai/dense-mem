package serverapp

import (
	"bufio"
	"bytes"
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
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/tools/registry"
	"github.com/markhuangai/dense-mem/internal/transfer"
)

func TestTransportCompositionPreservesRouteAndUserHookOrder(t *testing.T) {
	backend, err := buildInMemoryBackend(config.Config{SSEMaxConcurrentStreams: 2})
	if err != nil {
		t.Fatalf("build in-memory backend: %v", err)
	}
	var routeRegistered bool
	var mcpPresentDuringRegister bool
	var userHooks []string
	var postAuthHooks []string
	markHook := func(marker string) echo.MiddlewareFunc {
		return func(next echo.HandlerFunc) echo.HandlerFunc {
			return func(c *echo.Context) error {
				userHooks = append(userHooks, marker)
				return next(c)
			}
		}
	}
	markPostAuthHook := func(marker string) echo.MiddlewareFunc {
		return func(next echo.HandlerFunc) echo.HandlerFunc {
			return func(c *echo.Context) error {
				postAuthHooks = append(postAuthHooks, marker)
				return next(c)
			}
		}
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
	composition, err := buildTransportComposition(transportCompositionInputs{
		cfg:                      config.Config{},
		pgDB:                     &postgres.DB{},
		backend:                  backend,
		logger:                   observability.New(slog.LevelInfo),
		credentialLookupPrefixes: crypto.GetLookupPrefixes,
		toolRegistry:             registry.New(),
		directoryIdentity:        accessservice.NewDirectoryIdentityService(nil, accessservice.DirectoryIdentityConfig{}),
		credentialRepo:           transportCredentialRepository{credential: credential},
		credentialVerifier:       transportCredentialVerifier{},
		teamService:              transportTeamService{team: &domain.Team{ID: teamID, Name: "transport-test"}},
		options: RuntimeOptions{
			DisableControlPortal: true,
			RegisterRoutes: func(runtime RuntimeContext) error {
				routeRegistered = true
				for _, route := range runtime.Echo.Router().Routes() {
					if route.Path == "/mcp" {
						mcpPresentDuringRegister = true
					}
				}
				runtime.Echo.GET("/registered-before-protected", func(*echo.Context) error { return nil })
				return nil
			},
			PostAuthMiddleware:   []echo.MiddlewareFunc{markPostAuthHook("post-auth-1"), markPostAuthHook("post-auth-2")},
			UserPortalMiddleware: []echo.MiddlewareFunc{markHook("user-1"), markHook("user-2")},
		},
	})
	if err != nil {
		t.Fatalf("build transport composition: %v", err)
	}
	if !routeRegistered {
		t.Fatal("RegisterRoutes hook was not called")
	}

	routes := composition.e.Router().Routes()
	mcpRegistered := false
	sessionRegistered := false
	for _, route := range routes {
		if route.Path == "/mcp" && route.Method == http.MethodPost {
			mcpRegistered = true
		}
		if route.Path == "/ui/api/session" && route.Method == http.MethodGet {
			sessionRegistered = true
		}
	}
	if mcpPresentDuringRegister || !mcpRegistered {
		t.Fatalf("protected route registration order: present during callback=%t registered afterward=%t", mcpPresentDuringRegister, mcpRegistered)
	}
	if !sessionRegistered {
		t.Fatal("user portal session route was not registered")
	}

	postAuthRequest := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	postAuthRequest.Header.Set("Authorization", "Bearer dm_live_transport-test-key-1234567890")
	postAuthRequest.Header.Set("MCP-Protocol-Version", "2025-06-18")
	postAuthRequest.Header.Set("Accept", "application/json")
	composition.e.ServeHTTP(httptest.NewRecorder(), postAuthRequest)
	if got, want := postAuthHooks, []string{"post-auth-1", "post-auth-2"}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("post-auth middleware order = %v; want %v", got, want)
	}

	request := httptest.NewRequest(http.MethodGet, "/ui/api/session", nil)
	composition.e.ServeHTTP(httptest.NewRecorder(), request)
	if got, want := userHooks, []string{"user-1", "user-2"}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("user middleware order = %v; want %v", got, want)
	}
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
			composition, err := buildTransportComposition(transportCompositionInputs{
				cfg: cfg, pgDB: &postgres.DB{}, backend: backend, logger: observability.New(slog.LevelError),
				credentialLookupPrefixes: crypto.GetLookupPrefixes, toolRegistry: reg,
				directoryIdentity: accessservice.NewDirectoryIdentityService(nil, accessservice.DirectoryIdentityConfig{}),
				credentialRepo:    transportCredentialRepository{credential: credential}, credentialVerifier: transportCredentialVerifier{},
				teamService: transportTeamService{team: &domain.Team{ID: teamID, Name: "heartbeat-test"}},
				options:     RuntimeOptions{DisableControlPortal: true},
			})
			require.NoError(t, err)
			serverConn, clientConn := net.Pipe()
			listener := &transportPipeListener{connection: serverConn, closed: make(chan struct{})}
			server := &http.Server{Handler: composition.e}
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

func TestTeamTransferRouteAbsentWhenControlPortalDisabled(t *testing.T) {
	cfg := config.Config{SSEMaxConcurrentStreams: 2}
	backend, err := buildInMemoryBackend(cfg)
	require.NoError(t, err)
	team := uuid.New()
	credential := &domain.Credential{ID: uuid.New(), ActorIdentityID: uuid.New(), MembershipID: uuid.New(), OwnerID: uuid.New(), TeamID: team, Scopes: []string{"read"}, Role: "member"}
	composition, err := buildTransportComposition(transportCompositionInputs{
		cfg: cfg, pgDB: &postgres.DB{}, backend: backend, logger: observability.New(slog.LevelError),
		credentialLookupPrefixes: crypto.GetLookupPrefixes, toolRegistry: registry.New(),
		directoryIdentity: accessservice.NewDirectoryIdentityService(nil, accessservice.DirectoryIdentityConfig{}),
		credentialRepo:    transportCredentialRepository{credential: credential}, credentialVerifier: transportCredentialVerifier{},
		teamService:  transportTeamService{team: &domain.Team{ID: team, Name: "transfer route admission"}},
		teamTransfer: &transfer.Service{}, options: RuntimeOptions{DisableControlPortal: true},
	})
	require.NoError(t, err)
	for _, route := range composition.e.Router().Routes() {
		require.False(t, route.Path == transfer.Route && route.Method == http.MethodPost, "demo/control-disabled composition must omit the peer route")
	}
}
