package bot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"tgagent/internal/config"
	"tgagent/internal/outbox"
	"tgagent/internal/store"
)

const tgChannelShift = 1000000000000

// ChatURL — ссылка на чат/диалог в Telegram для карточки подтверждения
// (пустая строка, если сеть не Telegram или стабильной ссылки нет).
func ChatURL(s *config.Settings, d *outbox.Draft) string {
	if s == nil || d == nil || d.Leave != nil || !s.IsTelegram() {
		return ""
	}
	rule, hasRule := s.Chats[d.Chat]
	var (
		username string
		peerID   int64
	)
	// У правки и удаления стабильный peer зафиксирован в самом черновике —
	// приоритетнее правила, даже если alias позже перепривязали к другому чату.
	pinnedPeer := false
	switch {
	case d.EditOf > 0 && d.EditPeer != 0:
		peerID, pinnedPeer = d.EditPeer, true
	case d.DeleteOf > 0 && d.DeletePeer != 0:
		peerID, pinnedPeer = d.DeletePeer, true
	}
	if !pinnedPeer && hasRule {
		username = cleanUsername(rule.Username)
		switch p := rule.Peer.(type) {
		case int64:
			peerID = p
		case string:
			trimmed := strings.TrimSpace(p)
			if strings.EqualFold(trimmed, "me") || strings.EqualFold(trimmed, "self") {
				peerID = cachedSelfID(s.DataDir())
			} else if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil && n != 0 {
				peerID = n
			} else if username == "" {
				username = cleanUsername(trimmed)
			}
		}
	}
	if peerID == 0 && d.PeerID != 0 {
		peerID = d.PeerID
	}
	if username == "" && peerID != 0 {
		username = cleanUsername(cachedUsername(s.DataDir(), peerID))
	}
	if username != "" {
		if d.Topic > 0 {
			return fmt.Sprintf("https://t.me/%s/%d", username, d.Topic)
		}
		return "https://t.me/" + username
	}
	if peerID < -tgChannelShift {
		chanID := -(peerID + tgChannelShift)
		msgID := anchorMessageID(d)
		if msgID <= 0 {
			msgID = 1
		}
		return fmt.Sprintf("https://t.me/c/%d/%d", chanID, msgID)
	}
	if peerID > 0 {
		return fmt.Sprintf("tg://user?id=%d", peerID)
	}
	return ""
}

func anchorMessageID(d *outbox.Draft) int64 {
	switch {
	case d.EditOf > 0:
		return d.EditOf
	case d.DeleteOf > 0 && d.Status != outbox.Sent:
		return d.DeleteOf
	case d.ReplyTo != nil && *d.ReplyTo > 0:
		return *d.ReplyTo
	case d.MessageID != nil && *d.MessageID > 0 && !d.HasScheduledPending():
		return *d.MessageID
	case d.Topic > 0:
		return int64(d.Topic)
	default:
		return 0
	}
}

func cleanUsername(raw string) string {
	u := strings.TrimPrefix(strings.TrimSpace(raw), "@")
	if u == "" {
		return ""
	}
	for i := 0; i < len(u); i++ {
		c := u[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
		if !ok {
			return ""
		}
	}
	return u
}

func openExistingStore(dataDir string) *store.DB {
	if dataDir == "" {
		return nil
	}
	if _, err := os.Stat(filepath.Join(dataDir, store.FileName)); err != nil {
		return nil
	}
	db, err := store.Open(dataDir)
	if err != nil {
		return nil
	}
	return db
}

func cachedSelfID(dataDir string) int64 {
	db := openExistingStore(dataDir)
	if db == nil {
		return 0
	}
	var self int64
	_, _ = store.GetKV(context.Background(), db.Q(), store.KeyPeersSelf, &self)
	return self
}

func cachedUsername(dataDir string, peerID int64) string {
	if peerID == 0 {
		return ""
	}
	var ref string
	switch {
	case peerID < -tgChannelShift:
		ref = fmt.Sprintf("channel:%d", -(peerID + tgChannelShift))
	case peerID > 0:
		ref = fmt.Sprintf("user:%d", peerID)
	default:
		return ""
	}
	db := openExistingStore(dataDir)
	if db == nil {
		return ""
	}
	// Если в кэше больше одного username для одного ref (после переименования
	// старое имя остаётся в таблице), не угадываем — иначе ссылка может открыть
	// чужой чат, если старый username занял другой человек.
	rows, err := db.Q().QueryContext(context.Background(),
		"SELECT name FROM peer_usernames WHERE ref = ? LIMIT 2", ref)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if rows.Scan(&name) == nil {
			names = append(names, name)
		}
	}
	if len(names) != 1 {
		return ""
	}
	return names[0]
}
