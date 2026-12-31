package api

import (
	"container/list"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/dbaseqp/Quotient/engine/config"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func TestOIDCPendingAdmissionAndExpiry(t *testing.T) {
	a := &API{
		conf: config.NewLive(&config.ConfigSettings{OIDCSettings: config.OIDCAuthConfig{OIDCEnabled: true}}),
		oidc: &oidcState{
			oauth2Config: &oauth2.Config{Endpoint: oauth2.Endpoint{AuthURL: "https://issuer.example/authorize"}},
			oidcSessions: make(map[string]*list.Element),
		},
	}
	for i := range maxOIDCPending - 1 {
		require.True(t, a.oidc.rememberPending(strconv.Itoa(i), "fixture", "fixture"))
	}
	start := func() *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		a.OIDCLoginHandler(rec, httptest.NewRequest(http.MethodGet, "/auth/oidc/login", nil))
		return rec
	}
	callback := func(cookie *http.Cookie) string {
		t.Helper()
		q := url.Values{"state": {cookie.Value}, "error": {"access_denied"}}
		req := httptest.NewRequest(http.MethodGet, "/auth/oidc/callback?"+q.Encode(), nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		a.OIDCCallbackHandler(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		return rec.Body.String()
	}

	head := httptest.NewRecorder()
	a.OIDCLoginHandler(head, httptest.NewRequest(http.MethodHead, "/auth/oidc/login", nil))
	require.Equal(t, http.StatusMethodNotAllowed, head.Code)
	require.Empty(t, head.Header().Get("Set-Cookie"))

	admitted := start()
	require.Equal(t, http.StatusFound, admitted.Code)
	cookies := admitted.Result().Cookies()
	require.Len(t, cookies, 1)
	location, err := url.Parse(admitted.Header().Get("Location"))
	require.NoError(t, err)
	require.Equal(t, cookies[0].Value, location.Query().Get("state"))
	require.NotEmpty(t, location.Query().Get("nonce"))
	require.NotEmpty(t, location.Query().Get("code_challenge"))
	require.Equal(t, "S256", location.Query().Get("code_challenge_method"))

	rejected := start()
	require.Equal(t, http.StatusServiceUnavailable, rejected.Code)
	require.Empty(t, rejected.Result().Cookies())
	require.NotNil(t, a.oidc.takePending("0"))
	require.Equal(t, http.StatusServiceUnavailable, start().Code, "an ongoing callback still owns its slot")
	a.oidc.finishPending()
	require.Equal(t, http.StatusFound, start().Code)
	require.Contains(t, callback(cookies[0]), "Authentication failed")
	require.Contains(t, callback(cookies[0]), "Invalid authentication session")

	next := start()
	require.Equal(t, http.StatusFound, next.Code)
	nextCookie := next.Result().Cookies()[0]
	a.oidc.oidcSessions[nextCookie.Value].Value.(*oidcSession).CreatedAt = time.Now().Add(-oidcPendingTTL)
	require.Contains(t, callback(nextCookie), "Invalid authentication session")
	require.Equal(t, http.StatusFound, start().Code, "expired transaction must release its slot")
	// Expiry must also release capacity when the browser never returns.
	a.oidc.pendingOrder.Front().Value.(*oidcSession).CreatedAt = time.Now().Add(-oidcPendingTTL)
	require.Equal(t, http.StatusFound, start().Code)
	require.Len(t, a.oidc.oidcSessions, maxOIDCPending)
}

func TestOIDCCallbackExchangeUsesTransactionDeadline(t *testing.T) {
	a := &API{
		conf: config.NewLive(&config.ConfigSettings{OIDCSettings: config.OIDCAuthConfig{OIDCEnabled: true}}),
		oidc: &oidcState{
			oauth2Config: &oauth2.Config{Endpoint: oauth2.Endpoint{TokenURL: "https://issuer.example/token", AuthStyle: oauth2.AuthStyleInHeader}},
			oidcSessions: make(map[string]*list.Element),
		},
	}
	require.True(t, a.oidc.rememberPending("fixture", "fixture-nonce", "fixture-verifier"))
	session := a.oidc.oidcSessions["fixture"].Value.(*oidcSession)
	client := &http.Client{Transport: pendingFixtureTransport(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		require.True(t, ok)
		require.Equal(t, session.CreatedAt.Add(oidcPendingTTL), deadline)
		require.Equal(t, session.CodeVerifier, r.FormValue("code_verifier"))
		return nil, errors.New("fixture provider unavailable")
	})}
	ctx := context.WithValue(t.Context(), oauth2.HTTPClient, client)
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/auth/oidc/callback?state=fixture&code=fixture", nil)
	req.AddCookie(&http.Cookie{Name: "oidc_state", Value: "fixture"})
	rec := httptest.NewRecorder()
	a.OIDCCallbackHandler(rec, req)
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Contains(t, rec.Body.String(), "Failed to complete authentication")
}

type pendingFixtureTransport func(*http.Request) (*http.Response, error)

func (f pendingFixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
