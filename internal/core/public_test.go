package core

import (
	"testing"

	"tgagent/internal/config"
)

func TestHasPublicChannelsAccess(t *testing.T) {
	pubSet := []config.ChatSet{{Key: config.PublicChannelsKey, Public: true, Read: true}}

	if !hasPublicChannelsAccess(&config.Settings{Sets: pubSet}) {
		t.Fatal("expected true for Telegram with [public_channels] read=true")
	}
	if hasPublicChannelsAccess(&config.Settings{}) {
		t.Fatal("expected false without [public_channels]")
	}
	if hasPublicChannelsAccess(&config.Settings{Sets: pubSet, Agent: &config.Agent{Name: "box"}}) {
		t.Fatal("expected false for container HTTP agent")
	}
	if hasPublicChannelsAccess(&config.Settings{Network: "max", Sets: pubSet}) {
		t.Fatal("expected false for MAX profile")
	}
}

func TestReadableOrPublic(t *testing.T) {
	pubSet := []config.ChatSet{{Key: config.PublicChannelsKey, Public: true, Read: true}}
	s := &config.Settings{
		Chats: map[string]config.ChatRule{
			"saved": {Alias: "saved", Peer: "me", Read: true, Send: true},
		},
		ChatOrder: []string{"saved"},
		Sets:      pubSet,
	}

	// Обычный чат из белого списка — isPublic=false.
	rule, isPub, err := readableOrPublic(s, "saved")
	if err != nil || isPub || rule.Alias != "saved" {
		t.Fatalf("saved: rule=%+v isPub=%v err=%v", rule, isPub, err)
	}

	// Внешний публичный канал по @username — строго read-only, isPublic=true.
	rule, isPub, err = readableOrPublic(s, "@durov")
	if err != nil || !isPub || !rule.Read || rule.Send || rule.Alias != "@durov" || rule.Via != config.PublicChannelsKey {
		t.Fatalf("@durov: rule=%+v isPub=%v err=%v", rule, isPub, err)
	}

	// Некорректные имена и не-публичные ссылки отклоняются.
	for _, bad := range []string{"@ab", "@../etc", "unknown_chat", "durov"} {
		if _, _, err := readableOrPublic(s, bad); err == nil {
			t.Errorf("readableOrPublic(%q): expected error", bad)
		}
	}

	// Без [public_channels] @username запрещён.
	sNoPub := &config.Settings{Chats: s.Chats, ChatOrder: s.ChatOrder}
	if _, _, err := readableOrPublic(sNoPub, "@durov"); err == nil {
		t.Fatal("expected error without [public_channels]")
	}

	// Контейнерному агенту @username запрещён.
	sAgent := &config.Settings{Chats: s.Chats, ChatOrder: s.ChatOrder, Sets: pubSet, Agent: &config.Agent{Name: "box"}}
	if _, _, err := readableOrPublic(sAgent, "@durov"); err == nil {
		t.Fatal("expected error for container agent")
	}

	// Явный запрет read=false в chats.toml никогда не переопределяется.
	sExplicitDeny := &config.Settings{
		Chats: map[string]config.ChatRule{
			"blocked": {Alias: "blocked", Peer: "@blockedchan", Read: false},
			"by_id":   {Alias: "by_id", Peer: int64(-100999), Read: false},
		},
		ChatOrder: []string{"blocked", "by_id"},
		Sets:      pubSet,
	}
	if _, _, err := readableOrPublic(sExplicitDeny, "blocked"); err == nil {
		t.Fatal("expected error for explicit read=false alias")
	}
	if _, _, err := readableOrPublic(sExplicitDeny, "@blockedchan"); err == nil {
		t.Fatal("expected error for explicit read=false @username")
	}
	if !publicChannelDenied(sExplicitDeny, -100999, "anything") {
		t.Fatal("expected publicChannelDenied=true for explicit read=false peer id")
	}

	// [public_channels].exclude блокирует канал и по имени, и по id.
	sExcl := &config.Settings{
		Sets: []config.ChatSet{{
			Key:     config.PublicChannelsKey,
			Public:  true,
			Read:    true,
			Exclude: []string{"@secret_chan", "-100777"},
		}},
	}
	if _, _, err := readableOrPublic(sExcl, "@secret_chan"); err == nil {
		t.Fatal("expected error for excluded username")
	}
	if !publicChannelDenied(sExcl, -100777, "other") {
		t.Fatal("expected publicChannelDenied=true for excluded channel id")
	}
}
