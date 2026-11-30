package server

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"spm-platform/api/internal/auth"
	"spm-platform/api/internal/search"
	"spm-platform/api/internal/webhook"
)

const securityTestSecret = "security-regression-test-secret"

// securityToken issues a JWT for the security regression tests. The JWT secret
// is set per test so the middleware and the token agree.
func securityToken(t *testing.T, role string) string {
	t.Helper()
	t.Setenv("JWT_SECRET", securityTestSecret)
	token, err := auth.IssueToken("security-user", role, nil, securityTestSecret, 1)
	require.NoError(t, err)
	return token
}

// securityRequest builds a request for a registered route, substituting every
// Gin path parameter with a harmless value. Authorization middleware runs
// before handlers, so the substituted IDs never reach a database.
func securityRequest(route Route, token string) *http.Request {
	req := httptest.NewRequest(route.Method, ginParam.ReplaceAllString(route.Path, "x"), nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

func serveSecurityRequest(engine *gin.Engine, req *http.Request) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, req)
	return recorder
}

// TestEveryNonPublicRouteRejectsAnonymous is the route-level negative
// authorization gate. It binds the real router with empty handlers: every
// request must be rejected by the authentication middleware before a handler
// could run, so a nil handler is never reached.
func TestEveryNonPublicRouteRejectsAnonymous(t *testing.T) {
	t.Setenv("JWT_SECRET", securityTestSecret)
	gin.SetMode(gin.TestMode)

	engine := gin.New()
	Register(engine, Handlers{})

	checked := 0
	for _, route := range Routes() {
		if route.Auth == AuthPublic {
			continue
		}
		checked++
		recorder := serveSecurityRequest(engine, securityRequest(route, ""))
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("%s %s (%s) without a token: status = %d, want %d",
				route.Method, route.Path, route.Auth, recorder.Code, http.StatusUnauthorized)
		}
	}
	if checked == 0 {
		t.Fatal("no non-public routes were checked")
	}
}

// TestPublicRoutesAreExplicitAllowlist prevents a new route from becoming
// anonymously reachable by accident. The only public surface is health,
// credential bootstrap and signed webhook delivery.
func TestPublicRoutesAreExplicitAllowlist(t *testing.T) {
	allowed := map[string]bool{
		"GET /health":                  true,
		"GET /health/live":             true,
		"GET /health/ready":            true,
		"POST /api/v1/auth/login":      true,
		"POST /api/v1/auth/refresh":    true,
		"POST /api/v1/webhooks/gitea":  true,
		"POST /api/v1/webhooks/argocd": true,
		"POST /api/v1/webhooks/git/{}": true,
		"POST /api/v1/webhooks/ci/{}":  true,
		"POST /api/v1/webhooks/cd/{}":  true,
	}

	for _, route := range Routes() {
		if route.Auth != AuthPublic {
			continue
		}
		key := routeKeyf(route.Method, normalizePath(route.Path))
		if !allowed[key] {
			t.Errorf("unexpected public route: %s", key)
			continue
		}
		delete(allowed, key)
	}
	for key := range allowed {
		t.Errorf("expected public route is missing: %s", key)
	}
}

// TestAdminRoutesRejectMembers proves the global admin gate is enforced on
// every administration route, not only in the UI.
func TestAdminRoutesRejectMembers(t *testing.T) {
	t.Setenv("JWT_SECRET", securityTestSecret)
	gin.SetMode(gin.TestMode)

	engine := gin.New()
	Register(engine, Handlers{})
	token := securityToken(t, auth.RoleMember)

	checked := 0
	for _, route := range Routes() {
		if route.Auth != AuthAdmin {
			continue
		}
		checked++
		recorder := serveSecurityRequest(engine, securityRequest(route, token))
		if recorder.Code != http.StatusForbidden {
			t.Errorf("%s %s as member: status = %d, want %d",
				route.Method, route.Path, recorder.Code, http.StatusForbidden)
		}
	}
	if checked == 0 {
		t.Fatal("no admin routes were checked")
	}
}

