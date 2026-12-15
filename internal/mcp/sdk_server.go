package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	sdkjsonrpc "github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/operations"
	"github.com/markhuangai/dense-mem/internal/tools/registry"
)

// The SDK treats every stateless POST as a session, so its routine lifecycle belongs at debug level.
type sdkLifecycleLogHandler struct {
	delegate slog.Handler
	group    string
}

func (h sdkLifecycleLogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.delegate.Enabled(ctx, level)
}

func (h sdkLifecycleLogHandler) Handle(ctx context.Context, record slog.Record) error {
	level := record.Level
	if level == slog.LevelInfo {
		switch record.Message {
		case "server connecting", "server session connected", "session initialized", "server session disconnected":
			level = slog.LevelDebug
			ctx = observability.WithSinkSuppressed(ctx)
		}
	}
	if !h.delegate.Enabled(ctx, level) {
		return nil
	}
	clean := slog.NewRecord(record.Time, level, sdkMessageClass(record.Message), record.PC)
	record.Attrs(func(attr slog.Attr) bool {
		if attr := h.logAttr(attr); attr.Key != "" {
			clean.AddAttrs(attr)
		}
		return true
	})
	return h.delegate.Handle(ctx, clean)
}

func (h sdkLifecycleLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clean := make([]slog.Attr, 0, len(attrs))
	for _, attr := range attrs {
		if attr := h.logAttr(attr); attr.Key != "" {
			clean = append(clean, attr)
		}
	}
	h.delegate = h.delegate.WithAttrs(clean)
	return h
}

func (h sdkLifecycleLogHandler) WithGroup(name string) slog.Handler {
	name = strings.TrimSpace(name)
	if name == "" {
		return h
	}
	if h.group != "" {
		h.group += "."
	}
	h.group += name
	return h
}

func newSDKLogger(delegate *slog.Logger) *slog.Logger {
	if delegate == nil {
		return slog.New(slog.DiscardHandler)
	}
	return slog.New(sdkLifecycleLogHandler{delegate: delegate.Handler()})
}

func sdkMessageClass(message string) string {
	switch message {
	case "server connecting", "server session connected", "session initialized", "server session disconnected",
		"resource updated notification sent", "resource subscribed", "resource unsubscribed", "server run start", "server session ended":
		return message
	default:
		return "mcp_sdk_event"
	}
}

func (h sdkLifecycleLogHandler) logAttr(attr slog.Attr) slog.Attr {
	switch attr.Key {
	case "session_id":
		if h.group != "" {
			// Qualify SDK fields without nesting the root logger's trusted request context.
			attr.Key = h.group + "." + attr.Key
		}
		return attr
	case "error":
		return slog.String("error", "mcp SDK operation failed")
	default:
		return slog.Attr{}
	}
}

func (s *Server) writeSDKToolOutcome(ctx context.Context, name string, duration time.Duration, outcome string, result *sdkmcp.CallToolResult, err error) {
	if s.logger == nil {
		return
	}
	attrs := []slog.Attr{
		slog.String("tool", name),
		slog.String("application_outcome", outcome),
		slog.Int64("duration_ms", duration.Milliseconds()),
	}
	if result != nil {
		attrs = appendSDKApplicationRefs(attrs, result.StructuredContent)
	}
	logCtx := context.Background()
	if ctx != nil {
		logCtx = context.WithoutCancel(ctx)
	}
	if outcome == "success" {
		s.logger.LogAttrs(logCtx, slog.LevelInfo, "mcp_tool_outcome", attrs...)
		return
	}
	if err == nil {
		err = errors.New(outcome)
	}
	s.logger.LogAttrs(logCtx, slog.LevelError, "mcp_tool_outcome", append(attrs, slog.Any("error", err))...)
}

func sdkToolApplicationOutcome(ctx context.Context, result *sdkmcp.CallToolResult, err error) string {
	if err != nil {
		if ctx != nil && ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return "cancelled"
		}
		return "rpc_error"
	}
	if result == nil {
		if ctx != nil && ctx.Err() != nil {
			return "cancelled"
		}
		return "missing_result"
	}
	if result.IsError {
		if ctx != nil && ctx.Err() != nil && sdkToolResultWasCancelled(result) {
			return "cancelled"
		}
		return "tool_error"
	}
	return "success"
}

