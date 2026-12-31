package api

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/dbaseqp/Quotient/engine"
	"github.com/dbaseqp/Quotient/engine/config"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func TestOIDCCallbackSeparatesSessionsAndLogout(t *testing.T) {
	const issuer = "https://issuer.example"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	codec := base64.RawURLEncoding
	tokens := make(map[string]string)
	for _, role := range []string{"red", "admin", "inject"} {
		claims, err := json.Marshal(map[string]any{
			"iss": issuer, "aud": "quotient", "sub": role + "-subject",
			"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
			"preferred_username": "display-name", "groups": []string{role}, "nonce": role + "-nonce",
		})
		require.NoError(t, err)
		message := codec.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." + codec.EncodeToString(claims)
		hash := sha256.Sum256([]byte(message))
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hash[:])
		require.NoError(t, err)
		tokens[role] = message + "." + codec.EncodeToString(sig)
	}
	client := &http.Client{Transport: sessionFixtureTransport(func(r *http.Request) (*http.Response, error) {
		code := r.FormValue("code")
		require.NotEmpty(t, tokens[code])
		require.Equal(t, code+"-verifier", r.FormValue("code_verifier"))
		body, err := json.Marshal(map[string]string{"access_token": "fixture", "refresh_token": "fixture", "id_token": tokens[code]})
		require.NoError(t, err)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	})}

	store := &fakeRedis{sessions: make(map[string]string)}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1})
	rdb.AddHook(store)
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	cfg := config.OIDCAuthConfig{OIDCEnabled: true, OIDCRedGroups: []string{"red"}, OIDCAdminGroups: []string{"admin"}, OIDCRefreshTokenExpiryAdmin: 172800, OIDCInjectGroups: []string{"inject"}}
	a := NewAPI(config.NewLive(&config.ConfigSettings{OIDCSettings: cfg}), &engine.ScoringEngine{RedisClient: rdb})
	a.oidc = &oidcState{
		oauth2Config: &oauth2.Config{ClientID: "quotient", Endpoint: oauth2.Endpoint{TokenURL: issuer + "/token", AuthStyle: oauth2.AuthStyleInHeader}},
		oidcVerifier: oidc.NewVerifier(issuer, &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}}, &oidc.Config{ClientID: "quotient"}),
		oidcSessions: make(map[string]*oidcSession),
	}
	for role := range tokens {
		a.oidc.oidcSessions[role] = &oidcSession{State: role, Nonce: role + "-nonce", CodeVerifier: role + "-verifier", CreatedAt: time.Now()}
	}
	callback := func(role string, status int) *http.Cookie {
		t.Helper()
		q := url.Values{"state": {role}, "code": {role}}
		req := httptest.NewRequestWithContext(context.WithValue(t.Context(), oauth2.HTTPClient, client), http.MethodGet, "/auth/oidc/callback?"+q.Encode(), nil)
		req.AddCookie(&http.Cookie{Name: "oidc_state", Value: role})
		rec := httptest.NewRecorder()
		a.OIDCCallbackHandler(rec, req)
		require.Equal(t, status, rec.Code, rec.Body.String())
		for _, cookie := range rec.Result().Cookies() {
			if cookie.Name == COOKIENAME {
				return cookie
			}
		}
		return nil
	}
	redCookie := callback("red", http.StatusSeeOther)
	adminCookie := callback("admin", http.StatusSeeOther)
	require.NotNil(t, redCookie)
	require.NotNil(t, adminCookie)
	require.Equal(t, 172800, adminCookie.MaxAge)
	red, ok, _ := authenticateOIDC(t, a, redCookie)
	require.True(t, ok)
	require.Equal(t, "display-name", red.Username)
	require.Equal(t, []string{"red"}, red.Roles)
	admin, ok, _ := authenticateOIDC(t, a, adminCookie)
	require.True(t, ok)
	require.Equal(t, red.Username, admin.Username)
	require.Equal(t, []string{"admin"}, admin.Roles)

	req := httptest.NewRequest(http.MethodPost, "/api/logout", nil)
	req.AddCookie(redCookie)
	logout := a.OIDCLogout(func(http.ResponseWriter, *http.Request) { t.Fatal("OIDC logout fell back to identity resolution") }, nil)
	store.down = true
	failedLogout := httptest.NewRecorder()
	logout(failedLogout, req)
	require.Equal(t, http.StatusInternalServerError, failedLogout.Code)
	require.Empty(t, failedLogout.Result().Cookies())
	store.down = false
	rec := httptest.NewRecorder()
	logout(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, -1, rec.Result().Cookies()[0].MaxAge)
	_, ok, cleared := authenticateOIDC(t, a, redCookie)
	require.False(t, ok)
	require.True(t, cleared)
	_, ok, _ = authenticateOIDC(t, a, adminCookie)
	require.True(t, ok)

	store.down = true
	require.Nil(t, callback("inject", http.StatusInternalServerError), "failed persistence must not issue a session cookie")
}

type sessionFixtureTransport func(*http.Request) (*http.Response, error)

func (f sessionFixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