// TestProjectCreationRejectsReadOnlyRoles proves the one non-admin,
// non-project route keeps its role gate. A positive member request is not sent
// because the handler is intentionally absent in this metadata-level harness.
func TestProjectCreationRejectsReadOnlyRoles(t *testing.T) {
	t.Setenv("JWT_SECRET", securityTestSecret)
	gin.SetMode(gin.TestMode)

	engine := gin.New()
	Register(engine, Handlers{})

	for _, role := range []string{auth.RoleViewer} {
		token := securityToken(t, role)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects", strings.NewReader(`{"name":"x"}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		recorder := serveSecurityRequest(engine, req)
		assert.Equal(t, http.StatusForbidden, recorder.Code, "role %s", role)
	}
}

// TestAuthIsHeaderOnly pins the CSRF-relevant property: credentials are
// accepted only from the Authorization Bearer header. Query parameters,
// cookies, alternate headers and non-Bearer schemes must never authenticate a
// request, so a cross-site form post cannot carry ambient credentials.
func TestAuthIsHeaderOnly(t *testing.T) {
	t.Setenv("JWT_SECRET", securityTestSecret)
	gin.SetMode(gin.TestMode)

	engine := gin.New()
	Register(engine, Handlers{})
	token := securityToken(t, auth.RoleMember)
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("security-user:"+token))

	cases := []struct {
		name   string
		mutate func(*http.Request)
	}{
		{
			name: "query parameter",
			mutate: func(req *http.Request) {
				query := req.URL.Query()
				query.Set("token", token)
				req.URL.RawQuery = query.Encode()
			},
		},
		{
			name: "cookie token",
			mutate: func(req *http.Request) {
				req.AddCookie(&http.Cookie{Name: "token", Value: token})
			},
		},
		{
			name: "cookie authorization",
			mutate: func(req *http.Request) {
				req.AddCookie(&http.Cookie{Name: "Authorization", Value: "Bearer " + token})
			},
		},
		{
			name: "alternate header",
			mutate: func(req *http.Request) {
				req.Header.Set("X-Auth-Token", token)
			},
		},
		{
			name: "basic scheme",
			mutate: func(req *http.Request) {
				req.Header.Set("Authorization", basic)
			},
		},
		{
			name: "missing bearer prefix",
			mutate: func(req *http.Request) {
				req.Header.Set("Authorization", token)
			},
		},
		{
			name: "token signed with another secret",
			mutate: func(req *http.Request) {
				other, err := auth.IssueToken("security-user", auth.RoleMember, nil, "another-secret", 1)
				require.NoError(t, err)
				req.Header.Set("Authorization", "Bearer "+other)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
			tc.mutate(req)
			recorder := serveSecurityRequest(engine, req)
			assert.Equal(t, http.StatusUnauthorized, recorder.Code)
		})
	}
}

// TestOriginHeaderCannotBypassAuthorization proves the API does not reflect a
// caller Origin and does not advertise CORS credentials. A browser therefore
// cannot turn a cross-site request into an authenticated one.
func TestOriginHeaderCannotBypassAuthorization(t *testing.T) {
	t.Setenv("JWT_SECRET", securityTestSecret)
	gin.SetMode(gin.TestMode)

	engine := gin.New()
	Register(engine, Handlers{})
	member := securityToken(t, auth.RoleMember)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/users", nil)
	req.Header.Set("Authorization", "Bearer "+member)
	req.Header.Set("Origin", "https://evil.example")
	recorder := serveSecurityRequest(engine, req)
	require.Equal(t, http.StatusForbidden, recorder.Code)
	assert.Empty(t, recorder.Header().Get("Access-Control-Allow-Origin"))
	assert.Empty(t, recorder.Header().Get("Access-Control-Allow-Credentials"))

	preflight := httptest.NewRequest(http.MethodOptions, "/api/v1/auth/me", nil)
	preflight.Header.Set("Origin", "https://evil.example")
	preflight.Header.Set("Access-Control-Request-Method", http.MethodGet)
	preflightRecorder := serveSecurityRequest(engine, preflight)
	assert.NotEqual(t, http.StatusOK, preflightRecorder.Code)
	assert.Empty(t, preflightRecorder.Header().Get("Access-Control-Allow-Origin"))
}

