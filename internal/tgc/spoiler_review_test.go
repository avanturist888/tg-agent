package tgc

// Тесты к замечаниям ревью TG-58 (раунд 1).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"

	"tgagent/internal/omap"
)

func todoAppendMsg(t *testing.T, url string) *tg.MessageService {
	item := "Купить подарок: часы Rolex"
	off, n := at(t, item, "часы Rolex")
	return &tg.MessageService{ID: 20, PeerID: &tg.PeerUser{UserID: 42}, FromID: &tg.PeerUser{UserID: 42}, Date: 100,
		Action: &tg.MessageActionTodoAppendTasks{List: []tg.TodoItem{
			{ID: 3, Title: tg.TextWithEntities{Text: item, Entities: []tg.MessageEntityClass{
				&tg.MessageEntityBold{Offset: 0, Length: 6},
				&tg.MessageEntitySpoiler{Offset: off, Length: n},
				&tg.MessageEntityTextURL{Offset: off, Length: 4, URL: url},
			}}},
			{ID: 4, Title: tg.TextWithEntities{Text: "Открытка"}},
		}}}
}

// P1.1: пункты, добавленные в чеклист служебным сообщением.
func TestServiceTodoAppendSpoiler(t *testing.T) {
	c, b := testConn(), testBatch()
	m := todoAppendMsg(t, "https://shop.example/rolex")
	if !HasSpoilers(m) {
		t.Fatal("спойлер в добавленных пунктах не найден")
	}
	out := c.Serialize(m, b)
	s := js(out)
	for _, leak := range []string{"Rolex", "часы", "shop.example"} {
		if strings.Contains(s, leak) {
			t.Fatalf("утечка %q: %s", leak, s)
		}
	}
	if !strings.Contains(s, SpoilerMask) || !strings.Contains(s, "Открытка") || !strings.Contains(s, "Купить") {
		t.Fatalf("маска или открытое: %s", s)
	}
	if v, _ := out.Get("spoiler_hidden"); v != true {
		t.Fatal("нет spoiler_hidden")
	}
	if text, _ := out.Get("text"); !strings.Contains(text.(string), SpoilerMask) {
		t.Fatalf("text: %v", text)
	}
	open := js(c.SerializeWithSpoilers(m, b, func(tg.MessageClass) bool { return true }))
	if !strings.Contains(open, "часы Rolex") || !strings.Contains(open, "spoiler_revealed") {
		t.Fatalf("открытое: %s", open)
	}
	// исходное сообщение не тронуто
	if a := m.Action.(*tg.MessageActionTodoAppendTasks); !strings.Contains(a.List[0].Title.Text, "Rolex") || len(a.List[0].Title.Entities) != 3 {
		t.Fatal("hideService поменял исходное")
	}
	fp := SpoilerFingerprint(m)
	if len(fp) != 64 || fp != SpoilerFingerprint(todoAppendMsg(t, "https://shop.example/rolex")) {
		t.Fatalf("отпечаток: %s", fp)
	}
	if SpoilerFingerprint(todoAppendMsg(t, "https://other.example")) == fp {
		t.Fatal("другая ссылка под спойлером — тот же отпечаток")
	}
	if h := SpoilerPreviewHTML(m, 500); !strings.Contains(h, "<tg-spoiler>часы Rolex</tg-spoiler>") || !strings.Contains(h, "Открытка") {
		t.Fatalf("карточка: %q", h)
	}
	if SearchVisible(m, "rolex") || !SearchVisible(m, "подарок открытка") {
		t.Fatal("поиск по добавленным пунктам")
	}
	if SenderName(m, b) != "Аня" || MessageDate(m) != 100 {
		t.Fatal("автор или дата служебного")
	}
}

