package tgc

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"

	"tgagent/internal/omap"
)

// at — интервал подстроки sub в text в единицах UTF-16 (как у Telegram).
func at(t *testing.T, text, sub string) (int, int) {
	t.Helper()
	i := strings.Index(text, sub)
	if i < 0 {
		t.Fatalf("%q нет в %q", sub, text)
	}
	return len(utf16.Encode([]rune(text[:i]))), len(utf16.Encode([]rune(sub)))
}

func spoilerOn(t *testing.T, text, sub string) *tg.MessageEntitySpoiler {
	off, n := at(t, text, sub)
	return &tg.MessageEntitySpoiler{Offset: off, Length: n}
}

func TestMaskTextSpoilersUTF16(t *testing.T) {
	text := "Привет 😀 тайна 🎉 конец"
	masked, ranges, hidden := MaskTextSpoilers(text, []tg.MessageEntityClass{spoilerOn(t, text, "тайна 🎉")})
	if !hidden || masked != "Привет 😀 "+SpoilerMask+" конец" || len(ranges) != 1 {
		t.Fatalf("маска: %q %v %v", masked, ranges, hidden)
	}
	// граница посреди суррогатной пары — символ прячется целиком
	off, _ := at(t, text, "😀")
	masked, _, _ = MaskTextSpoilers(text, []tg.MessageEntityClass{&tg.MessageEntitySpoiler{Offset: off + 1, Length: 1}})
	if strings.Contains(masked, "😀") || strings.ContainsRune(masked, utf8.RuneError) || masked != "Привет "+SpoilerMask+" тайна 🎉 конец" {
		t.Fatalf("суррогатная пара: %q", masked)
	}
	// пересекающиеся и смежные сливаются, выходящие за текст — зажимаются, пустые и неверные — мимо
	a, b := at(t, text, "Привет")
	masked, ranges, _ = MaskTextSpoilers(text, []tg.MessageEntityClass{
		&tg.MessageEntitySpoiler{Offset: a, Length: b},
		&tg.MessageEntitySpoiler{Offset: b, Length: 3},
		&tg.MessageEntitySpoiler{Offset: 2, Length: 2},
		&tg.MessageEntitySpoiler{Offset: 5, Length: 0},
		&tg.MessageEntitySpoiler{Offset: 1000, Length: 5},
		&tg.MessageEntitySpoiler{Offset: -3, Length: -1},
	})
	if len(ranges) != 1 || ranges[0] != [2]int{0, b + 3} {
		t.Fatalf("слияние: %v", ranges)
	}
	if !strings.HasPrefix(masked, SpoilerMask) || strings.Contains(masked, "Привет") {
		t.Fatalf("слитая маска: %q", masked)
	}
	end := len(utf16.Encode([]rune(text)))
	masked, _, _ = MaskTextSpoilers(text, []tg.MessageEntityClass{&tg.MessageEntitySpoiler{Offset: end - 5, Length: 100}})
	if !strings.HasSuffix(masked, SpoilerMask) || strings.Contains(masked, "конец") {
		t.Fatalf("за краем: %q", masked)
	}
	if out, _, hidden := MaskTextSpoilers("просто", []tg.MessageEntityClass{&tg.MessageEntityBold{Offset: 0, Length: 3}}); hidden || out != "просто" {
		t.Fatalf("без спойлера: %q", out)
	}
}

func spoilerMsg(t *testing.T) *tg.Message {
	text := "Привет @alice, ответ: Цезарь @bob 😀 и всё"
	ao, al := at(t, text, "@alice")
	bo, bl := at(t, text, "@bob")
	eo, el := at(t, text, "😀")
	return &tg.Message{ID: 7, PeerID: &tg.PeerUser{UserID: 42}, FromID: &tg.PeerUser{UserID: 42}, Date: 100, Message: text,
		Entities: []tg.MessageEntityClass{
			&tg.MessageEntityMention{Offset: ao, Length: al},
			spoilerOn(t, text, "Цезарь @bob 😀"),
			&tg.MessageEntityMention{Offset: bo, Length: bl},
			&tg.MessageEntityMentionName{Offset: bo, Length: bl, UserID: 99},
			&tg.MessageEntityCustomEmoji{Offset: eo, Length: el, DocumentID: 555},
		}}
}

