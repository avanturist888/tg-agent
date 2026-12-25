package tgc

import (
	"testing"

	"github.com/gotd/td/tg"
)

func TestDialogRowReadInboxMaxID(t *testing.T) {
	page := &DialogPage{
		Chats: map[int64]tg.ChatClass{
			12345: &tg.Channel{ID: 12345, Title: "Новости", Broadcast: true, Username: "news_ch"},
		},
	}
	d := Dialog{
		Peer:           &tg.PeerChannel{ChannelID: 12345},
		Unread:         4,
		ReadInboxMaxID: 9876,
		Top:            9880,
	}
	row := dialogRow(d, page)
	if row.Unread != 4 || row.ReadInboxMaxID != 9876 || row.Kind != "channel" || row.Username != "news_ch" {
		t.Fatalf("unexpected DialogRow: %+v", row)
	}
}
