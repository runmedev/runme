package iam

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/runmedev/runme/v3/pkg/agent/api"
	"github.com/runmedev/runme/v3/pkg/agent/config"
)

func testStaticKey(t *testing.T, kid string) (*ecdsa.PrivateKey, config.StaticOIDCKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "client public.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o600))
	return key, config.StaticOIDCKey{
		Kid: kid, Algorithm: "ES256", PublicKeyFile: path,
		Subject: "desktop", Principal: "notebook-user",
	}
}

func TestStaticOIDC(t *testing.T) {
	key, pinned := testStaticKey(t, "first")
	rotated, second := testStaticKey(t, "second")
	cfg := &config.StaticOIDCConfig{
		Issuer: "urn:runme:desktop", Audience: "urn:runme:runner",
		Keys: []config.StaticOIDCKey{pinned, second},
	}
	oidc, err := NewOIDC(&config.OIDCConfig{Static: cfg})
	require.NoError(t, err)
	require.True(t, oidc.DoClientExchange())

	now := time.Now().Unix()
	base := func() jwt.MapClaims {
		return jwt.MapClaims{
			"iss": cfg.Issuer, "aud": cfg.Audience, "sub": pinned.Subject,
			"iat": now, "nbf": now, "exp": now + 300,
			"email": "admin", "role": api.RunnerUserRole,
		}
	}
	sign := func(key *ecdsa.PrivateKey, kid string, claims jwt.MapClaims) string {
		t.Helper()
		token := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
		if kid != "" {
			token.Header["kid"] = kid
		}
		raw, err := token.SignedString(key)
		require.NoError(t, err)
		return raw
	}

	// A signed email or role must not override the configured identity.
	checker, err := NewChecker(api.IAMPolicy{Bindings: []api.IAMBinding{
		{Role: api.ParserUserRole, Members: []api.Member{{Kind: api.UserKind, Name: pinned.Principal}}},
		{Role: api.RunnerUserRole, Members: []api.Member{{Kind: api.UserKind, Name: "admin"}}},
	}})
	require.NoError(t, err)
	valid := sign(key, pinned.Kid, base())
	for _, raw := range []string{valid, sign(rotated, second.Kid, base())} {
		auth := &AuthContext{OIDC: oidc, Checker: checker, Role: api.ParserUserRole}
		_, err := auth.AuthorizeBearerToken(t.Context(), "Bearer "+raw)
		require.NoError(t, err)
		auth.Role = api.RunnerUserRole
		_, err = auth.AuthorizeBearerToken(t.Context(), "Bearer "+raw)
		require.ErrorIs(t, err, ErrRoleDenied)
	}

	for _, field := range []string{"iss", "aud", "sub", "iat", "nbf", "exp"} {
		t.Run("missing_"+field, func(t *testing.T) {
			c := base()
			delete(c, field)
			_, err := oidc.verifyToken(sign(key, pinned.Kid, c))
			require.Error(t, err)
		})
	}
	for name, changes := range map[string]jwt.MapClaims{
		"issuer":     {"iss": "other"},
		"audience":   {"aud": "other"},
		"subject":    {"sub": "other"},
		"expired":    {"iat": now - 200, "nbf": now - 200, "exp": now - 30},
		"future_iat": {"iat": now + 100},
		"future_nbf": {"nbf": now + 100},
		"lifetime":   {"exp": now + 301},
		"malformed":  {"exp": "bad"},
	} {
		t.Run(name, func(t *testing.T) {
			c := base()
			for k, v := range changes {
				c[k] = v
			}
			_, err := oidc.verifyToken(sign(key, pinned.Kid, c))
			require.Error(t, err)
		})
	}
	for _, raw := range []string{
		sign(key, "", base()), sign(key, "unknown", base()), sign(key, second.Kid, base()),
	} {
		_, err := oidc.verifyToken(raw)
		require.Error(t, err)
	}
	_, err = (&AuthContext{OIDC: oidc}).AuthorizeBearerToken(t.Context(), "Bearer invalid")
	require.ErrorIs(t, err, ErrPrincipalExtraction)

	// Authenticate each channels handshake while preserving the lifetime of
	// the underlying request, which may cover a long-running cell.
	middleware, err := NewAuthMiddleware(oidc)
	require.NoError(t, err)
	handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, bounded := r.Context().Deadline()
		require.False(t, bounded)
		w.WriteHeader(http.StatusNoContent)
	}))
	r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/channels?authorization="+url.QueryEscape("Bearer "+valid), nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	require.Equal(t, http.StatusNoContent, w.Code)
}

func TestStaticOIDCConfiguration(t *testing.T) {
	_, key := testStaticKey(t, "first")
	cfg := config.StaticOIDCConfig{Issuer: "issuer", Audience: "audience", Keys: []config.StaticOIDCKey{key}}
	for _, mixed := range []*config.OIDCConfig{
		{Static: &cfg, Google: &config.GoogleOIDCConfig{}},
		{Static: &cfg, Generic: &config.GenericOIDCConfig{}},
	} {
		_, err := NewOIDC(mixed)
		require.Error(t, err)
	}
	for name, change := range map[string]func(*config.StaticOIDCConfig){
		"missing issuer":        func(c *config.StaticOIDCConfig) { c.Issuer = "" },
		"missing audience":      func(c *config.StaticOIDCConfig) { c.Audience = "" },
		"missing key":           func(c *config.StaticOIDCConfig) { c.Keys = nil },
		"repeated kid":          func(c *config.StaticOIDCConfig) { c.Keys = append(c.Keys, key) },
		"unsupported algorithm": func(c *config.StaticOIDCConfig) { c.Keys[0].Algorithm = "ES384" },
		"relative path":         func(c *config.StaticOIDCConfig) { c.Keys[0].PublicKeyFile = "public.pem" },
		"missing principal":     func(c *config.StaticOIDCConfig) { c.Keys[0].Principal = "" },
		"missing subject":       func(c *config.StaticOIDCConfig) { c.Keys[0].Subject = "" },
		"unbounded lifetime":    func(c *config.StaticOIDCConfig) { c.MaxTokenLifetimeSeconds = 3601 },
		"excessive skew":        func(c *config.StaticOIDCConfig) { c.ClockSkewSeconds = 61 },
	} {
		t.Run(name, func(t *testing.T) {
			c := cfg
			c.Keys = []config.StaticOIDCKey{key}
			change(&c)
			_, err := NewOIDC(&config.OIDCConfig{Static: &c})
			require.Error(t, err)
		})
	}
}
