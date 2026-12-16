package core

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"tgagent/internal/config"
	"tgagent/internal/omap"
	"tgagent/internal/outbox"
	"tgagent/internal/tgc"
)

// ParseStickerRef разбирает ссылку на стикер "<pack>/<document_id>".
func ParseStickerRef(ref string) (pack string, docID int64, err error) {
	ref = strings.TrimSpace(ref)
	p, rawID, ok := strings.Cut(ref, "/")
	p = strings.TrimSpace(p)
	rawID = strings.TrimSpace(rawID)
	if !ok || p == "" || rawID == "" || strings.ContainsAny(p, "/ \t\r\n") {
		return "", 0, &Bad{"Неверный формат стикера: нужен '<pack>/<id>' из tg_stickers."}
	}
	id, perr := strconv.ParseInt(rawID, 10, 64)
	if perr != nil || id <= 0 {
		return "", 0, &Bad{"Неверный id стикера: нужен '<pack>/<число>' из tg_stickers."}
	}
	return p, id, nil
}

// ParseCustomEmojiReaction разбирает кастомную реакцию "custom:<document_id>".
func ParseCustomEmojiReaction(emoji string) (int64, bool, error) {
	rawID, ok := strings.CutPrefix(emoji, "custom:")
	if !ok {
		return 0, false, nil
	}
	id, err := strconv.ParseInt(strings.TrimSpace(rawID), 10, 64)
	if err != nil || id <= 0 {
		return 0, true, &Bad{"Неверный id кастомного эмодзи: нужен формат custom:<число>."}
	}
	return id, true, nil
}

// Stickers — tg_stickers: список установленных паков кастомных эмодзи/стикеров
// или содержимое конкретного пака (pack = short_name).
func Stickers(ctx context.Context, s *config.Settings, kind, pack, query string, limit int) (*omap.Map, error) {
	if !s.IsTelegram() {
		return nil, &Bad{"Стикеры и кастомные эмодзи доступны только в Telegram."}
	}
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" {
		kind = "emoji"
	}
	if kind != "emoji" && kind != "sticker" {
		return nil, &Bad{"kind: только 'emoji' (кастомные эмодзи) или 'sticker' (стикеры)."}
	}
	pack = strings.TrimSpace(pack)
	var out *omap.Map
	err := tgc.Run(ctx, s, tgc.Opts{}, func(ctx context.Context, c *tgc.Conn) error {
		var err error
		if pack != "" {
			out, err = c.GetStickerPack(ctx, pack, query, limit)
		} else {
			out, err = c.ListStickerPacks(ctx, kind == "emoji", query, limit)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if p := config.Profile(); p != "" {
		out.Set("account", p)
	}
	return out, nil
}

// ViewSticker — скачать превью-картинку стикера или кастомного эмодзи в память.
func ViewSticker(ctx context.Context, s *config.Settings, pack, viewID string) (*tgc.Image, error) {
	if !s.IsTelegram() {
		return nil, &Bad{"Стикеры и кастомные эмодзи доступны только в Telegram."}
	}
	docID, err := strconv.ParseInt(strings.TrimSpace(viewID), 10, 64)
	if err != nil || docID <= 0 {
		return nil, &Bad{"Неверный view_id: нужен числовой id из tg_stickers."}
	}
	var img *tgc.Image
	err = tgc.Run(ctx, s, tgc.Opts{}, func(ctx context.Context, c *tgc.Conn) error {
		var err error
		img, err = c.FetchStickerPreview(ctx, strings.TrimSpace(pack), docID)
		return err
	})
	return img, err
}

// DraftSticker — черновик отправки стикера (через тот же контур подтверждения и автоотправки).
func DraftSticker(ctx context.Context, s *config.Settings, chat, sticker string, replyTo *int64, note string, topic int, scheduleAt string) (*omap.Map, error) {
	rule, err := sendable(s, chat)
	if err != nil {
		return nil, err
	}
	if n := netOf(s); n != nil {
		return nil, &Bad{"Отправка стикеров поддерживается только в Telegram (в " + n.name() + " недоступна)."}
	}
	pack, docID, err := ParseStickerRef(sticker)
	if err != nil {
		return nil, err
	}
	canonical := fmt.Sprintf("%s/%d", pack, docID)
	auto := rule.AutoSend()
	publishAt, err := parseScheduleAt(s, auto, scheduleAt)
	if err != nil {
		return nil, err
	}
	topic, topicName, err := draftTopic(ctx, s, rule, topic, replyTo)
	if err != nil {
		return nil, err
	}
	opts := outbox.CreateOpts{
		Chat: rule.Alias, ReplyTo: replyTo, TTLMin: s.DraftTTLMin,
		Note: note, Origin: draftOrigin(s), Topic: topic, TopicTitle: topicName,
		Sticker: canonical, ScheduleAt: publishAt,
	}
	if auto {
		at := time.Now().Add(time.Duration(s.AutoSendDelaySec) * time.Second)
		opts.SendAt = &at
	}
	d, err := outbox.New(s.DataDir()).Create(opts)
	if err != nil {
		return nil, err
	}
	kv := []any{"draft_id", d.ID, "chat", rule.Alias, "sticker", canonical}
	if topic != 0 {
		kv = append(kv, "topic", topic)
	}
	if auto {
		kv = append(kv, "auto_send_at", *d.SendAt)
	}
	if d.ScheduleAt != nil {
		kv = append(kv, "schedule_at", scheduleText(d))
	}
	logEvent(s, "draft_sticker", kv...)
	out := omap.New().Set("draft_id", d.ID).Set("chat", s.Ref(rule.Alias))
	if topic != 0 {
		out.Set("topic", omap.New().Set("id", topic).Set("title", topicName))
	}
	out.Set("sticker", d.Sticker).Set("reply_to", d.ReplyTo).Set("expires_at", d.ExpiresAt)
	return finishDraft(ctx, s, rule, d, out, note, auto)
}