func js(m *omap.Map) string { return omap.Pretty(m) }

func testConn() *Conn { return &Conn{Peers: &PeerCache{data: newPeerData()}} }

func testBatch() *Batch {
	return &Batch{Users: map[int64]*tg.User{42: {ID: 42, FirstName: "Аня"}, 99: {ID: 99, FirstName: "Боб"}}, Chats: map[int64]tg.ChatClass{}}
}

func TestSerializeHidesTextSpoiler(t *testing.T) {
	c, b, m := testConn(), testBatch(), spoilerMsg(t)
	out := c.Serialize(m, b) // по умолчанию — скрыто
	text, _ := out.Get("text")
	if text != "Привет @alice, ответ: "+SpoilerMask+" и всё" {
		t.Fatalf("text: %q", text)
	}
	if v, _ := out.Get("spoiler_hidden"); v != true {
		t.Fatal("нет spoiler_hidden")
	}
	ms, _ := out.Get("mentions")
	list, _ := ms.([]*omap.Map)
	if len(list) != 1 {
		t.Fatalf("упоминания из спойлера утекли: %v", ms)
	}
	if u, _ := list[0].Get("username"); u != "alice" {
		t.Fatalf("упоминание вне спойлера: %v", u)
	}
	if ce, ok := out.Get("custom_emojis"); ok {
		t.Fatalf("кастомный эмодзи из спойлера утёк: %v", ce)
	}
	if strings.Contains(js(out), "Цезарь") || strings.Contains(js(out), "bob") {
		t.Fatalf("утечка: %s", js(out))
	}
	// исходное сообщение не тронуто
	if len(m.Entities) != 5 || !strings.Contains(m.Message, "Цезарь") {
		t.Fatal("hideSpoilers поменял исходное сообщение")
	}

	// владелец открыл — всё как есть
	open := c.SerializeWithSpoilers(m, b, func(tg.MessageClass) bool { return true })
	if text, _ := open.Get("text"); text != m.Message {
		t.Fatalf("открытый text: %q", text)
	}
	if v, _ := open.Get("spoiler_revealed"); v != true {
		t.Fatal("нет spoiler_revealed")
	}
	if _, ok := open.Get("spoiler_hidden"); ok {
		t.Fatal("spoiler_hidden у открытого")
	}
	ms, _ = open.Get("mentions")
	if list, _ := ms.([]*omap.Map); len(list) != 3 {
		t.Fatalf("открытые упоминания: %v", ms)
	}
	if _, ok := open.Get("custom_emojis"); !ok {
		t.Fatal("открытый кастомный эмодзи")
	}
	// allow отказал — скрыто
	if v, _ := c.SerializeWithSpoilers(m, b, func(tg.MessageClass) bool { return false }).Get("spoiler_hidden"); v != true {
		t.Fatal("allow=false не скрыл")
	}
	// без спойлеров — без пометок
	plain := c.Serialize(&tg.Message{ID: 8, PeerID: &tg.PeerUser{UserID: 42}, Message: "обычный"}, b)
	if _, ok := plain.Get("spoiler_hidden"); ok {
		t.Fatal("пометка у обычного")
	}
}

