package config

import (
	"path/filepath"
	"testing"
)

func TestMaxNotifyConfig(t *testing.T) {
	root := tempInstall(t)
	t.Setenv("TG_BOT_ENV_FILE", filepath.Join(root, "no-donor.env"))
	write(t, filepath.Join(root, ".env"), "TG_NETWORK=max\nTG_SEND_POLICY=disabled\n")
	write(t, filepath.Join(root, "config", "chats.toml"), "[[chat]]\nalias = \"saved\"\nid = 0\n")

	for _, tc := range []struct {
		raw     string
		want    string
		wantErr bool
	}{
		{"", "", false},
		{"off", "off", false},
		{"  OFF ", "off", false},
		{"on", "on", false},
		{"dialogs", "dialogs", false},
		{"  Dialogs ", "dialogs", false},
		{"all", "all", false},
		{"ALL", "all", false},
		{"invalid", "", true},
		{"channels", "", true},
	} {
		t.Run("raw="+tc.raw, func(t *testing.T) {
			t.Setenv("TG_MAX_NOTIFY", tc.raw)
			s, err := Load()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("TG_MAX_NOTIFY=%q: ожидали ошибку, получили nil", tc.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("TG_MAX_NOTIFY=%q: неожиданная ошибка: %v", tc.raw, err)
			}
			if s.MaxNotify != tc.want {
				t.Fatalf("TG_MAX_NOTIFY=%q: MaxNotify=%q, ждали %q", tc.raw, s.MaxNotify, tc.want)
			}
		})
	}
}
