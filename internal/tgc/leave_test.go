package tgc

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// Канал и супергруппа — channels.leaveChannel с id и access_hash снимка,
// обычная группа — messages.deleteChatUser себя; личку не задеть.
func TestLeaveChatRPC(t *testing.T) {
	var calls []bin.Encoder
	c := &Conn{Peers: LoadPeers("")}
	c.API = tg.NewClient(historySinceInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
		calls = append(calls, in)
		out.(*tg.UpdatesBox).Updates = &tg.Updates{}
		return nil
	}))
	ctx := context.Background()
	if err := c.LeaveChat(ctx, -1001234567890, 77); err != nil {
		t.Fatal(err)
	}
	if err := c.LeaveChat(ctx, -4567, 0); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{0, 12345} {
		if err := c.LeaveChat(ctx, id, 0); err == nil {
			t.Fatalf("личка %d: выход принят", id)
		}
	}
	if len(calls) != 2 {
		t.Fatalf("запросов %d, ждали 2: %#v", len(calls), calls)
	}
	ch, ok := calls[0].(*tg.ChannelsLeaveChannelRequest)
	if !ok {
		t.Fatalf("канал: %T", calls[0])
	}
	if in, ok := ch.Channel.(*tg.InputChannel); !ok || in.ChannelID != 1234567890 || in.AccessHash != 77 {
		t.Fatalf("канал: %#v", ch.Channel)
	}
	gr, ok := calls[1].(*tg.MessagesDeleteChatUserRequest)
	if !ok {
		t.Fatalf("группа: %T", calls[1])
	}
	if _, self := gr.UserID.(*tg.InputUserSelf); !self || gr.ChatID != 4567 || gr.RevokeHistory {
		t.Fatalf("группа: %#v", gr)
	}
}

// LeaveInfo берёт в снимок только живую сущность с запрошенным id: пустую,
// закрытую, упразднённую или чужую группу — ErrNotFound; сбой Telegram
// (FLOOD_WAIT) — как есть, не «не найден».
func TestLeaveInfoExact(t *testing.T) {
	var reply []tg.ChatClass
	var fail error
	c := &Conn{Peers: LoadPeers("")}
	chn := &tg.Channel{ID: 1234567890, Title: "Новости", Username: "news", Broadcast: true}
	chn.SetAccessHash(77)
	c.Peers.Remember(nil, []tg.ChatClass{chn})
	c.API = tg.NewClient(historySinceInvoker(func(_ context.Context, _ bin.Encoder, out bin.Decoder) error {
		if fail != nil {
			return fail
		}
		out.(*tg.MessagesChatsBox).Chats = &tg.MessagesChats{Chats: reply}
		return nil
	}))
	ctx := context.Background()

	reply = []tg.ChatClass{&tg.Chat{ID: 4567, Title: " Дача "}}
	if p, err := c.LeaveInfo(ctx, -4567); err != nil || p.Kind != "group" || p.Title != "Дача" || p.ID != -4567 {
		t.Fatalf("группа: %+v %v", p, err)
	}
	for name, r := range map[string][]tg.ChatClass{
		"ChatEmpty":     {&tg.ChatEmpty{ID: 4567}},
		"ChatForbidden": {&tg.ChatForbidden{ID: 4567, Title: "Дача"}},
		"упразднена":    {&tg.Chat{ID: 4567, Title: "Дача", Deactivated: true}},
		"чужой id":      {&tg.Chat{ID: 9999, Title: "Другая"}},
		"пусто":         nil,
	} {
		reply = r
		if p, err := c.LeaveInfo(ctx, -4567); !errors.Is(err, ErrNotFound) || p.Kind != "" {
			t.Fatalf("%s: %+v %v", name, p, err)
		}
	}

	reply = []tg.ChatClass{chn}
	if p, err := c.LeaveInfo(ctx, -1001234567890); err != nil || p.Kind != "channel" || p.Hash != 77 || p.Username != "news" {
		t.Fatalf("канал: %+v %v", p, err)
	}
	reply = []tg.ChatClass{&tg.ChannelForbidden{ID: 1234567890, AccessHash: 77, Title: "Новости"}}
	if _, err := c.LeaveInfo(ctx, -1001234567890); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ChannelForbidden: %v", err)
	}

	fail = tgerr.New(420, "FLOOD_WAIT_30")
	if _, err := c.LeaveInfo(ctx, -4567); err == nil || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "FLOOD_WAIT") {
		t.Fatalf("FLOOD_WAIT: %v (%q)", err, RPCMessage(err))
	}
	fail = tgerr.New(400, "CHANNEL_PRIVATE")
	if _, err := c.LeaveInfo(ctx, -1001234567890); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CHANNEL_PRIVATE: %v", err)
	}
}