func TestSerializeHidesPollAndTodo(t *testing.T) {
	c, b := testConn(), testBatch()
	q := "Кто убийца? Дворецкий"
	ans := "Садовник"
	sol := "Ответ: Дворецкий"
	poll := &tg.MessageMediaPoll{Poll: tg.Poll{
		Question: tg.TextWithEntities{Text: q, Entities: []tg.MessageEntityClass{spoilerOn(t, q, "Дворецкий")}},
		Answers: []tg.PollAnswerClass{
			&tg.PollAnswer{Text: tg.TextWithEntities{Text: ans, Entities: []tg.MessageEntityClass{spoilerOn(t, ans, ans)}}, Option: []byte{0}},
			&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Никто"}, Option: []byte{1}},
		}}}
	poll.Results.SetSolution(sol)
	poll.Results.SetSolutionEntities([]tg.MessageEntityClass{spoilerOn(t, sol, "Дворецкий")})
	m := &tg.Message{ID: 9, PeerID: &tg.PeerUser{UserID: 42}, Media: poll}
	if !HasSpoilers(m) {
		t.Fatal("спойлер в опросе не найден")
	}
	out := c.Serialize(m, b)
	s := js(out)
	if strings.Contains(s, "Дворецкий") || strings.Contains(s, "Садовник") || !strings.Contains(s, "Никто") || !strings.Contains(s, SpoilerMask) {
		t.Fatalf("опрос: %s", s)
	}
	if !strings.Contains(poll.Poll.Question.Text, "Дворецкий") || poll.Poll.Answers[0].(*tg.PollAnswer).Text.Text != ans {
		t.Fatal("опрос исходного сообщения изменён")
	}
	if open := js(c.SerializeWithSpoilers(m, b, func(tg.MessageClass) bool { return true })); !strings.Contains(open, "Садовник") {
		t.Fatalf("открытый опрос: %s", open)
	}

	title, item := "Список: сюрприз", "Купить торт"
	todo := &tg.MessageMediaToDo{Todo: tg.TodoList{
		Title: tg.TextWithEntities{Text: title, Entities: []tg.MessageEntityClass{spoilerOn(t, title, "сюрприз")}},
		List: []tg.TodoItem{
			{ID: 1, Title: tg.TextWithEntities{Text: item, Entities: []tg.MessageEntityClass{
				spoilerOn(t, item, "торт"),
				&tg.MessageEntityTextURL{Offset: 7, Length: 4, URL: "https://example.com/торт"},    // в спойлере — долой
				&tg.MessageEntityTextURL{Offset: 0, Length: 6, URL: "https://example.com/shop"}}}}, // вне — остаётся
			{ID: 2, Title: tg.TextWithEntities{Text: "Позвать гостей"}},
		}}}
	tm := &tg.Message{ID: 10, PeerID: &tg.PeerUser{UserID: 42}, Media: todo}
	if !HasSpoilers(tm) {
		t.Fatal("спойлер в чеклисте не найден")
	}
	s = js(c.Serialize(tm, b))
	if strings.Contains(s, "сюрприз") || strings.Contains(s, "торт") || !strings.Contains(s, "Позвать гостей") ||
		!strings.Contains(s, "example.com/shop") {
		t.Fatalf("чеклист: %s", s)
	}
	if !SearchVisible(tm, "позвать") || SearchVisible(tm, "торт") || SearchVisible(m, "дворецкий") || !SearchVisible(m, "кто никто") {
		t.Fatal("видимый текст для поиска")
	}
}

func TestSerializeHidesMediaSpoiler(t *testing.T) {
	c, b := testConn(), testBatch()
	doc := &tg.MessageMediaDocument{Spoiler: true, Document: &tg.Document{ID: 5, Size: 10, MimeType: "application/pdf",
		Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "тайна.pdf"}}}}
	m := &tg.Message{ID: 11, PeerID: &tg.PeerUser{UserID: 42}, Message: "смотри", Media: doc}
	if !HasMediaSpoiler(m) || !HasSpoilers(m) {
		t.Fatal("медиа-спойлер не найден")
	}
	out := c.Serialize(m, b)
	if strings.Contains(js(out), "тайна") {
		t.Fatalf("имя файла утекло: %s", js(out))
	}
	if v, _ := out.Get("media_spoiler"); v != true {
		t.Fatal("нет media_spoiler")
	}
	if v, _ := out.Get("media"); v != "document" {
		t.Fatalf("media: %v", v)
	}
	if text, _ := out.Get("text"); text != "смотри" {
		t.Fatalf("подпись без спойлера: %v", text)
	}
	open := c.SerializeWithSpoilers(m, b, func(tg.MessageClass) bool { return true })
	if !strings.Contains(js(open), "тайна.pdf") {
		t.Fatalf("открытое медиа: %s", js(open))
	}
	if v, _ := open.Get("media_spoiler"); v != true {
		t.Fatal("открытое без media_spoiler")
	}
	photo := &tg.Message{ID: 12, PeerID: &tg.PeerUser{UserID: 42}, Media: &tg.MessageMediaPhoto{Spoiler: true, Photo: &tg.Photo{ID: 6}}}
	if !HasMediaSpoiler(photo) {
		t.Fatal("фото под спойлером")
	}
	if HasMediaSpoiler(&tg.Message{Media: &tg.MessageMediaPhoto{Photo: &tg.Photo{ID: 6}}}) {
		t.Fatal("обычное фото — спойлер")
	}
}

