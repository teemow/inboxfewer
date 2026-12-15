package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/teemow/inboxfewer/internal/instrumentation"
	"github.com/teemow/inboxfewer/internal/mcp/oauth"
)

// OAuthConfig holds configuration for OAuth server creation
type OAuthConfig struct {
	BaseURL            string
	GoogleClientID     string
	GoogleClientSecret string
	DisableStreaming   bool
	DebugMode          bool // Enable debug logging

	// Security Settings (secure by default)
	// See oauth.Config for detailed documentation
	AllowPublicClientRegistration bool   // Default: false (requires registration token)
	RegistrationAccessToken       string // Required if AllowPublicClientRegistration=false
	MaxClientsPerIP               int    // Default: 10 (prevents DoS)
	EncryptionKey                 []byte // AES-256 key for token encryption (32 bytes)

	// Interstitial page branding configuration
	// If nil, uses the default mcp-oauth interstitial page
	Interstitial *oauth.InterstitialConfig

	// RedirectURISecurity configures security validation for redirect URIs
	// All options default to secure values in mcp-oauth
	RedirectURISecurity oauth.RedirectURISecurityConfig

	// TrustedPublicRegistrationSchemes lists URI schemes allowed for unauthenticated
	// client registration. Enables Cursor/VSCode without registration tokens.
	TrustedPublicRegistrationSchemes []string

	// DisableStrictSchemeMatching allows mixed scheme clients to register without token
	DisableStrictSchemeMatching bool

	// EnableCIMD enables Client ID Metadata Documents per MCP 2025-11-25.
	// When enabled, clients can use HTTPS URLs as client identifiers.
	// Default: true (enabled for MCP 2025-11-25 compliance)
	EnableCIMD bool

	// CIMDAllowPrivateIPs allows CIMD metadata URLs that resolve to private IPs.
	// WARNING: Reduces SSRF protection. Only enable for internal/VPN deployments
	// where MCP servers legitimately communicate over private networks.
	// Default: false (blocked for security)
	// Superseded by CIMDPreRegisteredDocuments.
	CIMDAllowPrivateIPs bool

	// CIMDPreRegisteredDocuments are Client ID Metadata Documents used without
	// a fetch. See oauth.Config.CIMDPreRegisteredDocuments.
	CIMDPreRegisteredDocuments []oauth.ClientIDMetadataDocument

	// TrustedAudiences lists additional OAuth client IDs whose tokens are accepted.
	// Enables SSO token forwarding from upstream aggregators (e.g., muster).
	// See oauth.Config.TrustedAudiences for full documentation.
	TrustedAudiences []string

	// RequireResourceAccessTokens accepts only access tokens bound to this
	// server. See oauth.Config.RequireResourceAccessTokens.
	RequireResourceAccessTokens bool

	// SSOAllowPrivateIPs allows JWKS endpoints to resolve to private IP addresses
	// during SSO token validation (mcp-oauth v0.2.40+). This is necessary for
	// private/internal deployments where the IdP (e.g., Dex) runs on a private network.
	//
	// WARNING: Reduces SSRF protection. Only enable for internal/VPN deployments
	// where the IdP legitimately runs on private networks.
	//
	// Note: For Google OAuth, this setting has no effect as Google's JWKS endpoint
	// is always publicly accessible. This is primarily for private Dex deployments.
	//
	// Default: false (blocked for security)
	SSOAllowPrivateIPs bool

	// Storage configures the token storage backend
	// Defaults to in-memory storage if not specified
	Storage oauth.StorageConfig

	// TLSCertFile is the path to the TLS certificate file (PEM format)
	// If both TLSCertFile and TLSKeyFile are provided, the server will use HTTPS
	TLSCertFile string

	// TLSKeyFile is the path to the TLS private key file (PEM format)
	// If both TLSCertFile and TLSKeyFile are provided, the server will use HTTPS
	TLSKeyFile string
}

