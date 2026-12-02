package core

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"

	"tgagent/internal/config"
	"tgagent/internal/omap"
	"tgagent/internal/tgc"
)

const tgChannelShift int64 = 1_000_000_000_000

// hasPublicChannelsAccess — открыт ли владельцем доступ к публичным каналам
// ([public_channels] с read = true). Для контейнерных агентов (s.Agent != nil)
// всегда false: у них свой фиксированный список в agents.toml.
func hasPublicChannelsAccess(s *config.Settings) bool {
	if s == nil || !s.IsTelegram() || s.Agent != nil {
		return false
	}
	for _, cs := range s.Sets {
		if cs.Public && cs.Read {
			return true
		}
	}
	return false
}

// publicChannelDenied — запрещён ли канал явно (exclude в [public_channels]
// или отдельный [[chat]] с read = false).
func publicChannelDenied(s *config.Settings, markedID int64, username string) bool {
	if s == nil {
		return true
	}
	uname := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(username), "@"))
	for _, cs := range s.Sets {
		if cs.Public && cs.Excluded(markedID, uname) {
			return true
		}
	}
	for _, r := range s.Chats {
		if r.Via != "" || r.Read {
			continue
		}
		if markedID != 0 {
			if id, ok := r.Peer.(int64); ok && id == markedID {
				return true
			}
		}
		if uname != "" {
			if ps, ok := r.Peer.(string); ok && strings.EqualFold(strings.TrimPrefix(ps, "@"), uname) {
				return true
			}
			if strings.EqualFold(strings.TrimPrefix(r.Alias, "@"), uname) {
				return true
			}
		}
	}
	return false
}

// publicChannelRef — извлекает @username из ссылки вида "@durov" или
// "<account>/@durov" (аккаунт должен совпадать с текущим).
func publicChannelRef(chat string) (string, bool) {
	ref := strings.TrimSpace(chat)
	if acct, rest, ok := config.SplitRef(ref); ok {
		if !config.IsOwnAccount(acct) {
			return "", false
		}
		ref = rest
	}
	if !strings.HasPrefix(ref, "@") {
		return "", false
	}
	name := strings.TrimPrefix(ref, "@")
	if !tgc.ValidPublicUsername(name) {
		return "", false
	}
	return name, true
}

// readableOrPublic — сначала обычная проверка белого списка (readable); если
// чата нет в списке, открыт [public_channels], канал не исключён и передан
// "@username", возвращает синтетическое правило только на чтение (isPublic=true).
// Явный запрет (read = false в chats.toml) никогда не переопределяется.
func readableOrPublic(s *config.Settings, chat string) (rule config.ChatRule, isPublic bool, err error) {
	if r, rerr := s.Resolve(chat); rerr == nil {
		if !r.Read {
			return r, false, denied("Чат '%s' есть в списке, но чтение для него выключено (read = false).", r.Alias)
		}
		return r, false, nil
	} else {
		err = rerr
	}
	if !hasPublicChannelsAccess(s) {
		return rule, false, err
	}
	uname, ok := publicChannelRef(chat)
	if !ok {
		return rule, false, err
	}
	if publicChannelDenied(s, 0, uname) {
		return rule, false, denied("Канал '@%s' исключён из доступа.", uname)
	}
	return config.ChatRule{
		Alias: "@" + uname,
		Peer:  "@" + uname,
		Read:  true,
		Send:  false,
		Via:   config.PublicChannelsKey,
	}, true, nil
}

func resolveReadTarget(ctx context.Context, s *config.Settings, c *tgc.Conn, rule config.ChatRule, isPublic bool) (tgc.Target, error) {
	if !isPublic {
		return c.Resolve(ctx, rule)
	}
	t, _, err := c.ResolvePublicChannel(ctx, rule.Alias)
	if err != nil {
		return tgc.Target{}, err
	}
	if publicChannelDenied(s, -(tgChannelShift+t.ID), rule.Alias) {
		return tgc.Target{}, denied("Канал '%s' исключён из доступа.", rule.Alias)
	}
	return t, nil
}

func resolveReadTargetTitled(ctx context.Context, s *config.Settings, c *tgc.Conn, rule *config.ChatRule, isPublic bool) (tgc.Target, error) {
	if !isPublic {
		return c.Resolve(ctx, *rule)
	}
	t, title, err := c.ResolvePublicChannel(ctx, rule.Alias)
	if err != nil {
		return tgc.Target{}, err
	}
	if publicChannelDenied(s, -(tgChannelShift+t.ID), rule.Alias) {
		return tgc.Target{}, denied("Канал '%s' исключён из доступа.", rule.Alias)
	}
	if rule.Title == "" && title != "" {
		rule.Title = title
	}
	return t, nil
}

// publicCacheAlias — изолированный ключ кэша расшифровок для внешнего публичного
// канала (по channel ID, чтобы смена владельца @username не подмешала чужой кэш).
func publicCacheAlias(channelID int64) string {
	return "_public:" + strconv.FormatInt(channelID, 10)
}

// publicDownloadsDir — изолированный каталог загрузок для внешнего публичного
// канала (не пересекается ни с одним alias из белого списка).
func publicDownloadsDir(s *config.Settings, channelID int64) string {
	return filepath.Join(s.DownloadsDir(), "_public", strconv.FormatInt(channelID, 10))
}

// SearchPublicChannels — глобальный поиск публичных каналов Telegram (только
// broadcast-каналы с @username). Не смешивается с личными чатами.
func SearchPublicChannels(ctx context.Context, s *config.Settings, query string, limit int) (*omap.Map, error) {
	if !s.IsTelegram() {
		return nil, &Bad{Msg: "Глобальный поиск публичных каналов доступен только в Telegram."}
	}
	if !hasPublicChannelsAccess(s) {
		return nil, denied("Глобальный поиск публичных каналов выключен: нужно разрешение владельца [public_channels] (tg_request_access(public_channels=true)).")
	}
	var found []tgc.PublicChannel
	err := tgc.Run(ctx, s, tgc.Opts{}, func(ctx context.Context, c *tgc.Conn) error {
		var err error
		found, err = c.SearchPublicChannels(ctx, query, limit)
		return err
	})
	if err != nil {
		return nil, err
	}
	items := make([]*omap.Map, 0, len(found))
	for _, ch := range found {
		if publicChannelDenied(s, ch.ID, ch.Username) {
			continue
		}
		uname := "@" + ch.Username
		m := omap.New().
			Set("chat", s.Ref(uname)).
			Set("username", uname).
			Set("id", ch.ID).
			Set("title", ch.Title)
		if ch.Subscribers > 0 {
			m.Set("subscribers", ch.Subscribers)
		}
		if ch.Verified {
			m.Set("verified", true)
		}
		if ch.Subscribed {
			m.Set("subscribed", true)
		}
		items = append(items, m)
	}
	return omap.New().
		Set("scope", "public_channels").
		Set("query", strings.TrimSpace(query)).
		Set("count", len(items)).
		Set("channels", items), nil
}
