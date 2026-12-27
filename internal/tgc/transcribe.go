package tgc

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gotd/td/tg"

	"tgagent/internal/omap"
	"tgagent/internal/store"
)

// TranscriptKey — ключ расшифровки Telegram: стабильный marked id чата (не
// alias — его могут переназначить на другой чат), сообщение и сама запись.
func TranscriptKey(peer int64, msg *tg.Message) string {
	return fmt.Sprintf("tg:%d:%d:%d", peer, msg.ID, mediaID(msg))
}

// TranscriptCache — расшифровки по ключу (Telegram — TranscriptKey) (таблица
// transcripts в data/state.db профиля Dir). Голосовое не меняется, поэтому
// готовый текст храним навсегда, с движком, которым расшифровано.
type TranscriptCache struct{ Dir string }

// Get — готовая расшифровка из кэша.
func (c TranscriptCache) Get(key string) (Transcript, bool) {
	db, err := store.Open(c.Dir)
	if err != nil {
		return Transcript{}, false
	}
	var t Transcript
	err = db.Q().QueryRowContext(context.Background(), "SELECT text, engine, language FROM transcripts WHERE key = ?", key).
		Scan(&t.Text, &t.Engine, &t.Language)
	if err != nil {
		return Transcript{}, false
	}
	t.Status = "done"
	return t, true
}

// Put — запомнить готовую расшифровку.
func (c TranscriptCache) Put(key string, got Transcript) {
	db, err := store.Open(c.Dir)
	if err != nil {
		return
	}
	_, _ = db.Q().ExecContext(context.Background(), `INSERT INTO transcripts(key, text, engine, language) VALUES(?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET text = excluded.text, engine = excluded.engine, language = excluded.language`,
		key, got.Text, got.Engine, got.Language)
}

// STTHint — что делать, если Telegram не расшифровал.
const STTHint = "скачай голосовое через tg_download_file и расшифруй своим STT (whisper и т.п.)"

// TranscribeTimeout — сколько ждать финала от Telegram: ~0,3 с на секунду
// записи с запасом 30 с, но не дольше 90 с (укладываемся в 3m таймаут MCP).
func TranscribeTimeout(duration *float64) time.Duration {
	d := 60.0
	if duration != nil {
		d = *duration
	}
	return time.Duration(min(90.0, 30.0+0.3*d) * float64(time.Second))
}

// EngineTelegram — встроенная расшифровка Telegram.
const EngineTelegram = "telegram"

// Transcript — результат расшифровки.
type Transcript struct {
	Status  string // done / pending
	Text    string
	Partial string
	// Engine — чем расшифровано: telegram или gigaam-<модель>
	Engine string
	// Language — язык речи, если его определяли (детектор перед GigaAM)
	Language string
	// NoSpeech — речи не слышно (текст пустой не по ошибке)
	NoSpeech bool
	// LocalError — своя расшифровка сорвалась, поэтому Telegram
	LocalError string
}

// LocalResult — ответ своей расшифровки (GigaAM).
type LocalResult struct {
	Done     bool // расшифровано; false — речь не русская, это дело Telegram
	Text     string
	Engine   string
	Language string
	Speech   bool
}

// STT — своя расшифровка перед Telegram: голосовое скачивается в Dir и
// уходит в Local. Local == nil — только Telegram.
type STT struct {
	Local    func(ctx context.Context, path string) (LocalResult, error)
	Dir      string
	MaxBytes int64
}

// LocalMessage — расшифровать запись сообщения msg своими силами (спойлеры
// вызывающий проверил на этом же msg). ok = false — дальше Telegram
// (got.Language/LocalError — почему).
func (c *Conn) LocalMessage(ctx context.Context, msg *tg.Message, o STT) (got Transcript, ok bool) {
	if o.Local == nil {
		return Transcript{}, false
	}
	file, err := c.DownloadMessage(ctx, msg, o.Dir, o.MaxBytes)
	if err != nil {
		return Transcript{LocalError: "голосовое не скачалось: " + err.Error()}, false
	}
	return LocalFile(ctx, file.Path, o)
}

// LocalFile — то же для уже скачанного файла.
func LocalFile(ctx context.Context, path string, o STT) (Transcript, bool) {
	r, err := o.Local(ctx, path)
	if err != nil {
		return Transcript{LocalError: err.Error()}, false
	}
	if !r.Done {
		return Transcript{Language: r.Language}, false
	}
	return Transcript{Status: "done", Text: r.Text, Engine: r.Engine, Language: r.Language, NoSpeech: !r.Speech}, true
}