// OAuthHTTPServer wraps an MCP server with OAuth 2.1 authentication
type OAuthHTTPServer struct {
	mcpServer        *mcpserver.MCPServer
	oauthHandler     *oauth.Handler
	httpServer       *http.Server
	serverType       string // "streamable-http"
	disableStreaming bool
	healthChecker    *HealthChecker
	tlsCertFile      string
	tlsKeyFile       string
	metrics          *instrumentation.Metrics
	logger           *slog.Logger
}

// buildOAuthConfig converts OAuthConfig to oauth.Config
// This eliminates code duplication between NewOAuthHTTPServer and CreateOAuthHandler
func buildOAuthConfig(config OAuthConfig) *oauth.Config {
	// Create logger with appropriate level
	var logger *slog.Logger
	if config.DebugMode {
		// Debug level logging
		logger = slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
			Level: slog.LevelDebug,
		}))
		logger.Debug("Debug logging enabled for OAuth handler")
	} else {
		// Info level logging (default)
		logger = slog.Default()
	}

	oauthConfig := &oauth.Config{
		BaseURL:            config.BaseURL,
		GoogleClientID:     config.GoogleClientID,
		GoogleClientSecret: config.GoogleClientSecret,
		Logger:             logger,
		Security: oauth.SecurityConfig{
			AllowPublicClientRegistration: config.AllowPublicClientRegistration,
			RegistrationAccessToken:       config.RegistrationAccessToken,
			MaxClientsPerIP:               config.MaxClientsPerIP,
			EncryptionKey:                 config.EncryptionKey,
			EnableAuditLogging:            true, // Always enable audit logging
		},
		RateLimit: oauth.RateLimitConfig{
			Rate:      10,  // 10 req/sec per IP
			Burst:     20,  // Allow burst of 20
			UserRate:  100, // 100 req/sec per authenticated user
			UserBurst: 200, // Allow burst of 200
		},
		// New mcp-oauth v0.2.30+ features
		RedirectURISecurity:              config.RedirectURISecurity,
		TrustedPublicRegistrationSchemes: config.TrustedPublicRegistrationSchemes,
		DisableStrictSchemeMatching:      config.DisableStrictSchemeMatching,
		EnableCIMD:                       config.EnableCIMD,
		// mcp-oauth v0.2.33+ features
		CIMDAllowPrivateIPs:        config.CIMDAllowPrivateIPs,
		CIMDPreRegisteredDocuments: config.CIMDPreRegisteredDocuments,
		// mcp-oauth v0.2.38+ features - SSO token forwarding
		TrustedAudiences:            config.TrustedAudiences,
		RequireResourceAccessTokens: config.RequireResourceAccessTokens,
		// mcp-oauth v0.2.40+ features - SSO security
		SSOAllowPrivateIPs: config.SSOAllowPrivateIPs,
		// Storage configuration
		Storage: config.Storage,
	}

	// Pass through interstitial config if provided
	if config.Interstitial != nil {
		oauthConfig.Interstitial = config.Interstitial
	}

	return oauthConfig
}

// NewOAuthHTTPServer creates a new OAuth-enabled HTTP server
func NewOAuthHTTPServer(mcpServer *mcpserver.MCPServer, serverType string, config OAuthConfig) (*OAuthHTTPServer, error) {
	oauthHandler, err := oauth.NewHandler(buildOAuthConfig(config))
	if err != nil {
		return nil, fmt.Errorf("failed to create OAuth handler: %w", err)
	}

	return &OAuthHTTPServer{
		mcpServer:        mcpServer,
		oauthHandler:     oauthHandler,
		serverType:       serverType,
		disableStreaming: config.DisableStreaming,
		tlsCertFile:      config.TLSCertFile,
		tlsKeyFile:       config.TLSKeyFile,
		logger:           slog.Default(),
	}, nil
}

// CreateOAuthHandler creates an OAuth handler for use with HTTP transport
// This allows creating the handler before the server to inject the token provider
func CreateOAuthHandler(config OAuthConfig) (*oauth.Handler, error) {
	return oauth.NewHandler(buildOAuthConfig(config))
}