// P1.2: маска сама по себе не совпадает с запросом.
func TestSearchVisibleIgnoresMask(t *testing.T) {
	text := "пароль: 12345"
	m := &tg.Message{Message: text, Entities: []tg.MessageEntityClass{spoilerOn(t, text, "12345")}}
	for _, q := range []string{"спойлер", "скрыт", "спойлер скрыт", "[спойлер"} {
		if SearchVisible(m, q) {
			t.Fatalf("маска нашлась по %q", q)
		}
	}
	// слово, разрезанное спойлером, не склеивается
	text = "тайна"
	cut := &tg.Message{Message: text, Entities: []tg.MessageEntityClass{spoilerOn(t, text, "на")}}
	if SearchVisible(cut, "тайна") {
		t.Fatal("слово через спойлер")
	}
	// «спойлер» в открытом тексте — находка честная
	text = "спойлер к фильму: финал"
	open := &tg.Message{Message: text, Entities: []tg.MessageEntityClass{spoilerOn(t, text, "финал")}}
	if !SearchVisible(open, "спойлер") || SearchVisible(open, "финал") {
		t.Fatal("открытое слово «спойлер»")
	}
	rich := &tg.Message{}
	rich.SetRichMessage(tg.RichMessage{Blocks: []tg.PageBlockClass{&tg.PageBlockParagraph{Text: &tg.TextConcat{Texts: []tg.RichTextClass{
		&tg.TextPlain{Text: "видно "}, &tg.TextSpoiler{Text: &tg.TextPlain{Text: "секрет"}}}}}}})
	if SearchVisible(rich, "скрыт") || SearchVisible(rich, "секрет") || !SearchVisible(rich, "видно") {
		t.Fatal("поиск по rich")
	}
}

func richMsg(text tg.RichTextClass) *tg.Message {
	m := &tg.Message{ID: 30, PeerID: &tg.PeerUser{UserID: 42}}
	m.SetRichMessage(tg.RichMessage{Blocks: []tg.PageBlockClass{&tg.PageBlockParagraph{Text: text}}})
	return m
}

// P1.3: спойлер внутри ссылки, почты, телефона и упоминания прячет их
// целиком; карточка владельцу — в <tg-spoiler>, а не ||…||.
func TestRichNestedSpoilers(t *testing.T) {
	c, b := testConn(), testBatch()
	for name, node := range map[string]tg.RichTextClass{
		"url":     &tg.TextURL{Text: &tg.TextSpoiler{Text: &tg.TextPlain{Text: "тайна"}}, URL: "https://secret.example/x"},
		"email":   &tg.TextEmail{Text: &tg.TextSpoiler{Text: &tg.TextPlain{Text: "тайна"}}, Email: "boss@secret.example"},
		"phone":   &tg.TextPhone{Text: &tg.TextSpoiler{Text: &tg.TextPlain{Text: "тайна"}}, Phone: "+70000000099"},
		"mention": &tg.TextMentionName{Text: &tg.TextSpoiler{Text: &tg.TextPlain{Text: "тайна"}}, UserID: 99},
		"at":      &tg.TextMention{Text: &tg.TextSpoiler{Text: &tg.TextPlain{Text: "@secretuser"}}},
	} {
		m := richMsg(&tg.TextConcat{Texts: []tg.RichTextClass{&tg.TextPlain{Text: "до "}, node, &tg.TextPlain{Text: " после"}}})
		if !HasSpoilers(m) {
			t.Fatalf("%s: спойлер не найден", name)
		}
		out := c.Serialize(m, b)
		s := js(out)
		for _, leak := range []string{"тайна", "secret", "000099", "99,", "Боб"} {
			if strings.Contains(s, leak) {
				t.Fatalf("%s: утечка %q: %s", name, leak, s)
			}
		}
		if text, _ := out.Get("text"); text != "до "+SpoilerMask+" после" {
			t.Fatalf("%s: text %q", name, text)
		}
		if _, ok := out.Get("mentions"); ok {
			t.Fatalf("%s: упоминание из спойлера: %s", name, s)
		}
		h := SpoilerPreviewHTML(m, 500)
		if !strings.Contains(h, "<tg-spoiler>") || strings.Contains(h, "||") || strings.Count(h, "<tg-spoiler>") != strings.Count(h, "</tg-spoiler>") {
			t.Fatalf("%s: карточка %q", name, h)
		}
	}
	// открытое упоминание с разметкой — текстом, без дампа структуры
	m := richMsg(&tg.TextMentionName{Text: &tg.TextBold{Text: &tg.TextPlain{Text: "Боб"}}, UserID: 99})
	ms := mentions(m, b)
	if len(ms) != 1 {
		t.Fatalf("упоминания: %v", ms)
	}
	if text, _ := ms[0].Get("text"); text != "**Боб**" {
		t.Fatalf("текст упоминания: %q", text)
	}
	// открытое упоминание со спойлером внутри (владелец открыл) — не дамп
	m = richMsg(&tg.TextMentionName{Text: &tg.TextSpoiler{Text: &tg.TextPlain{Text: "Боб"}}, UserID: 99})
	ms = mentions(m, b)
	if text, _ := ms[0].Get("text"); text != "Боб" {
		t.Fatalf("открытое упоминание со спойлером: %q", text)
	}
	// HTML rich: экранирование и обрезка без разрыва тегов
	m = richMsg(&tg.TextConcat{Texts: []tg.RichTextClass{&tg.TextPlain{Text: "a<b> "},
		&tg.TextSpoiler{Text: &tg.TextPlain{Text: strings.Repeat("&ж", 40)}}}})
	if h := SpoilerPreviewHTML(m, 1000); !strings.HasPrefix(h, "a&lt;b&gt; <tg-spoiler>&amp;ж") {
		t.Fatalf("rich html: %q", h)
	}
	for n := 0; n < 120; n++ {
		h := SpoilerPreviewHTML(m, n)
		if strings.Count(h, "<tg-spoiler>") != strings.Count(h, "</tg-spoiler>") {
			t.Fatalf("разорван тег при %d: %q", n, h)
		}
	}
}

