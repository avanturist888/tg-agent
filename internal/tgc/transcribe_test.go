package tgc

import (
	"context"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"tgagent/internal/omap"
)

func TestTranscriptCacheKeepsEngine(t *testing.T) {
	// старая запись — расшифровка Telegram без проверки языка
	cache := TranscriptCache{Dir: t.TempDir()}
	cache.Put("chat:1", Transcript{Text: "старый текст", Engine: EngineTelegram})
	if got, ok := cache.Get("chat:1"); !ok || got.Text != "старый текст" || got.Engine != EngineTelegram {
		t.Fatalf("старая запись: %+v %v", got, ok)
	}
	cache.Put("chat:2", Transcript{Status: "done", Text: "новый", Engine: "gigaam-v3_e2e_rnnt", Language: "ru"})
	got, ok := cache.Get("chat:2")
	if !ok || got.Text != "новый" || got.Engine != "gigaam-v3_e2e_rnnt" || got.Language != "ru" || got.Status != "done" {
		t.Fatalf("новая запись: %+v %v", got, ok)
	}
	if old, _ := cache.Get("chat:1"); old.Text != "старый текст" {
		t.Fatal("старая запись потерялась при записи новой")
	}

	longDur := 300.0
	if to := TranscribeTimeout(&longDur); to != 90*time.Second {
		t.Fatalf("TranscribeTimeout(300s) = %v, ждали 90s", to)
	}

	msg := omap.New()
	ApplyTranscript(msg, got)
	if e, _ := msg.Get("transcript_engine"); e != "gigaam-v3_e2e_rnnt" {
		t.Fatalf("агент должен видеть, чем расшифровано: %v", e)
	}
	if l, _ := msg.Get("transcript_language"); l != "ru" {
		t.Fatalf("язык: %v", l)
	}
}

func TestAttachTranscriptsSkipsLocalOnLongVoiceAndUsesCachedTelegram(t *testing.T) {
	voiceMsg := &tg.Message{
		ID:     101,
		PeerID: &tg.PeerUser{UserID: 55},
		Media: &tg.MessageMediaDocument{
			Document: &tg.Document{
				ID: 9001,
				Attributes: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeAudio{Voice: true, Duration: 172},
				},
			},
		},
	}
	tgCalls := 0
	c := &Conn{Peers: &PeerCache{data: newPeerData()}}
	c.API = tg.NewClient(historySinceInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
		switch in.(type) {
		case *tg.MessagesGetMessagesRequest:
			out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{
				Messages: []tg.MessageClass{voiceMsg},
			}
			return nil
		case *tg.MessagesTranscribeAudioRequest:
			tgCalls++
			out.(*tg.MessagesTranscribedAudio).Pending = false
			out.(*tg.MessagesTranscribedAudio).Text = "готовый текст от telegram"
			return nil
		default:
			t.Fatalf("unexpected RPC %T", in)
			return nil
		}
	}))

	localCalls := 0
	local := STT{
		Dir: t.TempDir(),
		Local: func(context.Context, string) (LocalResult, error) {
			localCalls++
			return LocalResult{}, nil
		},
	}
	cache := TranscriptCache{Dir: t.TempDir()}
	target := Target{Kind: "user", ID: 55, Input: &tg.InputPeerUser{UserID: 55}}

	// 1. Длинное голосовое (172с > 90с): Local не вызывается, сразу Telegram → в кэш.
	m1 := omap.New().Set("id", 101).Set("media", "voice").Set("duration", 172.0)
	c.AttachTranscripts(context.Background(), target, []*omap.Map{m1}, cache, 5, local, nil)
	if localCalls != 0 {
		t.Fatalf("для голосового 172с Local не должен вызываться в AttachTranscripts, вызван %d раз", localCalls)
	}
	if tgCalls != 1 {
		t.Fatalf("ожидали 1 вызов Telegram Transcribe, получили %d", tgCalls)
	}
	if got, _ := m1.Get("transcript"); got != "готовый текст от telegram" {
		t.Fatalf("transcript = %v", got)
	}

	// 2. Повторное чтение: берёт готовый Telegram-транскрипт из кэша, не трогая ни Local, ни Telegram.
	m2 := omap.New().Set("id", 101).Set("media", "voice").Set("duration", 172.0)
	c.AttachTranscripts(context.Background(), target, []*omap.Map{m2}, cache, 5, local, nil)
	if localCalls != 0 || tgCalls != 1 {
		t.Fatalf("повторное чтение должно брать кэш: localCalls=%d tgCalls=%d", localCalls, tgCalls)
	}
	if got, _ := m2.Get("transcript"); got != "готовый текст от telegram" {
		t.Fatalf("cached transcript = %v", got)
	}
}