// NewOAuthHTTPServerWithHandler creates a new OAuth-enabled HTTP server with an existing handler
func NewOAuthHTTPServerWithHandler(mcpServer *mcpserver.MCPServer, serverType string, oauthHandler *oauth.Handler, disableStreaming bool) (*OAuthHTTPServer, error) {
	return &OAuthHTTPServer{
		mcpServer:        mcpServer,
		oauthHandler:     oauthHandler,
		serverType:       serverType,
		disableStreaming: disableStreaming,
		logger:           slog.Default(),
	}, nil
}

// NewOAuthHTTPServerWithHandlerAndTLS creates a new OAuth-enabled HTTP server with an existing handler and TLS config
func NewOAuthHTTPServerWithHandlerAndTLS(mcpServer *mcpserver.MCPServer, serverType string, oauthHandler *oauth.Handler, disableStreaming bool, tlsCertFile, tlsKeyFile string) (*OAuthHTTPServer, error) {
	return &OAuthHTTPServer{
		mcpServer:        mcpServer,
		oauthHandler:     oauthHandler,
		serverType:       serverType,
		disableStreaming: disableStreaming,
		tlsCertFile:      tlsCertFile,
		tlsKeyFile:       tlsKeyFile,
		logger:           slog.Default(),
	}, nil
}

// securityHeadersMiddleware adds security headers to all HTTP responses
func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Prevent MIME sniffing
		w.Header().Set("X-Content-Type-Options", "nosniff")

		// Prevent clickjacking
		w.Header().Set("X-Frame-Options", "DENY")

		// Force HTTPS (only if using HTTPS)
		if r.TLS != nil {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}

		// Prevent XSS
		w.Header().Set("X-XSS-Protection", "1; mode=block")

		// Restrict referrer information
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")

		// Content Security Policy
		w.Header().Set("Content-Security-Policy", "default-src 'self'")

		next.ServeHTTP(w, r)
	})
}