func webpageMsg(t *testing.T, url string, docID int64) *tg.Message {
	text := "смотри " + url
	return &tg.Message{ID: 40, PeerID: &tg.PeerUser{UserID: 42}, Message: text,
		Entities: []tg.MessageEntityClass{spoilerOn(t, text, url)},
		Media: &tg.MessageMediaWebPage{Webpage: &tg.WebPage{ID: 9, URL: url, Document: &tg.Document{ID: docID, Size: 10,
			MimeType: "application/pdf", Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "секретный-план.pdf"}}}}}}
}

// P1.4: файл превью ссылки под спойлером — скрыт так же, как медиа под спойлером.
func TestMediaHiddenBySpoilerWebPage(t *testing.T) {
	c, b := testConn(), testBatch()
	m := webpageMsg(t, "https://secret.example/plan", 5)
	if HasMediaSpoiler(m) || !MediaHiddenBySpoiler(m) {
		t.Fatal("превью со скрытой ссылкой")
	}
	if MediaHiddenBySpoiler(&tg.Message{Message: "x", Media: &tg.MessageMediaWebPage{Webpage: &tg.WebPage{URL: "https://a"}}}) {
		t.Fatal("превью без спойлера скрыто")
	}
	out := c.Serialize(m, b)
	if s := js(out); strings.Contains(s, "секретный") || strings.Contains(s, "secret.example") {
		t.Fatalf("утечка превью: %s", s)
	}
	if v, _ := out.Get("media_spoiler"); v != true {
		t.Fatal("нет media_spoiler")
	}
	if _, err := CheckSpoiler(m, nil); err == nil {
		t.Fatal("CheckSpoiler пропустил превью")
	}
	if _, err := CheckSpoiler(m, func(tg.MessageClass) bool { return true }); err != nil {
		t.Fatal(err)
	}
}

