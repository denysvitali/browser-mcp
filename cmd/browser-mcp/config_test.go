package main

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func load(env map[string]string) (config, error) {
	return loadConfig(func(name string) (string, bool) {
		v, ok := env[strings.TrimPrefix(name, envPrefix)]
		return v, ok
	})
}

func TestConfigDefaults(t *testing.T) {
	t.Parallel()
	c, err := load(map[string]string{"LISTEN": ""}) // empty counts as unset
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":8080" || c.UIListen != ":8081" || c.Chromium != "/usr/bin/chromium" || c.Xvfb != "Xvfb" || c.NoSandbox || c.DataDir == "" ||
		c.IdleTimeout != 30*time.Minute || c.MaxSessions != 20 || c.MaxPerClient != 5 || c.MaxDownloadMB != 1024 ||
		c.Width != 1280 || c.Height != 800 || c.Evaluate || c.LogLevel != slog.LevelInfo || c.PublicURL != nil {
		t.Errorf("%+v", c)
	}
}

func TestConfigValues(t *testing.T) {
	t.Parallel()
	c, err := load(map[string]string{
		"UI_LISTEN": "", "XVFB": "/opt/xvfb", "TRUSTED_PROXIES": "10.1.2.3/8, 192.0.2.1,::ffff:198.51.100.0/120, fd00::1", "CLIENT_ID_HEADER": "X-Forwarded-User",
		"PUBLIC_URL": "https://a.test/b", "VIEWPORT": "800x600", "IDLE_TIMEOUT": "0", "MAX_SESSIONS": "0", "LOG_LEVEL": "debug", "ENABLE_EVALUATE": "true",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(c.TrustedProxies); got != "[10.0.0.0/8 192.0.2.1/32 198.51.100.0/24 fd00::1/128]" {
		t.Error(got)
	}
	if c.UIListen != "" || c.Xvfb != "/opt/xvfb" || c.Width != 800 || c.Height != 600 || c.IdleTimeout != 0 || c.MaxSessions != 0 ||
		c.LogLevel != slog.LevelDebug || !c.Evaluate || c.PublicURL.Host != "a.test" {
		t.Errorf("%+v", c)
	}
}

func TestConfigErrors(t *testing.T) {
	t.Parallel()
	bad := map[string]string{
		"LISTEN": "8080", "UI_LISTEN": "localhost", "NO_SANDBOX": "maybe", "TRUSTED_PROXIES": "10.0.0.0/8,proxy", "ALLOW_NETWORKS": "::ffff:0:0/90",
		"CLIENT_ID_HEADER": "X User", "PUBLIC_URL": "example.com", "IDLE_TIMEOUT": "30", "MAX_SESSIONS": "-1", "MAX_SESSIONS_PER_CLIENT": "x",
		"MAX_DOWNLOAD_MB": "1.5", "VIEWPORT": "1280", "ENABLE_EVALUATE": "2", "LOG_LEVEL": "loud",
	}
	_, all := load(bad)
	for name, v := range bad {
		if _, err := load(map[string]string{name: v}); err == nil {
			t.Errorf("%s=%q accepted", name, v)
		}
		if all == nil || !strings.Contains(all.Error(), envPrefix+name+"=") {
			t.Errorf("%s missing from the combined error: %v", name, all)
		}
	}
	if _, err := load(map[string]string{"CLIENT_ID_HEADER": "X-User"}); err == nil {
		t.Error("CLIENT_ID_HEADER without TRUSTED_PROXIES accepted")
	}
	if _, err := load(map[string]string{"PROFILES_DIR": "/p", "TRUSTED_PROXIES": "10.0.0.0/8"}); err == nil {
		t.Error("PROFILES_DIR without CLIENT_ID_HEADER accepted")
	}
	if c, err := load(map[string]string{"PROFILES_DIR": "/p", "TRUSTED_PROXIES": "10.0.0.0/8", "CLIENT_ID_HEADER": "X-User"}); err != nil || c.ProfilesDir != "/p" {
		t.Errorf("%+v, %v", c, err)
	}
}
