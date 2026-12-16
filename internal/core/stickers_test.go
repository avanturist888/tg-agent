package core

import (
	"context"
	"testing"

	"tgagent/internal/config"
	"tgagent/internal/outbox"
	"tgagent/internal/tgc"
)

func TestParseStickerRefAndCustomEmojiReaction(t *testing.T) {
	pack, id, err := ParseStickerRef("CatsPack/6111222333444555666")
	if err != nil || pack != "CatsPack" || id != 6111222333444555666 {
		t.Fatalf("got (%q, %d, %v)", pack, id, err)
	}
	for _, bad := range []string{"", "CatsPack", "CatsPack/", "/123", "CatsPack/0", "CatsPack/-5", "Cats Pack/123", "a/b/123"} {
		if _, _, err := ParseStickerRef(bad); err == nil {
			t.Fatalf("ParseStickerRef(%q) expected error", bad)
		}
	}

	cid, ok, err := ParseCustomEmojiReaction("custom:5368324170671202286")
	if err != nil || !ok || cid != 5368324170671202286 {
		t.Fatalf("got (%d, %v, %v)", cid, ok, err)
	}
	if _, ok, err := ParseCustomEmojiReaction("👍"); ok || err != nil {
		t.Fatalf("plain emoji should not match custom: (%v, %v)", ok, err)
	}
	if _, ok, err := ParseCustomEmojiReaction("custom:abc"); !ok || err == nil {
		t.Fatalf("invalid custom emoji expected error, got (%v, %v)", ok, err)
	}
}

func TestDraftStickerLifecycle(t *testing.T) {
	s := watchEnv(t)
	s.DraftTTLMin = 30
	s.Chats = map[string]config.ChatRule{
		"team": {Alias: "team", Peer: int64(100), Title: "Team", Read: true, Send: true},
	}
	s.ChatOrder = []string{"team"}

	out, err := DraftSticker(context.Background(), s, "team", "CatsPack/6111222333444555666", nil, "тест", 0, "")
	if err != nil {
		t.Fatalf("DraftSticker failed: %v", err)
	}
	draftID, _ := out.Get("draft_id")
	idStr := draftID.(string)

	// Проверяем сохранение в state.db
	d, err := outbox.New(s.DataDir()).Get(idStr)
	if err != nil {
		t.Fatalf("outbox.Get failed: %v", err)
	}
	if d.Sticker != "CatsPack/6111222333444555666" {
		t.Fatalf("d.Sticker = %q, want CatsPack/6111222333444555666", d.Sticker)
	}

	// Нельзя править текст черновика стикера
	if err := EditDraft(context.Background(), s, idStr, "новый текст", "owner"); err == nil {
		t.Fatal("EditDraft should reject sticker draft")
	}

	// Отправка через sendDraft вызывает SendSticker
	fs := &fakeSender{}
	res, err := sendDraft(context.Background(), fs, tgc.Target{Kind: "user", ID: 100}, d)
	if err != nil {
		t.Fatalf("sendDraft failed: %v", err)
	}
	if fmtVal, _ := res.Get("format"); fmtVal != "sticker" {
		t.Fatalf("format = %v, want sticker", fmtVal)
	}

	// В MAX стикеры и кастомные реакции запрещены с понятной ошибкой
	maxS := watchEnv(t)
	maxS.Network = config.NetMAX
	maxS.Reactions = true
	maxS.Chats = map[string]config.ChatRule{
		"team": {Alias: "team", Peer: int64(100), Title: "Team", Read: true, Send: true},
	}
	maxS.ChatOrder = []string{"team"}
	if _, err := DraftSticker(context.Background(), maxS, "team", "CatsPack/123", nil, "", 0, ""); err == nil {
		t.Fatal("DraftSticker should fail on MAX")
	}
	if _, err := React(context.Background(), maxS, "team", 1, "custom:123"); err == nil {
		t.Fatal("React custom emoji should fail on MAX")
	}
}