// P1.5: расшифровка — по свежему сообщению, кэш — по чату и записи.
func TestAttachTranscriptsFreshAndKeyed(t *testing.T) {
	voice := func(spoiler bool) *tg.Message {
		return &tg.Message{ID: 5, PeerID: &tg.PeerUser{UserID: 42}, Media: &tg.MessageMediaDocument{Spoiler: spoiler,
			Document: &tg.Document{ID: 77, Size: 10, MimeType: "audio/ogg",
				Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: true, Duration: 3}}}}}
	}
	target := Target{Kind: "user", ID: 42, Input: &tg.InputPeerUser{UserID: 42}}
	cache := TranscriptCache{Dir: t.TempDir()}
	// снимок говорит «открыто», а сообщение уже под спойлером — не расшифровываем
	msg := omap.New().Set("id", 5).Set("media", "voice")
	cache.Put(TranscriptKey(target.MarkedID(), voice(true)), Transcript{Status: "done", Text: "тайное"})
	mediaTestConn(voice(true)).AttachTranscripts(context.Background(), target, []*omap.Map{msg}, cache, 5, STT{}, nil)
	if v, _ := msg.Get("transcript_status"); v != "spoiler_hidden" || strings.Contains(js(msg), "тайное") {
		t.Fatalf("свежий спойлер: %s", js(msg))
	}
	// ключ кэша — по marked id чата и записи: alias не при чём
	k1 := TranscriptKey(42, voice(false))
	if k1 == TranscriptKey(-100777, voice(false)) || k1 != "tg:42:5:77" {
		t.Fatalf("ключ: %s", k1)
	}
	other := voice(false)
	other.Media.(*tg.MessageMediaDocument).Document.(*tg.Document).ID = 78
	if TranscriptKey(42, other) == k1 {
		t.Fatal("другая запись — тот же ключ")
	}
	// из кэша — только своя запись
	cache.Put(TranscriptKey(-100777, voice(false)), Transcript{Status: "done", Text: "чужой чат", Engine: EngineTelegram, Language: "ru"})
	cache.Put(k1, Transcript{Status: "done", Text: "свой", Engine: EngineTelegram, Language: "ru"})
	msg = omap.New().Set("id", 5).Set("media", "voice")
	mediaTestConn(voice(false)).AttachTranscripts(context.Background(), target, []*omap.Map{msg}, cache, 5, STT{}, nil)
	if v, _ := msg.Get("transcript"); v != "свой" {
		t.Fatalf("кэш: %s", js(msg))
	}
}

// P1.5: файл на диске привязан к id медиа — тот же номер сообщения из
// другого чата (alias переназначили) прежний файл не подхватит.
func TestDownloadMessageKeyedByMedia(t *testing.T) {
	downloads := 0
	stubMediaDownloadHooks(t,
		func(_ context.Context, _ *tg.Client, _ tg.InputFileLocationClass, w io.Writer) error {
			downloads++
			_, err := w.Write([]byte("bytes"))
			return err
		},
		func(context.Context, *telegram.Client, int) (telegram.CloseInvoker, error) {
			return &fakeCloseInvoker{}, nil
		})
	doc := func(id int64) *tg.Message {
		return &tg.Message{ID: 11, Media: &tg.MessageMediaDocument{Document: &tg.Document{ID: id, DCID: 2, Size: 5,
			MimeType: "application/pdf", Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "a.pdf"}}}}}
	}
	dir := t.TempDir()
	c := mediaTestConn(doc(1))
	got1, err := c.DownloadMessage(context.Background(), doc(1), dir, 1<<20)
	if err != nil || got1.Cached || filepath.Base(got1.Path) != "11-1-a.pdf" {
		t.Fatalf("первый: %v %+v", err, got1)
	}
	got2, err := c.DownloadMessage(context.Background(), doc(2), dir, 1<<20)
	if err != nil || got2.Cached || got2.Path == got1.Path || downloads != 2 {
		t.Fatalf("другая запись взята из кэша: %v %+v (скачиваний %d)", err, got2, downloads)
	}
	again, err := c.DownloadMessage(context.Background(), doc(1), dir, 1<<20)
	if err != nil || !again.Cached || downloads != 2 {
		t.Fatalf("своя запись не из кэша: %v %+v", err, again)
	}
}