func sdkToolResultWasCancelled(result *sdkmcp.CallToolResult) bool {
	if result == nil || !result.IsError {
		return false
	}
	fields, ok := result.StructuredContent.(map[string]any)
	if !ok {
		return false
	}
	if reasonCode, ok := fields["reason_code"].(string); ok && reasonCode == "request_cancelled" {
		return true
	}
	errorsValue, ok := fields["errors"]
	if !ok {
		return false
	}
	switch values := errorsValue.(type) {
	case []any:
		for _, value := range values {
			if errorFields, ok := value.(map[string]any); ok && toolErrorFieldsWereCancelled(errorFields) {
				return true
			}
		}
	case []map[string]any:
		for _, errorFields := range values {
			if toolErrorFieldsWereCancelled(errorFields) {
				return true
			}
		}
	}
	return false
}

func toolErrorFieldsWereCancelled(fields map[string]any) bool {
	for _, key := range []string{"code", "reason_code"} {
		if value, ok := fields[key].(string); ok && value == "request_cancelled" {
			return true
		}
	}
	return false
}

func appendSDKApplicationRefs(attrs []slog.Attr, value any) []slog.Attr {
	var fields map[string]any
	switch typed := value.(type) {
	case map[string]any:
		fields = typed
	case json.RawMessage:
		_ = json.Unmarshal(typed, &fields)
	case []byte:
		_ = json.Unmarshal(typed, &fields)
	}
	for _, key := range []string{"submission_id", "attempt_id", "canonical_attempt_id"} {
		if text, ok := fields[key].(string); ok && strings.TrimSpace(text) != "" {
			attrs = append(attrs, slog.String(key, text))
		}
	}
	return attrs
}

// NewSDKHTTPHandler creates a stateless official-SDK transport backed by the
// request-scoped registry and authorization,.
func (s *Server) NewSDKHTTPHandler(jsonResponse bool) http.Handler {
	return s.NewSDKHTTPHandlerWithKeepAlive(jsonResponse, 0)
}

// NewSDKHTTPHandlerWithKeepAlive configures SDK-owned idle POST SSE comments.
// Zero preserves the SDK default; negative intervals disable keepalive.
func (s *Server) NewSDKHTTPHandlerWithKeepAlive(jsonResponse bool, interval time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if _, prepared := req.Context().Value(sdkEnvelopeContextKey{}).(*sdkEnvelope); !prepared {
			if err := PrepareSDKRequest(req); err != nil {
				status := http.StatusBadRequest
				if errors.Is(err, ErrSDKRequestTooLarge) {
					status = http.StatusRequestEntityTooLarge
				}
				http.Error(w, err.Error(), status)
				return
			}
		}
		req = req.WithContext(context.WithValue(req.Context(), sdkProgressHTTPContextKey{}, sdkProgressHTTP{
			controller: http.NewResponseController(w), sse: !jsonResponse,
			protocol: req.Header.Get("MCP-Protocol-Version"),
		}))
		var lookup *sdkLookupWriter
		if method, _ := SDKRequestProtocol(req); method == "tools/call" {
			lookup = &sdkLookupWriter{ResponseWriter: w}
			w = lookup
		}
		// The SDK may look up the server more than once while processing one request.
		var server *sdkmcp.Server
		transport := sdkmcp.NewStreamableHTTPHandler(func(req *http.Request) *sdkmcp.Server {
			if server == nil {
				server = s.newSDKServer(req.Context(), lookup)
			}
			return server
		}, &sdkmcp.StreamableHTTPOptions{
			Stateless:                    true,
			JSONResponse:                 jsonResponse,
			MaxRequestBodyBytes:          maxSDKRequestBytes,
			PropagateRequestCancellation: true,
			StreamKeepAlive:              interval,
		})
		transport.ServeHTTP(w, req)
	})
}

type sdkToolDispatchContextKey struct{}
type sdkEnvelopeContextKey struct{}

const maxSDKRequestBytes = 4 << 20

var ErrSDKRequestTooLarge = errors.New("request body exceeds limit")

type sdkEnvelope struct {
	JSONRPC         string          `json:"jsonrpc"`
	ID              json.RawMessage `json:"id"`
	Method          string          `json:"method"`
	Params          json.RawMessage `json:"params"`
	metaVersion     string
	protocolVersion string
	progressToken   json.RawMessage
}