// corsMiddleware adds CORS headers for OAuth endpoints
func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Get allowed origins from environment (comma-separated)
		allowedOriginsEnv := os.Getenv("ALLOWED_ORIGINS")
		var allowedOrigins []string
		if allowedOriginsEnv != "" {
			allowedOrigins = strings.Split(allowedOriginsEnv, ",")
		}

		origin := r.Header.Get("Origin")

		// If allowed origins is configured, check if origin is allowed
		if len(allowedOrigins) > 0 && origin != "" {
			for _, allowed := range allowedOrigins {
				if origin == strings.TrimSpace(allowed) {
					w.Header().Set("Access-Control-Allow-Origin", origin)
					w.Header().Set("Vary", "Origin")
					break
				}
			}
		}

		// Set CORS headers
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
		w.Header().Set("Access-Control-Max-Age", "3600")

		// Handle preflight requests
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// Start starts the OAuth-enabled HTTP server
func (s *OAuthHTTPServer) Start(addr string) error {
	// Validate HTTPS requirement for OAuth 2.1
	baseURL := s.oauthHandler.GetServer().Config.Issuer
	if err := validateHTTPSRequirement(baseURL); err != nil {
		return err
	}

	mux := http.NewServeMux()

	// Get the OAuth HTTP handler
	libHandler := s.oauthHandler.GetHandler()

	// ========== OAuth 2.1 Endpoints ==========

	// Protected Resource Metadata (RFC 9728) at the root well-known path and
	// at the path-aware one of the MCP endpoint
	// (/.well-known/oauth-protected-resource/mcp), both naming the MCP
	// endpoint URL as the resource (see oauth.ResourceIdentifier).
	libHandler.RegisterProtectedResourceMetadataRoutes(mux, oauth.MCPEndpointPath)

	// Authorization Server Metadata endpoint (RFC 8414)
	mux.HandleFunc("/.well-known/oauth-authorization-server", libHandler.ServeAuthorizationServerMetadata)

	// Dynamic Client Registration endpoint (RFC 7591)
	mux.HandleFunc("/oauth/register", libHandler.ServeClientRegistration)

	// OAuth Authorization endpoint
	mux.HandleFunc("/oauth/authorize", libHandler.ServeAuthorization)

	// OAuth Token endpoint
	mux.HandleFunc("/oauth/token", libHandler.ServeToken)

	// OAuth Callback endpoint (from provider)
	mux.HandleFunc("/oauth/callback", libHandler.ServeCallback)

	// Token Revocation endpoint (RFC 7009)
	mux.HandleFunc("/oauth/revoke", libHandler.ServeTokenRevocation)

	// Token Introspection endpoint (RFC 7662)
	mux.HandleFunc("/oauth/introspect", libHandler.ServeTokenIntrospection)

	// ========== MCP Endpoints ==========

	// Register MCP endpoints based on server type
	switch s.serverType {
	case "streamable-http":
		// Create Streamable HTTP server with HTTPContextFunc to propagate Google access token
		// to mcp-go's internal context. This allows MCP tools to access the token via
		// oauth.GetGoogleAccessTokenFromContext().
		httpContextFunc := s.createHTTPContextFunc()

		var httpServer http.Handler
		if s.disableStreaming {
			httpServer = mcpserver.NewStreamableHTTPServer(s.mcpServer,
				mcpserver.WithEndpointPath(oauth.MCPEndpointPath),
				mcpserver.WithDisableStreaming(true),
				mcpserver.WithHTTPContextFunc(httpContextFunc),
			)
		} else {
			httpServer = mcpserver.NewStreamableHTTPServer(s.mcpServer,
				mcpserver.WithEndpointPath(oauth.MCPEndpointPath),
				mcpserver.WithHTTPContextFunc(httpContextFunc),
			)
		}

		// Wrap MCP endpoint with OAuth middleware, SSO access token middleware, and instrumentation
		mcpHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpServer.ServeHTTP(w, r)
		})

		// Build middleware chain (execution order, outermost to innermost):
		// 1. Instrumentation wrapper: records auth metrics
		// 2. OAuth ValidateToken: validates Bearer token (ID token for SSO), sets user info in context
		// 3. SSO AccessToken: extracts forwarded access token from X-Google-Access-Token header,
		//    injects it into context via ContextWithGoogleAccessToken
		// 4. MCP handler: processes the request (uses HTTPContextFunc to propagate token to mcp-go)
		//
		// IMPORTANT: ValidateToken MUST run before SSOAccessToken because the SSO middleware
		// requires user info in context (set by ValidateToken) to associate the access token
		// with the correct user email.
		//
		// This enables SSO flows where the upstream aggregator forwards both:
		// - ID token in Authorization header (for authentication)
		// - Access token in X-Google-Access-Token header (for Google API access)
		var ssoHandler http.Handler
		if s.metrics != nil {
			// Use metrics-enabled wrapper when metrics are available
			ssoHandler = oauth.WrapWithSSOAccessTokenAndMetrics(mcpHandler, s.oauthHandler.GetStore(), s.logger, s.metrics)
		} else {
			ssoHandler = oauth.WrapWithSSOAccessToken(mcpHandler, s.oauthHandler.GetStore(), s.logger)
		}
		validatedHandler := libHandler.ValidateToken(ssoHandler)
		mux.Handle(oauth.MCPEndpointPath, s.oauthInstrumentationWrapper(validatedHandler))

	default:
		return fmt.Errorf("unsupported server type: %s", s.serverType)
	}

	// ========== Health Check Endpoints ==========

	// Register health check endpoints
	if s.healthChecker != nil {
		s.healthChecker.RegisterHealthEndpoints(mux)
	}

	// Create HTTP server with security, CORS, and instrumentation middleware
	// Order: instrumentation -> security -> CORS -> mux
	handler := s.instrumentationMiddleware(securityHeadersMiddleware(corsMiddleware(mux)))

	s.httpServer = &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      120 * time.Second, // Increased for long-running MCP operations
		IdleTimeout:       120 * time.Second,
	}

	// Start server with TLS if certificates are provided
	if s.tlsCertFile != "" && s.tlsKeyFile != "" {
		return s.httpServer.ListenAndServeTLS(s.tlsCertFile, s.tlsKeyFile)
	}

	// Start server without TLS
	return s.httpServer.ListenAndServe()
}