// P1.6: отпечаток ловит правку всего, что задевает спойлер.
func TestSpoilerFingerprintCoversEntities(t *testing.T) {
	base := func(mut func(e []tg.MessageEntityClass)) *tg.Message {
		text := "код: секрет внутри"
		off, n := at(t, text, "секрет")
		ents := []tg.MessageEntityClass{
			&tg.MessageEntitySpoiler{Offset: off, Length: n},
			&tg.MessageEntityTextURL{Offset: off, Length: n, URL: "https://a.example"},
			&tg.MessageEntityMentionName{Offset: off, Length: 2, UserID: 1},
			&tg.MessageEntityCustomEmoji{Offset: off, Length: 2, DocumentID: 10},
			&tg.MessageEntityPre{Offset: off, Length: n, Language: "go"},
			&tg.MessageEntityDiffReplace{Offset: off, Length: n, OldText: "старое"},
			&tg.MessageEntityBold{Offset: 0, Length: 3}, // вне спойлера
		}
		if mut != nil {
			mut(ents)
		}
		return &tg.Message{Message: text, Entities: ents}
	}
	fp := SpoilerFingerprint(base(nil))
	for name, mut := range map[string]func([]tg.MessageEntityClass){
		"url":      func(e []tg.MessageEntityClass) { e[1].(*tg.MessageEntityTextURL).URL = "https://b.example" },
		"mention":  func(e []tg.MessageEntityClass) { e[2].(*tg.MessageEntityMentionName).UserID = 2 },
		"emoji":    func(e []tg.MessageEntityClass) { e[3].(*tg.MessageEntityCustomEmoji).DocumentID = 11 },
		"language": func(e []tg.MessageEntityClass) { e[4].(*tg.MessageEntityPre).Language = "py" },
		"diff":     func(e []tg.MessageEntityClass) { e[5].(*tg.MessageEntityDiffReplace).OldText = "иное" },
	} {
		if SpoilerFingerprint(base(mut)) == fp {
			t.Fatalf("%s: правка не меняет отпечаток", name)
		}
	}
	if SpoilerFingerprint(base(func(e []tg.MessageEntityClass) { e[6].(*tg.MessageEntityBold).Length = 2 })) != fp {
		t.Fatal("сущность вне спойлера меняет отпечаток")
	}
	// превью ссылки под спойлером: адрес и файл
	wp := SpoilerFingerprint(webpageMsg(t, "https://secret.example/plan", 5))
	if wp == SpoilerFingerprint(webpageMsg(t, "https://secret.example/plan", 6)) {
		t.Fatal("другой файл превью — тот же отпечаток")
	}
	m := webpageMsg(t, "https://secret.example/plan", 5)
	m.Media.(*tg.MessageMediaWebPage).Webpage.(*tg.WebPage).URL = "https://other.example"
	if wp == SpoilerFingerprint(m) {
		t.Fatal("другой адрес превью — тот же отпечаток")
	}
	// rich: атрибуты узлов под спойлером
	rich := func(url string, uid int64) *tg.Message {
		return richMsg(&tg.TextSpoiler{Text: &tg.TextConcat{Texts: []tg.RichTextClass{
			&tg.TextURL{Text: &tg.TextPlain{Text: "ссылка"}, URL: url},
			&tg.TextMentionName{Text: &tg.TextPlain{Text: "кто"}, UserID: uid}}}})
	}
	rf := SpoilerFingerprint(rich("https://a", 1))
	if rf != SpoilerFingerprint(rich("https://a", 1)) || rf == SpoilerFingerprint(rich("https://b", 1)) || rf == SpoilerFingerprint(rich("https://a", 2)) {
		t.Fatal("rich: атрибуты под спойлером")
	}
	wrapped := func(url string) *tg.Message {
		return richMsg(&tg.TextURL{Text: &tg.TextSpoiler{Text: &tg.TextPlain{Text: "x"}}, URL: url})
	}
	if SpoilerFingerprint(wrapped("https://a")) == SpoilerFingerprint(wrapped("https://b")) {
		t.Fatal("rich: адрес ссылки со спойлером внутри")
	}
}

// P2.1: сущности вне спойлеров сохраняются, смещения — по новому тексту.
func TestMaskTWEKeepsEntities(t *testing.T) {
	text := "😀 жир тайна ссылка тайна2 конец"
	jo, jn := at(t, text, "жир")
	lo, ln := at(t, text, "ссылка")
	ko, kn := at(t, text, "конец")
	in := tg.TextWithEntities{Text: text, Entities: []tg.MessageEntityClass{
		&tg.MessageEntityBold{Offset: jo, Length: jn},
		spoilerOn(t, text, "тайна "),
		&tg.MessageEntityTextURL{Offset: lo, Length: ln, URL: "https://ok"},
		spoilerOn(t, text, "тайна2"),
		&tg.MessageEntityItalic{Offset: ko, Length: kn},
		&tg.MessageEntityCode{Offset: lo, Length: 10}, // задевает второй спойлер — долой
	}}
	out := maskTWE(in)
	if out.Text != "😀 жир "+SpoilerMask+"ссылка "+SpoilerMask+" конец" {
		t.Fatalf("текст: %q", out.Text)
	}
	if len(out.Entities) != 3 {
		t.Fatalf("сущности: %#v", out.Entities)
	}
	for _, e := range out.Entities {
		got := utf16Slice(out.Text, e.GetOffset(), e.GetLength())
		want := map[string]string{"*tg.MessageEntityBold": "жир", "*tg.MessageEntityTextURL": "ссылка", "*tg.MessageEntityItalic": "конец"}
		if w := want[typeOf(e)]; got != w {
			t.Fatalf("%s: %q, ждали %q", typeOf(e), got, w)
		}
	}
	// исходные не тронуты
	if in.Entities[2].GetOffset() != lo {
		t.Fatal("исходная сущность сдвинута")
	}
}