// PrepareSDKRequest retains one bounded HTTP body for the SDK and shares its
// envelope with the application protocol checks.
func PrepareSDKRequest(req *http.Request) error {
	if req == nil || req.Body == nil || req.Method != http.MethodPost {
		return nil
	}
	payload, err := io.ReadAll(io.LimitReader(req.Body, maxSDKRequestBytes+1))
	if err != nil {
		return err
	}
	if len(payload) > maxSDKRequestBytes {
		return ErrSDKRequestTooLarge
	}
	req.Body = io.NopCloser(bytes.NewReader(payload))
	var envelope *sdkEnvelope
	if json.Unmarshal(payload, &envelope) != nil || envelope == nil || envelope.JSONRPC != "2.0" {
		envelope = nil
	}
	if envelope != nil {
		var params struct {
			ProtocolVersion string                     `json:"protocolVersion"`
			Meta            map[string]json.RawMessage `json:"_meta"`
		}
		if json.Unmarshal(envelope.Params, &params) == nil {
			envelope.protocolVersion = params.ProtocolVersion
			envelope.progressToken = params.Meta["progressToken"]
			if version := params.Meta[sdkmcp.MetaKeyProtocolVersion]; version != nil {
				if err := json.Unmarshal(version, &envelope.metaVersion); err != nil {
					envelope.metaVersion = "invalid"
				}
			}
		}
	}
	ctx := context.WithValue(req.Context(), sdkEnvelopeContextKey{}, envelope)
	if envelope != nil && envelope.Method == "tools/call" && isSDKJSONRequest(req) {
		ctx = context.WithValue(ctx, sdkToolDispatchContextKey{}, len(envelope.ID) > 0 && sdkRPCIDValid(envelope.ID))
		ctx = context.WithValue(ctx, sdkProgressMetadataContextKey{}, sdkProgressMetadata{
			token: envelope.progressToken, requestID: envelope.ID,
		})
	}
	*req = *req.WithContext(ctx)
	return nil
}

func isSDKJSONRequest(req *http.Request) bool {
	contentType, _, _ := strings.Cut(req.Header.Get("Content-Type"), ";")
	return strings.EqualFold(strings.TrimSpace(contentType), "application/json")
}

// SDKRequestProtocol reports the method and per-request version from the bounded envelope.
func SDKRequestProtocol(req *http.Request) (method, version string) {
	envelope, _ := req.Context().Value(sdkEnvelopeContextKey{}).(*sdkEnvelope)
	if envelope == nil {
		return "", ""
	}
	return envelope.Method, envelope.metaVersion
}

func SDKInitializeVersion(req *http.Request) (json.RawMessage, string, bool) {
	envelope, _ := req.Context().Value(sdkEnvelopeContextKey{}).(*sdkEnvelope)
	if envelope == nil || envelope.Method != "initialize" || strings.TrimSpace(envelope.protocolVersion) == "" {
		return nil, "", false
	}
	return envelope.ID, envelope.protocolVersion, true
}

func sdkToolDispatchRequested(ctx context.Context) bool {
	value, ok := ctx.Value(sdkToolDispatchContextKey{}).(bool)
	if !ok {
		// Direct handler callers and transports that have already validated the
		// JSON-RPC request are counted by default.
		return true
	}
	return value
}

// Go SDK v1.9 replaces every -32601 with a generic method error, losing the validated tool lookup's recovery data.
type sdkLookupWriter struct {
	http.ResponseWriter
	rejection atomic.Pointer[sdkjsonrpc.Response]
}

func (w *sdkLookupWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *sdkLookupWriter) Write(p []byte) (int, error) {
	rejection := w.rejection.Load()
	if rejection == nil {
		return w.ResponseWriter.Write(p)
	}
	// The stateless SDK writes a single JSON response or a complete SSE event per write.
	start, end := bytes.IndexByte(p, '{'), bytes.LastIndexByte(p, '}')
	if start < 0 || end < start {
		return w.ResponseWriter.Write(p)
	}
	msg, err := sdkjsonrpc.DecodeMessage(p[start : end+1])
	if err != nil {
		return 0, err
	}
	resp, ok := msg.(*sdkjsonrpc.Response)
	var rpcErr *sdkjsonrpc.Error
	if !ok || resp.ID != rejection.ID || !errors.As(resp.Error, &rpcErr) || rpcErr.Code != sdkjsonrpc.CodeMethodNotFound {
		return w.ResponseWriter.Write(p)
	}
	payload, err := sdkjsonrpc.EncodeMessage(rejection)
	if err != nil {
		return 0, err
	}
	frame := bytes.Join([][]byte{p[:start], payload, p[end+1:]}, nil)
	n, err := w.ResponseWriter.Write(frame)
	if err != nil {
		return 0, err
	}
	if n != len(frame) {
		return 0, io.ErrShortWrite
	}
	return len(p), nil
}

