package config

import "testing"

func TestFindChatBySetUsername(t *testing.T) {
	rules := map[string]ChatRule{
		"novosti": {
			Alias:    "novosti",
			Peer:     int64(-1001234567890),
			Username: "TelegramNews",
			Read:     true,
			Via:      PublicChannelsKey,
		},
	}
	order := []string{"novosti"}

	for _, q := range []string{"@telegramnews", "@TelegramNews", "telegramnews", "novosti"} {
		r, ok := FindChat(rules, order, q)
		if !ok || r.Alias != "novosti" {
			t.Fatalf("FindChat(%q) = (%+v, %v), want alias=novosti", q, r, ok)
		}
	}
	if _, ok := FindChat(rules, order, "@"); ok {
		t.Fatal("FindChat(\"@\") must not match")
	}
}
