package iam

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/runmedev/runme/v3/pkg/agent/config"
)

// staticClaims carries an authenticated principal separately from untrusted
// email/role claims. Only the verifier can populate principal.
type staticClaims struct {
	jwt.RegisteredClaims
	principal string
}

type pinnedKey struct {
	key       *ecdsa.PublicKey
	subject   string
	principal string
}

type staticVerifier struct {
	parser   *jwt.Parser
	lifetime time.Duration
	keys     map[string]pinnedKey
}

func newStaticVerifier(cfg *config.StaticOIDCConfig) (*staticVerifier, error) {
	lifetime := cfg.MaxTokenLifetimeSeconds
	if lifetime == 0 {
		lifetime = 300
	}
	if strings.TrimSpace(cfg.Issuer) == "" || strings.TrimSpace(cfg.Audience) == "" || len(cfg.Keys) == 0 {
		return nil, fmt.Errorf("static OIDC requires issuer, audience and at least one key")
	}
	if lifetime < 1 || lifetime > 3600 || cfg.ClockSkewSeconds < 0 || cfg.ClockSkewSeconds > 60 {
		return nil, fmt.Errorf("static OIDC requires a maximum lifetime of 1–3600 seconds and clock skew of 0–60 seconds")
	}
	v := &staticVerifier{
		parser: jwt.NewParser(
			jwt.WithValidMethods([]string{jwt.SigningMethodES256.Alg()}),
			jwt.WithIssuer(cfg.Issuer),
			jwt.WithAudience(cfg.Audience),
			jwt.WithExpirationRequired(),
			jwt.WithNotBeforeRequired(),
			jwt.WithIssuedAt(),
			jwt.WithLeeway(time.Duration(cfg.ClockSkewSeconds)*time.Second),
		),
		lifetime: time.Duration(lifetime) * time.Second,
		keys:     make(map[string]pinnedKey, len(cfg.Keys)),
	}
	for _, k := range cfg.Keys {
		if strings.TrimSpace(k.Kid) == "" || k.Algorithm != jwt.SigningMethodES256.Alg() ||
			strings.TrimSpace(k.Subject) == "" || strings.TrimSpace(k.Principal) == "" || !filepath.IsAbs(k.PublicKeyFile) {
			return nil, fmt.Errorf("static OIDC keys require kid, ES256, subject, principal and an absolute publicKeyFile")
		}
		if _, exists := v.keys[k.Kid]; exists {
			return nil, fmt.Errorf("duplicate static OIDC kid %q", k.Kid)
		}
		pem, err := os.ReadFile(k.PublicKeyFile)
		if err != nil {
			return nil, fmt.Errorf("read static OIDC public key: %w", err)
		}
		publicKey, err := jwt.ParseECPublicKeyFromPEM(pem)
		if err != nil || publicKey.Curve != elliptic.P256() {
			return nil, fmt.Errorf("static OIDC requires a P-256 public PEM key")
		}
		v.keys[k.Kid] = pinnedKey{key: publicKey, subject: k.Subject, principal: k.Principal}
	}
	return v, nil
}

func (v *staticVerifier) verify(raw string) (*jwt.Token, error) {
	claims := &staticClaims{}
	var key pinnedKey
	token, err := v.parser.ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) {
		kid, ok := t.Header["kid"].(string)
		if !ok {
			return nil, fmt.Errorf("missing key id")
		}
		key, ok = v.keys[kid]
		if !ok {
			return nil, fmt.Errorf("unknown key id")
		}
		return key.key, nil
	})
	// Keep all rejection messages independent of JWT bytes and caller claims.
	if err != nil || token == nil || !token.Valid {
		return nil, fmt.Errorf("invalid runner credential")
	}
	// WithIssuedAt checks an iat if present. Require it to bound the total lifetime.
	if claims.IssuedAt == nil || claims.Subject != key.subject ||
		!claims.ExpiresAt.After(claims.IssuedAt.Time) || !claims.ExpiresAt.After(claims.NotBefore.Time) ||
		claims.ExpiresAt.Sub(claims.IssuedAt.Time) > v.lifetime {
		return nil, fmt.Errorf("invalid runner credential claims")
	}
	claims.principal = key.principal
	return token, nil
}
