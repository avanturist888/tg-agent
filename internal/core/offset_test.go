package core

import (
	"context"
	"testing"

	"tgagent/internal/config"
	"tgagent/internal/store"
)

func TestOffsetFollowsBot(t *testing.T) {
	old := config.Root
	config.Root = t.TempDir()
	t.Cleanup(func() { config.Root = old })
	first := &config.Settings{BotToken: "111:aaa"}
	second := &config.Settings{BotToken: "222:bbb"}

	// старая запись без id бота: служба при старте подписывает её текущим ботом
	db, err := stateDB(first)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutKV(context.Background(), db.Q(), store.KeyBotOffset, botOffset{Offset: 900}); err != nil {
		t.Fatal(err)
	}
	tagOffset(first)
	if got := readOffset(first); got != 900 {
		t.Fatalf("тот же бот: смещение %d", got)
	}
	// бот сменили — его апдейты с начала, иначе нажатия съедятся
	if got := readOffset(second); got != 0 {
		t.Fatalf("новый бот: смещение %d, ждали 0", got)
	}
	writeOffset(second, 5)
	if readOffset(second) != 5 || readOffset(first) != 0 {
		t.Fatal("смещение принадлежит последнему боту")
	}
}
