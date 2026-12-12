package fixture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// AuthProbeInput is the input schema for the read-only auth_probe MCP tool.
type AuthProbeInput struct {
	Challenge string `json:"challenge" jsonschema:"Non-secret random challenge string (1 to 64 characters)"`
}

// AuthProbeOutput is the structured output of the read-only auth_probe MCP tool.
type AuthProbeOutput struct {
	Challenge string `json:"challenge"`
	Subject   string `json:"subject"`
	RunID     string `json:"run_id"`
}

func boolPtr(v bool) *bool { return &v }

func (f *Fixture) newMCPServer() *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "scion-mcp-auth-fixture",
		Version: "0.1.0",
	}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{
			Tools: &mcp.ToolCapabilities{},
		},
	})

	srv.AddReceivingMiddleware(f.mcpReceiptAndAllowlistMiddleware())

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "auth_probe",
		Title:       "Auth Probe",
		Description: "Read-only probe that echoes a non-secret challenge (max 64 chars) along with the authenticated synthetic subject and run ID.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Auth Probe",
			ReadOnlyHint:    true,
			IdempotentHint:  true,
			DestructiveHint: boolPtr(false),
			OpenWorldHint:   boolPtr(false),
		},
	}, f.handleAuthProbeTool)

	return srv
}

func (f *Fixture) handleAuthProbeTool(
	_ context.Context,
	req *mcp.CallToolRequest,
	input AuthProbeInput,
) (*mcp.CallToolResult, AuthProbeOutput, error) {
	if req == nil || req.Extra == nil || req.Extra.TokenInfo == nil || req.Extra.TokenInfo.UserID == "" {
		return nil, AuthProbeOutput{}, errors.New("unauthenticated request")
	}
	if input.Challenge == "" {
		return nil, AuthProbeOutput{}, errors.New("challenge must be non-empty")
	}
	if len(input.Challenge) > MaxChallengeLen {
		return nil, AuthProbeOutput{}, fmt.Errorf("challenge exceeds max length of %d characters", MaxChallengeLen)
	}

	runID := f.store.currentRunID()
	if v, ok := req.Extra.TokenInfo.Extra["run_id"].(string); ok && v != "" {
		runID = v
	}

	out := AuthProbeOutput{
		Challenge: input.Challenge,
		Subject:   req.Extra.TokenInfo.UserID,
		RunID:     runID,
	}
	return nil, out, nil
}

func (f *Fixture) mcpReceiptAndAllowlistMiddleware() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			subject := ""
			runID := f.store.currentRunID()
			if req != nil && req.GetExtra() != nil && req.GetExtra().TokenInfo != nil {
				subject = req.GetExtra().TokenInfo.UserID
				if v, ok := req.GetExtra().TokenInfo.Extra["run_id"].(string); ok && v != "" {
					runID = v
				}
			}

			switch method {
			case "initialize", "notifications/initialized", "tools/list", "tools/call":
			default:
				f.receipts.emit(Receipt{
					RunID:   runID,
					Subject: subject,
					Method:  method,
					Outcome: "method_not_allowed",
				}, f.cfg.Clock())
				return nil, fmt.Errorf("method %q is not supported by this fixture", method)
			}

			challenge := ""
			if method == "tools/call" {
				if ctr, ok := req.(*mcp.CallToolRequest); ok && ctr.Params != nil {
					if ctr.Params.Name != "auth_probe" {
						f.receipts.emit(Receipt{
							RunID:   runID,
							Subject: subject,
							Method:  method,
							Outcome: "unknown_tool",
						}, f.cfg.Clock())
						return nil, fmt.Errorf("unknown tool %q", ctr.Params.Name)
					}
					var args struct {
						Challenge string `json:"challenge"`
					}
					if len(ctr.Params.Arguments) > 0 {
						if err := json.Unmarshal(ctr.Params.Arguments, &args); err == nil && len(args.Challenge) <= MaxChallengeLen {
							challenge = args.Challenge
						}
					}
				}
			}

			res, err := next(ctx, method, req)

			outcome := "ok"
			if err != nil {
				outcome = "error"
			} else if ctr, ok := res.(*mcp.CallToolResult); ok && ctr != nil && ctr.IsError {
				outcome = "tool_error"
			}

			f.receipts.emit(Receipt{
				RunID:     runID,
				Subject:   subject,
				Method:    method,
				Challenge: challenge,
				Outcome:   outcome,
			}, f.cfg.Clock())

			return res, err
		}
	}
}

func (f *Fixture) verifyBearerToken(_ context.Context, rawToken string, _ *http.Request) (*auth.TokenInfo, error) {
	tok, ok := f.store.lookupAccessToken(rawToken, f.cfg.Clock())
	if !ok {
		return nil, auth.ErrInvalidToken
	}
	if tok.Resource != f.cfg.Resource() {
		return nil, auth.ErrInvalidToken
	}
	return &auth.TokenInfo{
		UserID:     tok.Subject,
		Scopes:     strings.Fields(tok.Scope),
		Expiration: tok.ExpiresAt,
		Extra: map[string]any{
			"run_id": tok.RunID,
		},
	}, nil
}

func (f *Fixture) newMCPHTTPHandler() http.Handler {
	streamable := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return f.mcpServer
	}, &mcp.StreamableHTTPOptions{
		DisableLocalhostProtection: !f.cfg.IsLoopbackBase(),
	})

	bearerMW := auth.RequireBearerToken(f.verifyBearerToken, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: f.cfg.ResourceMetadataURL(),
		Scopes:              []string{DefaultScope},
	})

	protected := bearerMW(streamable)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		protected.ServeHTTP(rec, r)
		if rec.status == http.StatusUnauthorized || rec.status == http.StatusForbidden {
			outcome := "unauthorized"
			if rec.status == http.StatusForbidden {
				outcome = "forbidden"
			}
			f.receipts.emit(Receipt{
				RunID:   f.store.currentRunID(),
				Method:  "http:" + r.Method,
				Outcome: outcome,
			}, f.cfg.Clock())
		}
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.wroteHeader {
		s.status = code
		s.wroteHeader = true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Flush() {
	if fl, ok := s.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}