// Shutdown gracefully shuts down the server
func (s *OAuthHTTPServer) Shutdown(ctx context.Context) error {
	// Stop the OAuth handler's background services
	if s.oauthHandler != nil {
		s.oauthHandler.Stop()
	}

	// Shutdown HTTP server
	if s.httpServer != nil {
		return s.httpServer.Shutdown(ctx)
	}
	return nil
}

// GetOAuthHandler returns the OAuth handler for testing or direct access
func (s *OAuthHTTPServer) GetOAuthHandler() *oauth.Handler {
	return s.oauthHandler
}

// SetHealthChecker sets the health checker for health check endpoints.
func (s *OAuthHTTPServer) SetHealthChecker(hc *HealthChecker) {
	s.healthChecker = hc
}

// SetMetrics sets the metrics instance for HTTP instrumentation.
func (s *OAuthHTTPServer) SetMetrics(m *instrumentation.Metrics) {
	s.metrics = m
}

// responseWriter wraps http.ResponseWriter to capture the status code
// and prevent duplicate WriteHeader calls.
type responseWriter struct {
	http.ResponseWriter
	statusCode    int
	headerWritten bool
}

// newResponseWriter creates a responseWriter with a default 200 status code
func newResponseWriter(w http.ResponseWriter) *responseWriter {
	return &responseWriter{ResponseWriter: w, statusCode: http.StatusOK}
}

// WriteHeader captures the status code and forwards to the underlying writer.
// Subsequent calls are ignored to prevent "superfluous response.WriteHeader" errors.
func (rw *responseWriter) WriteHeader(code int) {
	if rw.headerWritten {
		return
	}
	rw.headerWritten = true
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
}

// Write writes the response body. If WriteHeader has not been called,
// it implicitly calls WriteHeader with the default status code (200 OK).
func (rw *responseWriter) Write(b []byte) (int, error) {
	if !rw.headerWritten {
		rw.WriteHeader(rw.statusCode)
	}
	return rw.ResponseWriter.Write(b)
}

// Flush sends buffered data to the client, writing the header first as
// net/http does. mcp-go streams (SSE responses, subscriptions/listen) only
// when the writer it is handed implements http.Flusher; without this method
// the wrapper hides it, every subscriptions/listen is answered with HTTP 500
// and notifications sent during a request are dropped (#401).
func (rw *responseWriter) Flush() {
	if !rw.headerWritten {
		rw.WriteHeader(rw.statusCode)
	}
	_ = http.NewResponseController(rw.ResponseWriter).Flush()
}

// Unwrap returns the underlying writer, so http.ResponseController reaches
// its deadlines and flushing through this wrapper.
func (rw *responseWriter) Unwrap() http.ResponseWriter {
	return rw.ResponseWriter
}

// instrumentationMiddleware records HTTP request metrics for all requests
func (s *OAuthHTTPServer) instrumentationMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip if metrics not configured
		if s.metrics == nil {
			next.ServeHTTP(w, r)
			return
		}

		start := time.Now()
		rw := newResponseWriter(w)

		next.ServeHTTP(rw, r)

		// Record HTTP request metrics
		if isListenStream(r) {
			s.metrics.RecordHTTPListenStream(r.Context(), r.Method, r.URL.Path, rw.statusCode)
			return
		}
		duration := time.Since(start)
		s.metrics.RecordHTTPRequest(r.Context(), r.Method, r.URL.Path, rw.statusCode, duration)
	})
}

// isListenStream reports whether r opens a server-to-client notification
// stream, which stays open until the client or a proxy closes it: a
// subscriptions/listen POST (MCP 2026-07-28, which requires the Mcp-Method
// header and has mcp-go check it against the body), or a GET asking for an
// SSE stream (the listener of earlier protocol versions). muster opens a
// subscriptions/listen on every connection; behind a gateway with a request
// timeout, each one lasts exactly that timeout.
func isListenStream(r *http.Request) bool {
	if r.Header.Get(mcp.HeaderMethod) == string(mcp.MethodSubscriptionsListen) {
		return true
	}
	return r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/event-stream")
}

