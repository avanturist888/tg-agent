package tgc

import (
	"testing"

	"github.com/gotd/td/tg"
)

func TestValidPublicUsername(t *testing.T) {
	good := []string{"durov", "telegram_news", "A123_bc"}
	for _, s := range good {
		if !ValidPublicUsername(s) {
			t.Errorf("ValidPublicUsername(%q) = false, want true", s)
		}
	}
	bad := []string{"", "abc", "@durov", "1channel", "bad-name", "../etc", "a b c d"}
	for _, s := range bad {
		if ValidPublicUsername(s) {
			t.Errorf("ValidPublicUsername(%q) = true, want false", s)
		}
	}
}

func TestIsPublicBroadcastChannel(t *testing.T) {
	cases := []struct {
		name string
		ch   *tg.Channel
		want bool
	}{
		{"nil", nil, false},
		{"public broadcast", &tg.Channel{Broadcast: true, Username: "durov"}, true},
		{"collectible active username", &tg.Channel{Broadcast: true, Usernames: []tg.Username{{Active: true, Username: "news"}}}, true},
		{"inactive username only", &tg.Channel{Broadcast: true, Usernames: []tg.Username{{Active: false, Username: "old"}}}, false},
		{"private broadcast", &tg.Channel{Broadcast: true}, false},
		{"public megagroup", &tg.Channel{Megagroup: true, Username: "groupchat"}, false},
	}
	for _, tc := range cases {
		if got := isPublicBroadcastChannel(tc.ch); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
