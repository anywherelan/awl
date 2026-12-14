package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSplitTunnelingRoundTrip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(AppDataDirEnvKey, dir)
	// A backup made before per-app VPN existed.
	require.NoError(t, ImportConfig([]byte(`{"p2pNode":{"name":"phone"}}`), dir))
	conf, err := LoadConfig(AppTypeAwlAndroid, nil)
	require.NoError(t, err)
	t.Cleanup(conf.Close)
	require.Equal(t, &SplitTunnelingConfig{Mode: "off", Apps: []string{}}, conf.VPNConfig.SplitTunneling)

	settings := SplitTunnelingConfig{
		Mode: "include",
		Apps: []string{" org.example.mail ", "", "org.example.mail", "org.example.browser"},
	}
	require.NoError(t, conf.SetSplitTunneling(settings))
	settings.Apps[0] = "org.example.other"
	wantApps := []string{"org.example.mail", "org.example.browser"}
	require.Equal(t, &SplitTunnelingConfig{Mode: "include", Apps: wantApps}, conf.VPNConfig.SplitTunneling)

	for _, mode := range []string{"exclude", "off"} {
		require.NoError(t, conf.SetSplitTunneling(SplitTunnelingConfig{Mode: mode, Apps: wantApps}))
	}
	backup := conf.Export()
	var exported struct{ VPN map[string]json.RawMessage }
	require.NoError(t, json.Unmarshal(backup, &exported))
	require.JSONEq(t, `{"mode":"off","apps":["org.example.mail","org.example.browser"]}`,
		string(exported.VPN["splitTunneling"]))
	conf.Close()
	saved, err := os.ReadFile(filepath.Join(dir, AppConfigFilename))
	require.NoError(t, err)
	require.JSONEq(t, string(backup), string(saved))

	restoreDir := t.TempDir()
	require.NoError(t, ImportConfig(backup, restoreDir))
	t.Setenv(AppDataDirEnvKey, restoreDir)
	restored, err := LoadConfigReadOnly(AppTypeAwlAndroid)
	require.NoError(t, err)
	require.Equal(t, "phone", restored.P2pNode.Name)
	require.Equal(t, &SplitTunnelingConfig{Mode: "off", Apps: wantApps}, restored.VPNConfig.SplitTunneling)
}

func TestInvalidSplitTunnelingKeepsConfig(t *testing.T) {
	conf, _ := newTestConfig(t)
	importDir := t.TempDir()
	original := []byte(`{"p2pNode":{"name":"existing"}}`)
	require.NoError(t, ImportConfig(original, importDir))
	apps := make([]string, 500)
	for i := range apps {
		apps[i] = fmt.Sprintf("org.example.app%d", i)
	}
	good := SplitTunnelingConfig{Mode: "exclude", Apps: apps}
	require.NoError(t, conf.SetSplitTunneling(good))

	for _, settings := range []SplitTunnelingConfig{
		{Mode: "all"},
		{Mode: ""},
		{Mode: "include", Apps: []string{"  "}},
		{Mode: "exclude", Apps: []string{"org.example. app"}},
		{Mode: "off", Apps: append(apps, apps[0])},
	} {
		require.Error(t, conf.SetSplitTunneling(settings))
		require.Equal(t, &good, conf.VPNConfig.SplitTunneling)

		data, err := json.Marshal(&Config{VPNConfig: VPNConfig{SplitTunneling: &settings}})
		require.NoError(t, err)
		require.Error(t, ImportConfig(data, importDir))
		stored, err := os.ReadFile(filepath.Join(importDir, AppConfigFilename))
		require.NoError(t, err)
		require.Equal(t, original, stored)
	}
}