// failingQuerier makes the real search route fail before any rows are needed.
// The handler still runs behind the real JWT and rate-limit middleware.
type failingQuerier struct{}

func (failingQuerier) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("search security test: database unavailable")
}

// TestLoginRateLimitBlocks exhausts the real login route. A malformed body
// returns 400 before any database access, so the limiter is the only stateful
// component involved.
func TestLoginRateLimitBlocks(t *testing.T) {
	t.Setenv("JWT_SECRET", securityTestSecret)
	gin.SetMode(gin.TestMode)

	engine := gin.New()
	Register(engine, Handlers{Auth: auth.NewHandler(nil, nil, nil)})

	for i := 0; i < loginRateLimit; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{`))
		recorder := serveSecurityRequest(engine, req)
		require.Equal(t, http.StatusBadRequest, recorder.Code, "request %d", i)
	}

	blocked := serveSecurityRequest(engine,
		httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{`)))
	require.Equal(t, http.StatusTooManyRequests, blocked.Code)
	assert.Contains(t, blocked.Body.String(), "RATE_LIMITED")
	assert.NotEmpty(t, blocked.Header().Get("Retry-After"))
}

// TestWebhookRateLimitBlocks exhausts the shared webhook budget with unsigned
// deliveries. The Gitea handler rejects the missing signature before touching
// the database, and the final request is stopped by the limiter before the
// unconfigured Argo CD handler is reached.
func TestWebhookRateLimitBlocks(t *testing.T) {
	t.Setenv("GITEA_WEBHOOK_SECRET", "expected-secret")
	gin.SetMode(gin.TestMode)

	engine := gin.New()
	Register(engine, Handlers{
		GiteaWebhook: webhook.NewGiteaHandler(nil, nil, nil, nil, nil),
	})

	for i := 0; i < webhookRateLimit; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/gitea", nil)
		req.Header.Set("X-Gitea-Event", "push")
		recorder := serveSecurityRequest(engine, req)
		require.Equal(t, http.StatusUnauthorized, recorder.Code, "request %d", i)
	}

	blocked := serveSecurityRequest(engine,
		httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/gitea", nil))
	require.Equal(t, http.StatusTooManyRequests, blocked.Code)

	// The same limiter instance is shared by every provider route, so rotating
	// providers must not reset the budget. These handlers are nil; the limiter
	// must abort before any of them is called.
	for _, path := range []string{
		"/api/v1/webhooks/gitea",
		"/api/v1/webhooks/argocd",
		"/api/v1/webhooks/git/github",
		"/api/v1/webhooks/ci/jenkins",
		"/api/v1/webhooks/cd/argocd",
	} {
		rotated := serveSecurityRequest(engine, httptest.NewRequest(http.MethodPost, path, nil))
		require.Equalf(t, http.StatusTooManyRequests, rotated.Code, "%s must share the webhook budget", path)
	}
}

// TestSearchRateLimitBlocks exercises the real search route. The injected
// querier fails, so the handler returns 500 without PostgreSQL, but the JWT and
// rate-limit middleware are the real ones registered by Register.
func TestSearchRateLimitBlocks(t *testing.T) {
	t.Setenv("JWT_SECRET", securityTestSecret)
	gin.SetMode(gin.TestMode)

	token := securityToken(t, auth.RoleMember)
	engine := gin.New()
	Register(engine, Handlers{Search: search.NewHandlerWithQuerier(failingQuerier{})})

	for i := 0; i < searchRateLimit; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/search?q=checkout", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		recorder := serveSecurityRequest(engine, req)
		require.Equal(t, http.StatusInternalServerError, recorder.Code, "request %d", i)
	}

	blocked := httptest.NewRequest(http.MethodGet, "/api/v1/search?q=checkout", nil)
	blocked.Header.Set("Authorization", "Bearer "+token)
	blockedRecorder := serveSecurityRequest(engine, blocked)
	require.Equal(t, http.StatusTooManyRequests, blockedRecorder.Code)
	assert.NotEmpty(t, blockedRecorder.Header().Get("Retry-After"))
}
