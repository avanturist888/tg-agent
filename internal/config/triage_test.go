package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func triageFile(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "chats.toml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadTriage(t *testing.T) {
	def := TriageConfig{DelaySec: 90, MaxReplies: 4, SpamAction: SpamArchive, RateLimitPerHour: 20}
	for name, c := range map[string]struct {
		text string
		want TriageConfig
	}{
		"раздела нет":   {"[manage]\nfolders = true\n", def},
		"пустой раздел": {"[incoming_triage]\n", def},
		"только включён": {"[incoming_triage]\nenabled = true\n",
			TriageConfig{Enabled: true, DelaySec: 90, MaxReplies: 4, SpamAction: SpamArchive, RateLimitPerHour: 20}},
		"всё задано": {"[incoming_triage]\nenabled = true\ndelay_sec = 75\nmax_replies = 2\nspam_action = \"ignore\"\nrate_limit_per_hour = 5\n",
			TriageConfig{Enabled: true, DelaySec: 75, MaxReplies: 2, SpamAction: SpamIgnore, RateLimitPerHour: 5}},
		"нижние границы": {"[incoming_triage]\ndelay_sec = 60\nmax_replies = 1\nrate_limit_per_hour = 1\n",
			TriageConfig{DelaySec: 60, MaxReplies: 1, SpamAction: SpamArchive, RateLimitPerHour: 1}},
		"верхние границы": {"[incoming_triage]\ndelay_sec = 120\nmax_replies = 20\nrate_limit_per_hour = 200\n",
			TriageConfig{DelaySec: 120, MaxReplies: 20, SpamAction: SpamArchive, RateLimitPerHour: 200}},
	} {
		if got, err := LoadTriage(triageFile(t, c.text)); err != nil || got != c.want {
			t.Errorf("%s: %+v, %v; ждали %+v", name, got, err, c.want)
		}
	}
	if got, err := LoadTriage(filepath.Join(t.TempDir(), "нет.toml")); err != nil || got != def {
		t.Errorf("файла нет: %+v, %v", got, err)
	}
}

func TestLoadTriageRejects(t *testing.T) {
	for _, line := range []string{
		`enabled = "true"`, `enabled = 1`,
		`delay_sec = 0`, `delay_sec = 59`, `delay_sec = 121`, `delay_sec = "90"`, `delay_sec = 1.5`,
		`max_replies = 0`, `max_replies = 21`, `max_replies = true`,
		`rate_limit_per_hour = 0`, `rate_limit_per_hour = 201`,
		`spam_action = "delete"`, `spam_action = ""`, `spam_action = 1`, `spam_action = ["archive"]`,
	} {
		got, err := LoadTriage(triageFile(t, "[incoming_triage]\nenabled = true\n"+line+"\n"))
		if line[:7] == "enabled" {
			got, err = LoadTriage(triageFile(t, "[incoming_triage]\n"+line+"\n"))
		}
		var ce *Error
		if !errors.As(err, &ce) {
			t.Errorf("%s: ждали ошибку настройки, получили %v", line, err)
		}
		if got.Enabled {
			t.Errorf("%s: при ошибке разбор остался включён", line)
		}
	}
	for _, text := range []string{"incoming_triage = true\n", "[[incoming_triage]]\nenabled = true\n"} {
		if _, err := LoadTriage(triageFile(t, text)); err == nil {
			t.Errorf("%q принят как раздел", text)
		}
	}
}