func TestSerializeHidesRichSpoiler(t *testing.T) {
	c, b := testConn(), testBatch()
	m := &tg.Message{ID: 13, PeerID: &tg.PeerUser{UserID: 42}}
	m.SetRichMessage(tg.RichMessage{Blocks: []tg.PageBlockClass{&tg.PageBlockParagraph{Text: &tg.TextConcat{Texts: []tg.RichTextClass{
		&tg.TextPlain{Text: "видно "},
		// подложенная «закрывающая метка» не выводит хвост из-под маски
		&tg.TextSpoiler{Text: &tg.TextConcat{Texts: []tg.RichTextClass{
			&tg.TextPlain{Text: "тайнаутечка "},
			&tg.TextMentionName{Text: &tg.TextPlain{Text: "Боб"}, UserID: 99},
			&tg.TextCustomEmoji{DocumentID: 777, Alt: "🤫"},
		}}},
		&tg.TextPlain{Text: " конец"},
	}}}}})
	if !HasSpoilers(m) {
		t.Fatal("rich-спойлер не найден")
	}
	out := c.Serialize(m, b)
	text, _ := out.Get("text")
	if text != "видно "+SpoilerMask+" конец" {
		t.Fatalf("rich text: %q", text)
	}
	if s := js(out); strings.Contains(s, "утечка") || strings.Contains(s, "тайна") || strings.Contains(s, "777") || strings.Contains(s, "99") {
		t.Fatalf("rich утечка: %s", s)
	}
	open := c.SerializeWithSpoilers(m, b, func(tg.MessageClass) bool { return true })
	if text, _ := open.Get("text"); !strings.Contains(text.(string), "||тайнаутечка [Боб](tg://user?id=99)🤫||") {
		t.Fatalf("открытый rich: %q", text)
	}
	if MaskMessageText(m) != "видно "+SpoilerMask+" конец" {
		t.Fatalf("MaskMessageText rich: %q", MaskMessageText(m))
	}
}

func TestSpoilerFingerprint(t *testing.T) {
	m := spoilerMsg(t)
	fp := SpoilerFingerprint(m)
	if fp != SpoilerFingerprint(spoilerMsg(t)) || len(fp) != 64 {
		t.Fatalf("отпечаток не детерминирован: %s", fp)
	}
	edited := spoilerMsg(t)
	edited.SetEditDate(200)
	if SpoilerFingerprint(edited) == fp {
		t.Fatal("правка не меняет отпечаток")
	}
	other := spoilerMsg(t)
	other.Message = strings.Replace(other.Message, "Цезарь", "Брут!!", 1)
	if SpoilerFingerprint(other) == fp {
		t.Fatal("другой спойлер — тот же отпечаток")
	}
	p1 := &tg.Message{Media: &tg.MessageMediaPhoto{Spoiler: true, Photo: &tg.Photo{ID: 1}}}
	p2 := &tg.Message{Media: &tg.MessageMediaPhoto{Spoiler: true, Photo: &tg.Photo{ID: 2}}}
	if SpoilerFingerprint(p1) == SpoilerFingerprint(p2) {
		t.Fatal("другое фото под спойлером — тот же отпечаток")
	}
}