func typeOf(v any) string { return fmt.Sprintf("%T", v) }

// P1.5 (R2): апдейт расшифровки из другого чата с тем же MsgID и апдейт с чужим
// TranscriptionID игнорируются; принимается только совпавший по Peer и TranscriptionID.
func TestTranscribeIgnoresOtherPeerAndTranscriptionID(t *testing.T) {
	hub := newUpdateHub()
	c := &Conn{
		Client: &telegram.Client{},
		Peers:  &PeerCache{data: newPeerData()},
		hub:    hub,
	}
	c.API = tg.NewClient(historySinceInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
		if _, ok := in.(*tg.MessagesTranscribeAudioRequest); !ok {
			return fmt.Errorf("unexpected RPC %T", in)
		}
		go func() {
			time.Sleep(15 * time.Millisecond)
			// чужой чат, тот же MsgID и даже тот же TranscriptionID
			hub.transcribed(&tg.UpdateTranscribedAudio{
				Peer: &tg.PeerChannel{ChannelID: 222}, MsgID: 5, TranscriptionID: 1001, Pending: false, Text: "чужой чат",
			})
			// свой чат, но другой TranscriptionID
			hub.transcribed(&tg.UpdateTranscribedAudio{
				Peer: &tg.PeerChannel{ChannelID: 111}, MsgID: 5, TranscriptionID: 9999, Pending: false, Text: "чужой id",
			})
			// свой чат и свой TranscriptionID
			hub.transcribed(&tg.UpdateTranscribedAudio{
				Peer: &tg.PeerChannel{ChannelID: 111}, MsgID: 5, TranscriptionID: 1001, Pending: false, Text: "свой текст",
			})
		}()
		*out.(*tg.MessagesTranscribedAudio) = tg.MessagesTranscribedAudio{
			Pending: true, TranscriptionID: 1001, Text: "начало",
		}
		return nil
	}))
	target := Target{Kind: "channel", ID: 111, Input: &tg.InputPeerChannel{ChannelID: 111}}
	got, err := c.Transcribe(context.Background(), target, 5, 2*time.Second, nil)
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if got.Status != "done" || got.Text != "свой текст" {
		t.Fatalf("получили %+v, ждали 'свой текст'", got)
	}
}