// oauthInstrumentationWrapper wraps the OAuth token validation middleware to record auth metrics
func (s *OAuthHTTPServer) oauthInstrumentationWrapper(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Track auth validation result using response status
		rw := newResponseWriter(w)

		// Track active sessions (concurrent authenticated requests)
		if s.metrics != nil {
			s.metrics.IncrementActiveSessions(r.Context())
			defer s.metrics.DecrementActiveSessions(r.Context())
		}

		handler.ServeHTTP(rw, r)

		// Record OAuth auth metrics based on response status
		if s.metrics != nil {
			if rw.statusCode == http.StatusUnauthorized || rw.statusCode == http.StatusForbidden {
				s.metrics.RecordOAuthAuth(r.Context(), instrumentation.OAuthResultFailure)
			} else if rw.statusCode >= 200 && rw.statusCode < 400 {
				s.metrics.RecordOAuthAuth(r.Context(), instrumentation.OAuthResultSuccess)
			}
		}
	})
}

// createHTTPContextFunc creates an HTTPContextFunc that copies the Google access token
// from the HTTP request context (set by SSO middleware) to mcp-go's internal context.
//
// This is necessary because mcp-go creates its own context for tool execution and
// doesn't automatically inherit values from the HTTP request context. Without this,
// MCP tools wouldn't have access to the Google access token.
//
// The function mirrors mcp-kubernetes's createHTTPContextFunc pattern, enabling
// consistent token propagation across both projects.
func (s *OAuthHTTPServer) createHTTPContextFunc() func(ctx context.Context, r *http.Request) context.Context {
	return func(ctx context.Context, r *http.Request) context.Context {
		// The access token was set in r.Context() by SSOAccessTokenMiddleware
		// via oauth.ContextWithGoogleAccessToken()
		accessToken, ok := oauth.GetGoogleAccessTokenFromContext(r.Context())
		if ok && accessToken != "" {
			s.logger.Debug("HTTPContextFunc: propagating Google access token to mcp-go context")
			return oauth.ContextWithGoogleAccessToken(ctx, accessToken)
		}

		// Also propagate user info for tools that need it
		userInfo, ok := oauth.GetUserFromContext(r.Context())
		if ok && userInfo != nil {
			s.logger.Debug("HTTPContextFunc: propagating user info to mcp-go context",
				"email_hash", hashEmailForLog(userInfo.Email))
			ctx = oauth.ContextWithUserInfo(ctx, userInfo)
		}

		s.logger.Debug("HTTPContextFunc: no Google access token in request context to propagate")
		return ctx
	}
}

// hashEmailForLog returns a partially masked version of the email for logging.
// This prevents PII leakage in logs while still allowing correlation.
func hashEmailForLog(email string) string {
	if email == "" {
		return ""
	}
	if len(email) <= 8 {
		return "***"
	}
	localPart, domain, found := strings.Cut(email, "@")
	if !found || localPart == "" || domain == "" {
		return "***"
	}
	if len(localPart) <= 2 {
		return localPart + "***@" + domain
	}
	return localPart[:2] + "***@" + domain
}

// validateHTTPSRequirement ensures OAuth 2.1 HTTPS compliance
// Allows HTTP only for loopback addresses (localhost, 127.0.0.1, ::1)
func validateHTTPSRequirement(baseURL string) error {
	if baseURL == "" {
		return fmt.Errorf("base URL cannot be empty")
	}

	// Parse URL to properly validate scheme and host
	u, err := url.Parse(baseURL)
	if err != nil {
		return fmt.Errorf("invalid base URL: %w", err)
	}

	// Allow HTTP only for loopback addresses
	if u.Scheme == "http" {
		host := u.Hostname()
		if host != "localhost" && host != "127.0.0.1" && host != "::1" {
			return fmt.Errorf("OAuth 2.1 requires HTTPS for production (got: %s). Use HTTPS or localhost for development", baseURL)
		}
	} else if u.Scheme != "https" {
		return fmt.Errorf("invalid URL scheme: %s. Must be http (localhost only) or https", u.Scheme)
	}

	return nil
}
