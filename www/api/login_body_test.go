package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dbaseqp/Quotient/engine/config"
	"github.com/stretchr/testify/require"
)

func TestLoginBodyLimits(t *testing.T) {
	a := &API{conf: config.NewLive(&config.ConfigSettings{
		Admin: []config.Admin{{Name: "staff", Pw: "fixture"}},
	})}
	server := httptest.NewServer(http.HandlerFunc(a.Login))
	defer server.Close()
	client := server.Client()
	client.Timeout = 15 * time.Second
	const valid = `{"username":"staff","password":"fixture"}`

	for _, tc := range []struct {
		name string
		body io.Reader
		want int
	}{
		{"normal login", strings.NewReader(valid), http.StatusOK},
		{"exact limit", strings.NewReader(valid + strings.Repeat(" ", maxLoginBody-len(valid))), http.StatusOK},
		{"over limit", strings.NewReader(valid + strings.Repeat(" ", maxLoginBody+1-len(valid))), http.StatusRequestEntityTooLarge},
		{"over limit without content length", io.MultiReader(strings.NewReader(valid), strings.NewReader(strings.Repeat(" ", maxLoginBody))), http.StatusRequestEntityTooLarge},
		{"malformed JSON", strings.NewReader(valid + "{}"), http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := client.Post(server.URL, "application/json", tc.body)
			require.NoError(t, err)
			defer func() { require.NoError(t, res.Body.Close()) }()
			require.Equal(t, tc.want, res.StatusCode)
			if tc.want == http.StatusOK {
				require.NotEmpty(t, res.Cookies())
			} else {
				require.Empty(t, res.Cookies())
			}
		})
	}

	t.Run("incomplete body reaches read deadline", func(t *testing.T) {
		body, writer := io.Pipe()
		defer func() { require.NoError(t, writer.Close()) }()
		go func() { _, _ = io.WriteString(writer, `{"username":`) }()
		res, err := client.Post(server.URL, "application/json", body)
		require.NoError(t, err)
		defer func() { require.NoError(t, res.Body.Close()) }()
		require.Equal(t, http.StatusRequestTimeout, res.StatusCode)
	})
}
