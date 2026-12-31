package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dbaseqp/Quotient/engine/config"
	"github.com/stretchr/testify/require"
)

func TestLocalSessionIsBoundToRoleAcrossReload(t *testing.T) {
	const required = `[RequiredSettings]
EventName = "Local Session Test"
EventType = "rvb"
DBConnectURL = "postgres://localhost/quotient"
BindAddress = "127.0.0.1"
`
	path := filepath.Join(t.TempDir(), "event.conf")
	live := &config.Live{}
	reload := func(account string) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte(required+account), 0600))
		require.NoError(t, live.Reload(path))
	}
	a := &API{conf: live}
	server := httptest.NewServer(http.HandlerFunc(a.Login))
	t.Cleanup(server.Close)
	login := func(body string) *http.Cookie {
		t.Helper()
		res, err := server.Client().Post(server.URL+"/api/login", "application/json", strings.NewReader(body))
		require.NoError(t, err)
		defer func() { require.NoError(t, res.Body.Close()) }()
		require.Equal(t, http.StatusOK, res.StatusCode)
		cookies := res.Cookies()
		require.Len(t, cookies, 1)
		return cookies[0]
	}
	authenticate := func(cookie *http.Cookie) (Identity, bool) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/admin", nil)
		req.AddCookie(cookie)
		return a.Authenticate(httptest.NewRecorder(), req)
	}

	reload("\n[[Red]]\nName = 'operator'\nPw = 'red-fixture'\n")
	red := login(`{"username":"operator","password":"red-fixture"}`)
	id, ok := authenticate(red)
	require.True(t, ok)
	require.Equal(t, []string{"red"}, id.Roles)

	reload("\n[[Admin]]\nName = 'operator'\nPw = 'admin-fixture'\n")
	_, ok = authenticate(red)
	require.False(t, ok, "role reassignment requires fresh authentication")
	id, ok = authenticate(login(`{"username":"operator","password":"admin-fixture"}`))
	require.True(t, ok)
	require.Equal(t, []string{"admin"}, id.Roles)
}