// Transcribe — встроенная расшифровка Telegram (кнопка «→A»).
//
// Telegram отдаёт её частями: сначала pending с растущим текстом, и только
// ответ с pending=false содержит всё. Промежуточный текст — это обрезок,
// выдавать его за расшифровку нельзя. verify (если задан) перепроверяет
// идентичность сообщения и разрешение на спойлер до каждого RPC и перед
// выдачей любого результата (включая partial).
func (c *Conn) Transcribe(ctx context.Context, t Target, msgID int, timeout time.Duration, verify func() error) (Transcript, error) {
	check := func() error {
		if verify == nil {
			return nil
		}
		return verify()
	}
	if err := check(); err != nil {
		return Transcript{}, err
	}
	wantPeer := t.MarkedID()
	req := &tg.MessagesTranscribeAudioRequest{Peer: t.Input, MsgID: msgID}
	var updates <-chan *tg.UpdateTranscribedAudio
	if c.hub != nil {
		var stop func()
		updates, stop = c.hub.watchTranscribed(wantPeer, msgID)
		defer stop()
	}
	res, err := c.API.MessagesTranscribeAudio(ctx, req)
	if err != nil {
		return Transcript{}, err
	}
	if !res.Pending {
		if err := check(); err != nil {
			return Transcript{}, err
		}
		return Transcript{Status: "done", Text: res.Text}, nil
	}
	wantID := res.TranscriptionID
	latest := res.Text
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		wait := min(5*time.Second, max(100*time.Millisecond, time.Until(deadline)))
		select {
		case <-ctx.Done():
			return Transcript{}, ctx.Err()
		case u := <-updates:
			if u == nil || u.Peer == nil || MarkedPeerID(u.Peer) != wantPeer || u.MsgID != msgID {
				continue
			}
			if wantID != 0 && u.TranscriptionID != wantID {
				continue
			}
			if len(u.Text) >= len(latest) {
				latest = u.Text
			}
			if !u.Pending {
				if err := check(); err != nil {
					return Transcript{}, err
				}
				return Transcript{Status: "done", Text: u.Text}, nil
			}
		case <-time.After(wait):
			if err := check(); err != nil {
				return Transcript{}, err
			}
			again, err := c.API.MessagesTranscribeAudio(ctx, req)
			if err != nil {
				return Transcript{}, err
			}
			if wantID != 0 && again.TranscriptionID != 0 && again.TranscriptionID != wantID {
				continue
			}
			if wantID == 0 && again.TranscriptionID != 0 {
				wantID = again.TranscriptionID
			}
			if !again.Pending {
				if err := check(); err != nil {
					return Transcript{}, err
				}
				return Transcript{Status: "done", Text: again.Text}, nil
			}
			if len(again.Text) >= len(latest) {
				latest = again.Text
			}
		}
	}
	if err := check(); err != nil {
		return Transcript{}, err
	}
	return Transcript{Status: "pending", Partial: latest}, nil
}

// ApplyTranscript раскладывает результат по полям так, чтобы обрезок не
// выглядел готовым текстом.
func ApplyTranscript(msg *omap.Map, got Transcript) {
	msg.Set("transcript_status", got.Status)
	if got.Status == "done" {
		msg.Set("transcript", got.Text)
	} else {
		msg.Set("transcript", nil)
	}
	applyEngine(msg, got)
	if got.Status == "pending" {
		msg.Set("transcript_partial", got.Partial)
		msg.Set("transcript_hint", "расшифровка ещё не закончена, transcript_partial — только начало. "+
			"Повтори tg_transcribe чуть позже (она ждёт дольше) или "+STTHint)
	}
}

// applyEngine — чем расшифровано и на каком языке речь.
func applyEngine(msg *omap.Map, got Transcript) {
	if got.Engine != "" {
		msg.Set("transcript_engine", got.Engine)
	}
	if got.Language != "" {
		msg.Set("transcript_language", got.Language)
	}
	if got.NoSpeech {
		msg.Set("transcript_hint", "речи в записи не слышно")
	}
	if got.LocalError != "" {
		msg.Set("transcript_local_error", got.LocalError)
	}
}

func spoilerTranscript(msg *omap.Map) {
	// запись под спойлером: ни расшифровки, ни кэша без согласия владельца
	msg.Set("transcript", nil)
	msg.Set("transcript_status", "spoiler_hidden")
	msg.Set("transcript_hint", "запись под спойлером — открыть её может только владелец: tg_request_spoiler")
}

// readChatMaxLocalSec — голосовые длиннее этого порога в tg_read_chat не
// гоняются через локальный GigaAM синхронно (на CPU они не укладываются в
// короткое окно чтения чата): сразу пробуем быстрый Telegram, а полная
// расшифровка — через tg_transcribe.
const readChatMaxLocalSec = 90.0