// P1.5 (R2): если сообщение получило спойлер во время локальной расшифровки
// или во время ожидания ответа Telegram, результат (включая transcript_partial)
// не выдаётся и не кэшируется.
func TestAttachTranscriptsRechecksAfterLocalAndBeforePartial(t *testing.T) {
	stubMediaDownloadHooks(t,
		func(_ context.Context, _ *tg.Client, _ tg.InputFileLocationClass, w io.Writer) error {
			_, err := w.Write([]byte("ogg"))
			return err
		},
		func(context.Context, *telegram.Client, int) (telegram.CloseInvoker, error) {
			return &fakeCloseInvoker{}, nil
		})
	makeVoice := func(spoiler bool) *tg.Message {
		return &tg.Message{ID: 5, PeerID: &tg.PeerUser{UserID: 42}, Media: &tg.MessageMediaDocument{Spoiler: spoiler,
			Document: &tg.Document{ID: 77, DCID: 2, Size: 3, MimeType: "audio/ogg",
				Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: true, Duration: 3}}}}}
	}
	target := Target{Kind: "user", ID: 42, Input: &tg.InputPeerUser{UserID: 42}}

	// Сценарий 1: во время локальной расшифровки сообщение получило спойлер —
	// при переходе к Telegram RPC не вызывается, статус spoiler_hidden, кэш пуст.
	t.Run("changed_during_local", func(t *testing.T) {
		var mu sync.Mutex
		spoilerNow := false
		tgCalls := 0
		c := &Conn{Client: &telegram.Client{}, Peers: &PeerCache{data: newPeerData()}, hub: newUpdateHub()}
		c.API = tg.NewClient(historySinceInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
			switch in.(type) {
			case *tg.MessagesGetMessagesRequest:
				mu.Lock()
				sp := spoilerNow
				mu.Unlock()
				out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{
					Messages: []tg.MessageClass{makeVoice(sp)},
					Users:    []tg.UserClass{&tg.User{ID: 42}},
				}
				return nil
			case *tg.MessagesTranscribeAudioRequest:
				tgCalls++
				*out.(*tg.MessagesTranscribedAudio) = tg.MessagesTranscribedAudio{Pending: false, Text: "утечка"}
				return nil
			}
			return fmt.Errorf("unexpected RPC %T", in)
		}))
		cache := TranscriptCache{Dir: t.TempDir()}
		msg := omap.New().Set("id", 5).Set("media", "voice")
		o := STT{
			Dir:      t.TempDir(),
			MaxBytes: 1 << 20,
			Local: func(context.Context, string) (LocalResult, error) {
				mu.Lock()
				spoilerNow = true // за время локальной расшифровки добавили спойлер
				mu.Unlock()
				return LocalResult{Done: false, Language: "en"}, nil
			},
		}
		c.AttachTranscripts(context.Background(), target, []*omap.Map{msg}, cache, 5, o, nil)
		if v, _ := msg.Get("transcript_status"); v != "spoiler_hidden" {
			t.Fatalf("ожидали spoiler_hidden, получили: %s", js(msg))
		}
		if tgCalls != 0 {
			t.Fatalf("MessagesTranscribeAudio вызван %d раз, ждали 0", tgCalls)
		}
		if strings.Contains(js(msg), "утечка") {
			t.Fatalf("утечка текста: %s", js(msg))
		}
		if _, ok := cache.Get(TranscriptKey(target.MarkedID(), makeVoice(false))); ok {
			t.Fatal("спойлер попал в кэш")
		}
	})

	// Сценарий 2: во время ожидания pending-расшифровки Telegram сообщение
	// получило спойлер — финальная проверка перед выдачей transcript_partial
	// блокирует возврат обрезка.
	t.Run("changed_before_partial", func(t *testing.T) {
		var mu sync.Mutex
		spoilerNow := false
		c := &Conn{Client: &telegram.Client{}, Peers: &PeerCache{data: newPeerData()}, hub: newUpdateHub()}
		c.API = tg.NewClient(historySinceInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
			switch in.(type) {
			case *tg.MessagesGetMessagesRequest:
				mu.Lock()
				sp := spoilerNow
				mu.Unlock()
				out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{
					Messages: []tg.MessageClass{makeVoice(sp)},
					Users:    []tg.UserClass{&tg.User{ID: 42}},
				}
				return nil
			case *tg.MessagesTranscribeAudioRequest:
				mu.Lock()
				spoilerNow = true // после получения pending сообщение стало спойлерным
				mu.Unlock()
				*out.(*tg.MessagesTranscribedAudio) = tg.MessagesTranscribedAudio{Pending: true, TranscriptionID: 55, Text: "секретный обрезок"}
				return nil
			}
			return fmt.Errorf("unexpected RPC %T", in)
		}))
		key := TranscriptKey(target.MarkedID(), makeVoice(false))
		verify := func() error {
			m, _, err := c.Message(context.Background(), target, 5)
			if err != nil {
				return err
			}
			cur := m.(*tg.Message)
			if TranscriptKey(target.MarkedID(), cur) != key {
				return fmt.Errorf("changed")
			}
			_, err = CheckSpoiler(cur, nil)
			return err
		}
		// таймаут 50ms < min-wait 100ms, поэтому повторный RPC не успевает
		// и проверяется именно финальная сверка перед возвратом Partial
		got, err := c.Transcribe(context.Background(), target, 5, 50*time.Millisecond, verify)
		var sd *SpoilerDenied
		if !errors.As(err, &sd) {
			t.Fatalf("ожидали *SpoilerDenied, получили err=%v got=%+v", err, got)
		}
		if got.Partial != "" || got.Text != "" {
			t.Fatalf("утечка partial/text: %+v", got)
		}
	})
}