// The SDK must validate protocol metadata and headers before an application lookup can reject a call.
func (s *Server) sdkToolLookup(policy registry.RuntimeToolPolicy, lookup *sdkLookupWriter) sdkmcp.Middleware {
	return func(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
		return func(ctx context.Context, method string, req sdkmcp.Request) (sdkmcp.Result, error) {
			call, ok := req.(*sdkmcp.CallToolRequest)
			if !ok || call.Params == nil || !call.GetID().IsValid() || strings.TrimSpace(call.Params.Name) == "" {
				return next(ctx, method, req)
			}
			name := call.Params.Name
			tool, found := s.registry.Get(name)
			visible := found && registry.ToolVisible(ctx, tool, policy)
			if visible && s.canUseTool(tool) {
				return next(ctx, method, req)
			}
			var failure rpcError
			if visible {
				failure = rpcError{Code: errCodeToolFailure, Message: "insufficient scope for tool", Data: registry.ActionableAuthorizationData(ctx, name)}
			} else {
				failure = rpcError{
					Code:    errCodeMethodNotFound,
					Message: "tool not found: " + boundedRPCText(name),
					Data:    registry.ActionableInvalidInputData(ctx, name, "tool_not_available", "The requested tool is not available for this connection.", "Refresh tools/list and call an available tool."),
				}
			}
			domain.RecordMCPToolOutcome(ctx, "rpc_error")
			s.logSDKToolLookupFailure(ctx, tool, visible, failure.Code)
			err := sdkRPCError(&failure)
			if lookup != nil && failure.Code == errCodeMethodNotFound {
				lookup.rejection.Store(&sdkjsonrpc.Response{ID: call.GetID(), Error: err})
			}
			return nil, err
		}
	}
}

func (s *Server) logSDKToolLookupFailure(ctx context.Context, tool registry.Tool, scopeDenied bool, code int) {
	if s.logger == nil {
		return
	}
	reason := "tool_not_available"
	if scopeDenied {
		reason = "scope_denied"
	}
	attrs := []slog.Attr{
		slog.String("application_outcome", "rpc_error"),
		slog.Int("error_code", code),
		slog.String("lookup_reason", reason),
	}
	if scopeDenied && strings.TrimSpace(tool.Name) != "" {
		attrs = append(attrs, slog.String("tool", tool.Name))
	}
	logCtx := context.Background()
	if ctx != nil {
		logCtx = context.WithoutCancel(ctx)
	}
	s.logger.LogAttrs(logCtx, slog.LevelError, "mcp_tool_outcome",
		append(attrs, slog.String("error", "mcp tool lookup rejected"))...)
}

func sdkRPCIDValid(raw json.RawMessage) bool {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	switch value.(type) {
	case nil, string, float64:
		return true
	default:
		return false
	}
}

func (s *Server) newSDKServer(ctx context.Context, lookup *sdkLookupWriter) *sdkmcp.Server {
	capabilities := &sdkmcp.ServerCapabilities{
		Tools: &sdkmcp.ToolCapabilities{},
	}
	implementation := &sdkmcp.Implementation{
		Name:        s.serverName(),
		Version:     operations.RuntimeBuildVersion(),
		Description: s.serverDescription(),
	}
	if s.team.Name != "" {
		implementation.Title = s.teamDisplayName()
	}
	server := sdkmcp.NewServer(implementation, &sdkmcp.ServerOptions{
		Instructions: s.instructions(),
		Capabilities: capabilities,
		SchemaCache:  sdkmcp.NewSchemaCache(),
		Logger:       newSDKLogger(s.logger),
	})

	tools := s.registry.List()
	policy := registry.ResolveRuntimeToolPolicy(ctx, s.runtimeToolPolicy, tools...)
	server.AddReceivingMiddleware(s.sdkToolLookup(policy, lookup))
	for _, tool := range tools {
		if !registry.ToolVisible(ctx, tool, policy) || !s.canUseTool(tool) {
			continue
		}
		inputSchema := tool.InputSchema
		if inputSchema == nil {
			inputSchema = map[string]any{"type": "object"}
		}
		var annotations *sdkmcp.ToolAnnotations
		if tool.ReadOnlyHint() {
			annotations = &sdkmcp.ToolAnnotations{ReadOnlyHint: true}
		}
		server.AddTool(&sdkmcp.Tool{
			Name:         tool.Name,
			Annotations:  annotations,
			Description:  s.toolDescription(tool.Description),
			InputSchema:  inputSchema,
			OutputSchema: tool.OutputSchema,
		}, s.sdkToolHandler(tool.Name))
	}
	return server
}

