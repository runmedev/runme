package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/genproto/googleapis/rpc/code"

	"github.com/runmedev/runme/v3/api/gen/proto/go/runme/parser/v1/parserv1connect"
	"github.com/runmedev/runme/v3/pkg/agent/config"
	"github.com/runmedev/runme/v3/pkg/agent/runme/stream"
)

func TestStaticRunnerAuthentication(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)
	dir := t.TempDir()
	path := filepath.Join(dir, "desktop public.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o600))

	// Exercise the same configuration loader used by runme agent serve.
	yaml := fmt.Sprintf(`
assistantServer:
  runnerService: true
  jupyterService: true
  parserService: true
  oidc:
    static:
      issuer: urn:runme:desktop
      audience: urn:runme:runner
      keys:
        - kid: desktop-v1
          algorithm: ES256
          publicKeyFile: %q
          subject: desktop
          principal: notebook-user
iamPolicy:
  bindings:
    - role: role/runner.user
      members: [{kind: user, name: notebook-user}]
`, path)
	cfgFile := filepath.Join(dir, "runner.yaml")
	require.NoError(t, os.WriteFile(cfgFile, []byte(yaml), 0o600))
	v := viper.New()
	v.SetConfigFile(cfgFile)
	app, err := config.NewAppConfig("runme-static-test", config.WithViperInstance(v, nil))
	require.NoError(t, err)
	cfg := app.GetConfig()
	s, err := NewServer(Options{Server: cfg.AssistantServer, IAMPolicy: cfg.IAMPolicy, ConfigDir: dir})
	require.NoError(t, err)
	handler, err := s.BuildHandler()
	require.NoError(t, err)
	// No client needs to reconnect after this test.
	stream.WithClientGracePeriod(0)(s.wsHandler)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, s.wsHandler.Shutdown(ctx))
		require.NoError(t, s.jupyterManager.Close(ctx))
	})

	now := time.Now().Unix()
	token := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"iss": "urn:runme:desktop", "aud": "urn:runme:runner", "sub": "desktop",
		"iat": now, "nbf": now, "exp": now + 300,
	})
	token.Header["kid"] = "desktop-v1"
	raw, err := token.SignedString(key)
	require.NoError(t, err)
	auth := "Bearer " + raw
	channels := jupyterKernelsRoute + "/missing/channels"
	for _, tc := range []struct {
		name, path, header string
		want               int
	}{
		{"no login", "/oidc/login", "", http.StatusNotFound},
		{"missing", jupyterKernelsRoute, "", http.StatusUnauthorized},
		{"bad signature", jupyterKernelsRoute, auth + "bad", http.StatusUnauthorized},
		{"list kernels", jupyterKernelsRoute, auth, http.StatusOK},
		{"channels without auth", channels, "", http.StatusUnauthorized},
		// Only authenticated callers reach the kernel lookup.
		{"channels with auth", channels + "?authorization=" + url.QueryEscape(auth), "", http.StatusNotFound},
		{"parser role required", parserv1connect.ParserServiceDeserializeProcedure, auth, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.header != "" {
				request.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, request)
			require.Equal(t, tc.want, rec.Code)
		})
	}

	// Runme WebSockets authorize every application message in-band.
	ts := httptest.NewServer(handler)
	defer ts.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/ws?id=stream&runID=run", nil)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	sc := stream.NewConnection(conn)
	require.NoError(t, conn.WriteJSON(map[string]any{
		"knownId": "cell", "runId": "run", "authorization": auth,
		"openRunRequest": map[string]string{"intent": "RUN_INTENT_START"},
	}))
	opened, err := sc.ReadWebsocketResponse(t.Context())
	require.NoError(t, err)
	require.NotNil(t, opened.GetOpenRunResponse())
	require.NoError(t, conn.WriteJSON(map[string]string{"knownId": "cell", "runId": "run"}))
	denied, err := sc.ReadWebsocketResponse(t.Context())
	require.NoError(t, err)
	require.Equal(t, code.Code_PERMISSION_DENIED, denied.GetStatus().GetCode())
}

// Query credentials accepted by shared auth must not enter wildcard CORS diagnostics.
func TestCORSDoesNotLogAuthorizationQuery(t *testing.T) {
	core, logs := observer.New(zapcore.Level(-10))
	restore := zap.ReplaceGlobals(zap.New(core))
	t.Cleanup(restore)
	h := SetOriginHeader(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	r := httptest.NewRequest(http.MethodGet, "http://localhost:9988"+jupyterKernelsRoute+"?authorization=Bearer+secret-credential", nil)
	r.Header.Set("Origin", "http://localhost:5173")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	require.Equal(t, http.StatusNoContent, w.Code)
	require.NotEmpty(t, logs.All())
	for _, entry := range logs.All() {
		require.NotContains(t, entry.ContextMap(), "url")
		require.NotContains(t, entry.Message, "secret-credential")
		for _, value := range entry.ContextMap() {
			require.NotContains(t, fmt.Sprint(value), "secret-credential")
		}
	}
}