// AttachTranscripts дописывает расшифровку к голосовым и кружкам. Чтение
// чата не должно висеть минутами: ждём в пределах общего бюджета, остальное
// агент доводит через tg_transcribe. Записи берутся заново одним запросом:
// спойлер (allow — открыл ли его владелец) проверяется на том же сообщении,
// что скачивается и расшифровывается, а кэш — по чату и самой записи.
func (c *Conn) AttachTranscripts(ctx context.Context, t Target, msgs []*omap.Map, cache TranscriptCache, budget int, o STT, allow SpoilerAllow) {
	window := 20 * time.Second
	if o.Local != nil {
		window = 35 * time.Second // короткий бюджет чтения чата (хватает на холодный старт + короткую запись)
	}
	deadline := time.Now().Add(window)
	var (
		voices []*omap.Map
		ids    []int
	)
	for _, msg := range msgs {
		media, _ := msg.Get("media")
		if media != "voice" && media != "video_note" {
			continue
		}
		if ms, _ := msg.Get("media_spoiler"); ms == true {
			if hidden, _ := msg.Get("spoiler_hidden"); hidden == true {
				spoilerTranscript(msg)
				continue
			}
		}
		idv, _ := msg.Get("id")
		id, _ := idv.(int)
		voices = append(voices, msg)
		ids = append(ids, id)
	}
	if len(voices) == 0 {
		return
	}
	fresh := map[int]*tg.Message{}
	batch, err := c.Messages(ctx, t, ids)
	if err == nil {
		for _, m := range batch.Messages {
			if v, ok := m.(*tg.Message); ok && (IsVoice(v) || IsVideoNote(v)) {
				fresh[v.ID] = v
			}
		}
	}
	for i, msg := range voices {
		id := ids[i]
		v := fresh[id]
		if v == nil {
			msg.Set("transcript", nil)
			msg.Set("transcript_status", "not_requested")
			msg.Set("transcript_hint", "запись не перечиталась — вызови tg_transcribe")
			continue
		}
		if MediaHiddenBySpoiler(v) && (allow == nil || !allow(v)) {
			spoilerTranscript(msg)
			continue
		}
		key := TranscriptKey(t.MarkedID(), v)
		if cached, ok := cache.Get(key); ok {
			ApplyTranscript(msg, cached)
			continue
		}
		left := time.Until(deadline)
		if budget <= 0 || left < 5*time.Second {
			msg.Set("transcript", nil)
			msg.Set("transcript_status", "not_requested")
			msg.Set("transcript_hint", "не успел расшифровать в этом вызове — вызови tg_transcribe")
			continue
		}
		budget--
		var dur *float64
		if d, ok := msg.Get("duration"); ok {
			if f, ok := d.(float64); ok {
				dur = &f
			}
		}
		var local Transcript
		if o.Local != nil && (dur == nil || *dur <= readChatMaxLocalSec) {
			lctx, cancel := context.WithDeadline(ctx, deadline)
			var ok bool
			local, ok = c.LocalMessage(lctx, v, o)
			cancel()
			if ok {
				ApplyTranscript(msg, local)
				cache.Put(key, local)
				continue
			}
		}
		verifyVoice := func() error {
			m, _, err := c.Message(ctx, t, id)
			if err != nil {
				return err
			}
			cur, ok := m.(*tg.Message)
			if !ok || cur == nil || (!IsVoice(cur) && !IsVideoNote(cur)) {
				return fmt.Errorf("запись %d изменилась или удалена", id)
			}
			if TranscriptKey(t.MarkedID(), cur) != key {
				return fmt.Errorf("запись %d сменилась", id)
			}
			_, err = CheckSpoiler(cur, allow)
			return err
		}
		got, err := c.Transcribe(ctx, t, id, max(time.Second, min(time.Until(deadline), TranscribeTimeout(dur))), verifyVoice)
		got.Engine, got.Language, got.LocalError = EngineTelegram, local.Language, local.LocalError
		if err != nil {
			var sd *SpoilerDenied
			if errors.As(err, &sd) {
				spoilerTranscript(msg)
				continue
			}
			msg.Set("transcript", nil)
			msg.Set("transcript_status", "error")
			msg.Set("transcript_error", RPCErrorText(err))
			msg.Set("transcript_hint", "Telegram не расшифровал — "+STTHint)
			applyEngine(msg, got)
			continue
		}
		ApplyTranscript(msg, got)
		if got.Status == "done" {
			cache.Put(key, got)
		}
	}
}

// RPCErrorText — ошибка Telegram в виде «RPCError: MSG_VOICE_TOO_LONG».
func RPCErrorText(err error) string {
	if code := RPCMessage(err); code != "" {
		return "RPCError: " + code
	}
	return err.Error()
}
