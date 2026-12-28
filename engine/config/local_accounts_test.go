package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLocalAccountNamesAtStartupAndReload(t *testing.T) {
	const required = `[RequiredSettings]
EventName = "Local Account Test"
EventType = "rvb"
DBConnectURL = "postgres://localhost/quotient"
BindAddress = "127.0.0.1"
`
	account := func(role, name string) string {
		return fmt.Sprintf("\n[[%s]]\nName = %q\nPw = %q\n", role, name, "fixture-"+role)
	}
	path := filepath.Join(t.TempDir(), "event.conf")
	const mode = 0600
	require.NoError(t, os.WriteFile(path, []byte(required+account("Admin", "staff")+account("Team", "Staff")), mode))
	valid := &ConfigSettings{}
	require.NoError(t, valid.SetConfig(path), "name matching is case-sensitive")
	live := NewLive(valid)
	roles := []string{"Admin", "Team", "Red", "Inject"}
	for i, first := range roles {
		for _, second := range roles[i:] {
			t.Run(first+"/"+second, func(t *testing.T) {
				input := required + account(first, "shared-name") + account(second, "shared-name")
				require.NoError(t, os.WriteFile(path, []byte(input), mode))
				var startup ConfigSettings
				require.ErrorContains(t, startup.SetConfig(path), `duplicate local username "shared-name"`)
				require.ErrorContains(t, live.Reload(path), `duplicate local username "shared-name"`)
				require.Same(t, valid, live.Current())
			})
		}
	}
}