func TestRenderSpoilerHTML(t *testing.T) {
	text := "a<b & c> секрет <i>"
	got := RenderSpoilerHTML(text, []tg.MessageEntityClass{spoilerOn(t, text, "секрет <i>")}, 1000)
	if got != "a&lt;b &amp; c&gt; <tg-spoiler>секрет &lt;i&gt;</tg-spoiler>" {
		t.Fatalf("html: %q", got)
	}
	long := strings.Repeat("&", 50) + strings.Repeat("ж", 50)
	ents := []tg.MessageEntityClass{&tg.MessageEntitySpoiler{Offset: 10, Length: 80}}
	for n := 0; n <= 300; n++ {
		h := RenderSpoilerHTML(long, ents, n)
		if utf8.RuneCountInString(h) > n {
			t.Fatalf("предел %d превышен: %d", n, utf8.RuneCountInString(h))
		}
		if strings.Count(h, "<tg-spoiler>") != strings.Count(h, "</tg-spoiler>") {
			t.Fatalf("разорван тег при %d: %q", n, h)
		}
		if i := strings.LastIndex(h, "&"); i >= 0 && !strings.HasPrefix(h[i:], "&amp;") {
			t.Fatalf("разорвана сущность при %d: %q", n, h)
		}
	}
}

// Медиа под спойлером без согласия — отказ до скачивания: ни байта в
// память, ни файла на диск.
func TestMediaSpoilerDeniedBeforeDownload(t *testing.T) {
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
	target := Target{Kind: "user", ID: 42, Input: &tg.InputPeerUser{UserID: 42}}
	photo := &tg.Message{ID: 10, PeerID: &tg.PeerUser{UserID: 42}, Message: "подпись",
		Media: &tg.MessageMediaPhoto{Spoiler: true, Photo: &tg.Photo{ID: 1, DCID: 2,
			Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "x", Size: 5}}}}}
	var sd *SpoilerDenied
	if _, err := mediaTestConn(photo).FetchImage(context.Background(), target, 10, nil); !errors.As(err, &sd) {
		t.Fatalf("FetchImage: %v", err)
	}
	dir := t.TempDir()
	if _, err := mediaTestConn(photo).DownloadFile(context.Background(), target, 10, dir, 1<<20, func(tg.MessageClass) bool { return false }); !errors.As(err, &sd) {
		t.Fatalf("DownloadFile: %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 || downloads != 0 {
		t.Fatalf("скачано до отказа: %d, файлов %d", downloads, len(entries))
	}
	// согласие есть — отдаём
	img, err := mediaTestConn(photo).FetchImage(context.Background(), target, 10, func(tg.MessageClass) bool { return true })
	if err != nil || string(img.Data) != "bytes" || img.SpoilerHidden {
		t.Fatalf("открытое: %v %+v", err, img)
	}
	// текстовый спойлер в подписи обычного фото — подпись с маской
	text := "фото: тайна"
	captioned := &tg.Message{ID: 10, PeerID: &tg.PeerUser{UserID: 42}, Message: text,
		Entities: []tg.MessageEntityClass{spoilerOn(t, text, "тайна")},
		Media:    &tg.MessageMediaPhoto{Photo: &tg.Photo{ID: 1, DCID: 2, Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "x", Size: 5}}}}}
	img, err = mediaTestConn(captioned).FetchImage(context.Background(), target, 10, nil)
	if err != nil || img.Caption != "фото: "+SpoilerMask || !img.SpoilerHidden {
		t.Fatalf("подпись: %v %+v", err, img)
	}
}

func TestAttachTranscriptsSkipsHiddenMediaSpoiler(t *testing.T) {
	cache := TranscriptCache{Dir: t.TempDir()}
	cache.Put("chat:5", Transcript{Status: "done", Text: "тайное", Engine: EngineTelegram})
	msg := omap.New().Set("id", 5).Set("media", "voice").Set("media_spoiler", true).Set("spoiler_hidden", true)
	(&Conn{}).AttachTranscripts(context.Background(), Target{}, []*omap.Map{msg}, cache, 5, STT{}, nil)
	if v, _ := msg.Get("transcript_status"); v != "spoiler_hidden" || strings.Contains(js(msg), "тайное") {
		t.Fatalf("расшифровка под спойлером: %s", js(msg))
	}
}

func TestChatPreviewHidesSpoiler(t *testing.T) {
	text := "пароль: 12345"
	m := &tg.Message{Message: text, Entities: []tg.MessageEntityClass{spoilerOn(t, text, "12345")}}
	if p := chatPreview(m); p != "пароль: "+SpoilerMask {
		t.Fatalf("превью: %q", p)
	}
}
