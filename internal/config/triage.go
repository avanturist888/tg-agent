package config

// Разбор входящих от незнакомых («Цербер»): новый личный диалог, на который
// владелец не ответил сам, служба передаёт агенту разбора. Выключено, пока
// владелец не включит явно.
//
// В chats.toml:
//
//	[incoming_triage]
//	enabled = true
//	delay_sec = 90            # сколько ждать ответа владельца, 60..120
//	max_replies = 4           # ответов агента в одном диалоге
//	spam_action = "archive"   # archive — в архив, ignore — не трогать
//	rate_limit_per_hour = 20  # новых диалогов в разбор за час

import (
	"errors"
	"os"

	"github.com/BurntSushi/toml"
)

// Что делать с диалогом, который признан спамом.
const (
	SpamArchive = "archive"
	SpamIgnore  = "ignore"
)

// TriageConfig — раздел [incoming_triage].
type TriageConfig struct {
	Enabled          bool
	DelaySec         int
	MaxReplies       int
	SpamAction       string
	RateLimitPerHour int
}

func defaultTriage() TriageConfig {
	return TriageConfig{DelaySec: 90, MaxReplies: 4, SpamAction: SpamArchive, RateLimitPerHour: 20}
}

// LoadTriage читает [incoming_triage]. Непонятное значение — ошибка, а не
// значение по умолчанию: от этих чисел зависит, что агент напишет
// незнакомым людям.
func LoadTriage(path string) (TriageConfig, error) {
	t := defaultTriage()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return t, nil
	}
	if err != nil {
		return TriageConfig{}, err
	}
	var raw struct {
		Triage any `toml:"incoming_triage"`
	}
	if _, err := toml.Decode(string(data), &raw); err != nil {
		return TriageConfig{}, cfgErr("%s: %v", path, err)
	}
	if raw.Triage == nil {
		return t, nil
	}
	sec, ok := raw.Triage.(map[string]any)
	if !ok {
		return TriageConfig{}, cfgErr("%s: incoming_triage — раздел [incoming_triage], а не значение", path)
	}
	if v, ok := sec["enabled"]; ok {
		if t.Enabled, ok = v.(bool); !ok {
			return TriageConfig{}, cfgErr("%s: [incoming_triage]: enabled — true или false", path)
		}
	}
	for _, f := range []struct {
		key      string
		dst      *int
		min, max int64
	}{
		{"delay_sec", &t.DelaySec, 60, 120},
		{"max_replies", &t.MaxReplies, 1, 20},
		{"rate_limit_per_hour", &t.RateLimitPerHour, 1, 200},
	} {
		v, ok := sec[f.key]
		if !ok {
			continue
		}
		n, ok := v.(int64)
		if !ok || n < f.min || n > f.max {
			return TriageConfig{}, cfgErr("%s: [incoming_triage]: %s — целое число от %d до %d", path, f.key, f.min, f.max)
		}
		*f.dst = int(n)
	}
	if v, ok := sec["spam_action"]; ok {
		switch v {
		case SpamArchive, SpamIgnore:
			t.SpamAction = v.(string)
		default:
			return TriageConfig{}, cfgErr("%s: [incoming_triage]: spam_action — %q или %q", path, SpamArchive, SpamIgnore)
		}
	}
	return t, nil
}
