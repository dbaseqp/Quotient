package checks

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWebCheckSendsBrowserHeaders(t *testing.T) {
	var mu sync.Mutex
	var got []http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Header.Clone())
		mu.Unlock()
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/relative", http.StatusFound)
		case "/relative":
			http.Redirect(w, r, "http://"+r.Host+"/final", http.StatusFound)
		case "/final":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte("final content"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	_, portStr, _ := net.SplitHostPort(server.Listener.Addr().String())
	var port int
	_, err := fmt.Sscanf(portStr, "%d", &port)
	require.NoError(t, err)

	c := &Web{
		Service: Service{Target: "127.0.0.1", Port: port, Timeout: 5},
		Scheme:  "http",
		Url:     []urlData{{Path: "/start", Status: http.StatusCreated, Regex: "^final content$"}},
	}
	resultsChan := make(chan Result, 1)
	c.Run(1, "01", 1, resultsChan)
	select {
	case result := <-resultsChan:
		require.True(t, result.Status, result.Error+": "+result.Debug)
	case <-time.After(10 * time.Second):
		t.Fatal("check timed out")
	}

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, got, 3, "expected initial request and two redirect hops")
	first := got[0]
	assert.Equal(t, "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8", first.Get("Accept"))
	assert.NotContains(t, strings.ToLower(first.Get("Accept")), "json")
	assert.Contains(t, webAcceptLanguages, first.Get("Accept-Language"))
	assert.NotEmpty(t, first.Get("User-Agent"))
	for _, h := range got[1:] {
		for _, name := range []string{"Accept", "Accept-Language", "User-Agent"} {
			assert.Equal(t, first.Get(name), h.Get(name), "redirect must preserve %s", name)
		}
	}
}

func TestWebRedirectOrigin(t *testing.T) {
	for _, tc := range []struct {
		name, first, next string
		allowed           bool
	}{
		{"HTTP implicit to explicit default", "http://service.example/start", "http://service.example:80/final", true},
		{"HTTP explicit to implicit default", "http://service.example:80/start", "http://service.example/final", true},
		{"HTTPS default and hostname case", "https://SERVICE.example:443/start", "https://service.example/final", true},
		{"same numeric port", "http://service.example:8080/start", "http://service.example:08080/final", true},
		{"different scheme on same port", "http://service.example:8080/start", "https://service.example:8080/final", false},
		{"different hostname", "http://service.example/start", "http://other.example/final", false},
		{"different effective port", "http://service.example:8080/start", "http://service.example/final", false},
		{"equivalent IPv6 address", "http://[::1]/start", "http://[0:0:0:0:0:0:0:1]/final", true},
		{"equivalent IPv6 address with same zone", "http://[fe80::1%25lan]/start", "http://[fe80:0:0:0:0:0:0:1%25lan]/final", true},
		{"different IPv6 address", "http://[::1]/start", "http://[::2]/final", false},
		{"different IPv6 zone", "http://[fe80::1%25lan]/start", "http://[fe80::1%25LAN]/final", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, err := http.NewRequest(http.MethodGet, tc.first, nil)
			require.NoError(t, err)
			next, err := http.NewRequest(http.MethodGet, tc.next, nil)
			require.NoError(t, err)

			err = checkWebRedirect(next, []*http.Request{first})
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "redirect changed origin")
			}
		})
	}
}

func TestWebRedirectUsesFirstRequest(t *testing.T) {
	first, err := http.NewRequest(http.MethodGet, "https://first.example/start", nil)
	require.NoError(t, err)
	hop, err := http.NewRequest(http.MethodGet, "https://second.example/next", nil)
	require.NoError(t, err)
	next, err := http.NewRequest(http.MethodGet, "https://second.example/final", nil)
	require.NoError(t, err)

	require.ErrorContains(t, checkWebRedirect(next, []*http.Request{first, hop}), "redirect changed origin")
}

func TestWebRedirectHopLimit(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "http://service.example/", nil)
	require.NoError(t, err)
	var via [10]*http.Request
	for i := range via {
		via[i] = req
	}

	require.NoError(t, checkWebRedirect(req, via[:9]))
	require.ErrorContains(t, checkWebRedirect(req, via[:]), "stopped after 10 redirects")
}

func TestRandomAcceptLanguage(t *testing.T) {
	assert.GreaterOrEqual(t, len(webAcceptLanguages), 3)
	for i := 0; i < 500; i++ {
		assert.Contains(t, webAcceptLanguages, randomAcceptLanguage())
	}
}
