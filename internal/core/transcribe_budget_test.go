package core

import (
	"testing"
	"time"
)

func TestLocalSTTBudget(t *testing.T) {
	// Полный вызов tg_transcribe (150s): auto получает 75s (оставляя 75s на Telegram),
	// gigaam получает 120s (оставляя 30s до потолка 150s < 3m0s).
	dl := time.Now().Add(transcribeCallBudget)
	if got := localSTTBudget("auto", dl); got < 70*time.Second || got > 75*time.Second {
		t.Fatalf("auto budget = %v, want ~75s", got)
	}
	if got := localSTTBudget("gigaam", dl); got < 115*time.Second || got > 120*time.Second {
		t.Fatalf("gigaam budget = %v, want ~120s", got)
	}
	// Короткое окно (35s, как в maxAttachTranscripts): половина на GigaAM, половина на MAX.
	short := time.Now().Add(35 * time.Second)
	if got := localSTTBudget("", short); got < 15*time.Second || got > 18*time.Second {
		t.Fatalf("short budget = %v, want ~17s", got)
	}
	// Почти истёкший дедлайн: 0 (пропускаем GigaAM).
	if got := localSTTBudget("auto", time.Now().Add(8*time.Second)); got != 0 {
		t.Fatalf("tiny budget = %v, want 0", got)
	}
}
