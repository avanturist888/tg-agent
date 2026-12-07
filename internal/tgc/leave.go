package tgc

// Выход владельца из каналов и групп (tg_leave_chats). Снимок берётся при
// создании черновика, выход — по снимку: тот же id и access_hash, без
// нового поиска.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gotd/td/tg"
)

// ErrNotFound — чата нет среди чатов аккаунта: Telegram ответил, и нужной
// сущности в ответе нет (или она пустая, закрытая, упразднённая). Сбой сети,
// FLOOD_WAIT и прочие ошибки этим не считаются.
var ErrNotFound = errors.New("чат не найден среди чатов аккаунта")

type notFound struct{ msg string }

func (e notFound) Error() string        { return e.msg }
func (e notFound) Is(target error) bool { return target == ErrNotFound }

func missing(marked int64, why string) error {
	return notFound{fmt.Sprintf("чат %d %s", marked, why)}
}

// LeavePeer — чат для выхода. Kind: channel (канал), supergroup, group
// (обычная группа); у личек — user, bot или self: выходить из них нечего.
type LeavePeer struct {
	ID       int64 // marked (формат Bot API)
	Kind     string
	Hash     int64 // access_hash канала или супергруппы
	Title    string
	Username string
}

// leaveGone — ответы Telegram «такого чата у аккаунта нет».
var leaveGone = map[string]bool{"CHAT_ID_INVALID": true, "PEER_ID_INVALID": true, "CHANNEL_INVALID": true,
	"CHANNEL_PRIVATE": true}

// LeaveInfo — что за чат marked: вид, access_hash и название на сейчас. В
// снимок идёт только сама сущность с запрошенным id: обычная группа — живой
// *tg.Chat (не упразднённый), канал или супергруппа — *tg.Channel; пустые и
// закрытые (ChatEmpty, ChatForbidden, ChannelForbidden) — ErrNotFound.
func (c *Conn) LeaveInfo(ctx context.Context, marked int64) (LeavePeer, error) {
	t, err := c.resolveID(ctx, marked)
	if err != nil {
		return LeavePeer{}, err
	}
	p := LeavePeer{ID: marked}
	var chats []tg.ChatClass
	switch t.Kind {
	case "self", "user":
		p.Kind = t.Kind
		return p, nil
	case "chat":
		res, err := c.API.MessagesGetChats(ctx, []int64{t.ID})
		if err != nil {
			if leaveGone[RPCMessage(err)] {
				return p, missing(marked, "не найден: "+RPCMessage(err))
			}
			return p, err
		}
		chats = res.GetChats()
	case "channel":
		in, ok := t.Input.(*tg.InputPeerChannel)
		if !ok {
			return p, fmt.Errorf("чат %d: неожиданный тип", marked)
		}
		p.Hash = in.AccessHash
		res, err := c.API.ChannelsGetChannels(ctx, []tg.InputChannelClass{&tg.InputChannel{ChannelID: in.ChannelID, AccessHash: in.AccessHash}})
		if err != nil {
			if leaveGone[RPCMessage(err)] {
				return p, missing(marked, "не найден: "+RPCMessage(err))
			}
			return p, err
		}
		chats = res.GetChats()
	default:
		return p, missing(marked, "не найден")
	}
	for _, ch := range chats {
		switch v := ch.(type) {
		case *tg.Chat:
			if t.Kind == "chat" && v.ID == t.ID && !v.Deactivated {
				p.Kind, p.Title = "group", v.Title
			}
		case *tg.Channel:
			if t.Kind == "channel" && v.ID == t.ID {
				p.Kind = "supergroup"
				if v.Broadcast {
					p.Kind = "channel"
				}
				p.Title, p.Username = chatTitle(v)
			}
		}
	}
	if p.Kind == "" {
		return LeavePeer{ID: marked}, missing(marked, "не найден: Telegram не вернул живой группы или канала с этим id")
	}
	p.Title = strings.TrimSpace(p.Title)
	return p, nil
}

// LeaveChat — выйти из канала или супергруппы (channels.leaveChannel) либо
// из обычной группы (messages.deleteChatUser себя). Вид — по самому id:
// личку этим не задеть.
func (c *Conn) LeaveChat(ctx context.Context, marked, hash int64) error {
	var err error
	switch {
	case marked <= -channelShift:
		_, err = c.API.ChannelsLeaveChannel(ctx, &tg.InputChannel{ChannelID: -marked - channelShift, AccessHash: hash})
	case marked < 0:
		_, err = c.API.MessagesDeleteChatUser(ctx, &tg.MessagesDeleteChatUserRequest{ChatID: -marked, UserID: &tg.InputUserSelf{}})
	default:
		return &PreSend{Err: fmt.Errorf("чат %d — не группа и не канал: выходить не из чего", marked)}
	}
	if err == nil {
		ForgetDialogs()
	}
	return err
}