func (s *Server) sdkToolHandler(name string) sdkmcp.ToolHandler {
	return func(ctx context.Context, req *sdkmcp.CallToolRequest) (result *sdkmcp.CallToolResult, err error) {
		if !sdkToolDispatchRequested(ctx) {
			return s.invokeSDKTool(name, ctx, req)
		}
		started := time.Now()
		ctx, call := s.operationObserver.Start(ctx, name, started, s.logger)
		defer func() {
			end := time.Now()
			outcome := sdkToolApplicationOutcome(ctx, result, err)
			call.Finish(ctx, end, outcome)
			domain.RecordMCPToolOutcome(ctx, outcome)
			s.writeSDKToolOutcome(ctx, name, end.Sub(started), outcome, result, err)
		}()
		return s.invokeSDKTool(name, ctx, req)
	}
}

func (s *Server) invokeSDKTool(name string, ctx context.Context, req *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
	var args map[string]any
	if req != nil && req.Params != nil && len(req.Params.Arguments) > 0 {
		decode := observability.StartMCPStage(ctx, "decode")
		err := json.Unmarshal(req.Params.Arguments, &args)
		decode.Finish(err)
		if err != nil {
			data, _ := json.Marshal(registry.ActionableInvalidInputData(ctx, name, "invalid_json", "The tool arguments are not valid JSON.", "Correct the JSON arguments and submit the request again."))
			return nil, &sdkjsonrpc.Error{Code: errCodeInvalidParams, Message: "invalid params", Data: data}
		}
	}
	ctx, stopProgress := s.withSDKRememberProgress(ctx, name, req)
	defer stopProgress()
	result, rpcErr := s.invokeTool(ctx, name, args)
	if rpcErr != nil {
		tool, toolExists := s.registry.Get(name)
		if rpcErr.Code == errCodeToolFailure && rpcErr.Data != nil && toolExists && s.isOperationalTool(name, tool) {
			return sdkCallToolErrorResult(rpcErr.Data)
		}
		return nil, sdkRPCError(rpcErr)
	}
	content, ok := result["content"].([]map[string]any)
	if !ok || len(content) != 1 {
		tool, toolExists := s.registry.Get(name)
		if toolExists && s.isOperationalTool(name, tool) {
			return sdkCallToolErrorResult(registry.ActionableToolUnavailableData(ctx, name))
		}
		return nil, &sdkjsonrpc.Error{Code: errCodeToolFailure, Message: "tool result serialization failed"}
	}
	text, ok := content[0]["text"].(string)
	if !ok {
		tool, toolExists := s.registry.Get(name)
		if toolExists && s.isOperationalTool(name, tool) {
			return sdkCallToolErrorResult(registry.ActionableToolUnavailableData(ctx, name))
		}
		return nil, &sdkjsonrpc.Error{Code: errCodeToolFailure, Message: "tool result serialization failed"}
	}
	structuredContent := result["structuredContent"]
	isError, _ := result["isError"].(bool)
	return &sdkmcp.CallToolResult{
		Content:           []sdkmcp.Content{&sdkmcp.TextContent{Text: text}},
		StructuredContent: structuredContent,
		IsError:           isError,
	}, nil
}

func (s *Server) isOperationalTool(name string, tool registry.Tool) bool {
	return registry.IsContractTool(tool)
}

func sdkCallToolErrorResult(data any) (*sdkmcp.CallToolResult, error) {
	payload, err := json.Marshal(data)
	if err != nil {
		return nil, &sdkjsonrpc.Error{Code: errCodeToolFailure, Message: "tool result serialization failed"}
	}
	return &sdkmcp.CallToolResult{
		Content:           []sdkmcp.Content{&sdkmcp.TextContent{Text: string(payload)}},
		StructuredContent: data,
		IsError:           true,
	}, nil
}

func sdkRPCError(value *rpcError) error {
	if value == nil {
		return nil
	}
	data, _ := json.Marshal(value.Data)
	if value.Data == nil {
		data = nil
	}
	return &sdkjsonrpc.Error{Code: int64(value.Code), Message: value.Message, Data: data}
}

func sdkProtocolError(message string) error {
	return &sdkjsonrpc.Error{Code: errCodeInvalidRequest, Message: strings.TrimSpace(message)}
}
