package tgc

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/gotd/td/tg"
)

// PublicChannel — публичный канал Telegram из глобального поиска (только каналы
// с @username, не лички, не группы и не приватные каналы).
type PublicChannel struct {
	ID          int64
	Username    string // без @
	Title       string
	Subscribers int
	Verified    bool
	Subscribed  bool
}

var publicUsernameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{3,63}$`)

// ValidPublicUsername — проверка синтаксиса публичного @username канала.
func ValidPublicUsername(name string) bool {
	return publicUsernameRe.MatchString(name)
}

func channelPublicUsername(ch *tg.Channel) string {
	if ch == nil {
		return ""
	}
	if ch.Username != "" {
		return ch.Username
	}
	for _, u := range ch.Usernames {
		if u.Active && u.Username != "" {
			return u.Username
		}
	}
	return ""
}

func isPublicBroadcastChannel(ch *tg.Channel) bool {
	return ch != nil && ch.Broadcast && channelPublicUsername(ch) != ""
}

// SearchPublicChannels — глобальный поиск Telegram, строго отфильтрованный до
// публичных broadcast-каналов с @username. Лички, боты и группы отбрасываются.
func (c *Conn) SearchPublicChannels(ctx context.Context, query string, limit int) ([]PublicChannel, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, &Bad{Msg: "query не может быть пустым."}
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	res, err := c.API.ContactsSearch(ctx, &tg.ContactsSearchRequest{Q: query, Limit: limit})
	if err != nil {
		return nil, err
	}
	c.Peers.Remember(nil, res.Chats)
	defer c.Peers.Save()

	byID := make(map[int64]*tg.Channel, len(res.Chats))
	for _, raw := range res.Chats {
		if ch, ok := raw.(*tg.Channel); ok && isPublicBroadcastChannel(ch) {
			byID[ch.ID] = ch
		}
	}

	seen := map[int64]bool{}
	var out []PublicChannel
	addPeer := func(p tg.PeerClass) {
		pc, ok := p.(*tg.PeerChannel)
		if !ok || seen[pc.ChannelID] {
			return
		}
		ch, ok := byID[pc.ChannelID]
		if !ok {
			return
		}
		seen[pc.ChannelID] = true
		out = append(out, PublicChannel{
			ID:          -(channelShift + ch.ID),
			Username:    channelPublicUsername(ch),
			Title:       ch.Title,
			Subscribers: ch.ParticipantsCount,
			Verified:    ch.Verified,
			Subscribed:  !ch.Left,
		})
	}
	for _, p := range res.MyResults {
		addPeer(p)
	}
	for _, p := range res.Results {
		addPeer(p)
	}
	// Запасной проход на случай, если сервер вернул каналы в Chats без Results.
	for _, raw := range res.Chats {
		if ch, ok := raw.(*tg.Channel); ok && isPublicBroadcastChannel(ch) && !seen[ch.ID] {
			seen[ch.ID] = true
			out = append(out, PublicChannel{
				ID:          -(channelShift + ch.ID),
				Username:    channelPublicUsername(ch),
				Title:       ch.Title,
				Subscribers: ch.ParticipantsCount,
				Verified:    ch.Verified,
				Subscribed:  !ch.Left,
			})
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ResolvePublicChannel — резолвит @username строго как публичный broadcast-канал
// и возвращает Target + название канала. Пользователей, ботов, группы и
// приватные каналы отвергает без исключений.
func (c *Conn) ResolvePublicChannel(ctx context.Context, username string) (Target, string, error) {
	name := strings.TrimPrefix(strings.TrimSpace(username), "@")
	if !ValidPublicUsername(name) {
		return Target{}, "", &Bad{Msg: fmt.Sprintf("Некорректный @username канала: %q.", username)}
	}
	res, err := c.API.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: name})
	if err != nil {
		return Target{}, "", err
	}
	pc, ok := res.Peer.(*tg.PeerChannel)
	if !ok {
		return Target{}, "", &Bad{Msg: fmt.Sprintf("@%s — не публичный канал (личные чаты, боты и группы без белого списка недоступны).", name)}
	}
	var ch *tg.Channel
	for _, raw := range res.Chats {
		if cand, ok := raw.(*tg.Channel); ok && cand.ID == pc.ChannelID {
			ch = cand
			break
		}
	}
	if !isPublicBroadcastChannel(ch) {
		return Target{}, "", &Bad{Msg: fmt.Sprintf("@%s — не публичный канал (группы и скрытые каналы без белого списка недоступны).", name)}
	}
	c.Peers.Remember(nil, []tg.ChatClass{ch})
	defer c.Peers.Save()
	return Target{
		Input: &tg.InputPeerChannel{ChannelID: ch.ID, AccessHash: ch.AccessHash},
		Kind:  "channel",
		ID:    ch.ID,
	}, ch.Title, nil
}
