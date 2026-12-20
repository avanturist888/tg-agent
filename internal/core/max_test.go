package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"tgagent/internal/config"
	"tgagent/internal/maxc"
	"tgagent/internal/omap"
	"tgagent/internal/outbox"
)

// maxEnv — профиль MAX без сети: чаты «Избранное» (0) и группа (-9).
func maxEnv(t *testing.T) (*config.Settings, func() (*config.Settings, error)) {
	t.Helper()
	s := watchEnv(t)
	s.Network = config.NetMAX
	s.Chats = map[string]config.ChatRule{
		"saved": {Alias: "saved", Peer: int64(0), Read: true, Send: true},
		"team":  {Alias: "team", Peer: int64(-9), Read: true, Send: true},
	}
	s.ChatOrder = []string{"saved", "team"}
	maxRT.Lock()
	maxRT.self, maxRT.names = 100, map[int64]string{100: "Я", 5: "Аня"}
	maxRT.Unlock()
	t.Cleanup(func() {
		maxRT.Lock()
		maxRT.self, maxRT.names, maxRT.client = 0, nil, nil
		maxRT.Unlock()
	})
	return s, func() (*config.Settings, error) { return s, nil }
}

func TestMaxFeedsAndChanges(t *testing.T) {
	s, loader := maxEnv(t)
	ev := func(kind maxc.EventKind, chat int64, m *maxc.Message, ids ...int64) maxc.Event {
		return maxc.Event{Kind: kind, ChatID: chat, Message: m, MessageIDs: ids}
	}
	maxOnEvent(context.Background(), loader, ev(maxc.EventNew, -9, &maxc.Message{ID: 1000, Sender: 5}))
	maxOnEvent(context.Background(), loader, ev(maxc.EventNew, -9, &maxc.Message{ID: 1001, Sender: 100})) // своё
	maxOnEvent(context.Background(), loader, ev(maxc.EventNew, -77, &maxc.Message{ID: 5000, Sender: 5}))  // чат не в списке
	if got := FeedLast(s, "team"); got != 1001 {
		t.Fatalf("лента team: %d", got)
	}
	if !isOutgoing("team", 1001) || isOutgoing("team", 1000) {
		t.Fatal("своё сообщение должно быть помечено, чужое — нет")
	}
	if got := idsAfter(s, "team", 0); len(got) != 2 {
		t.Fatalf("в ленте %v", got)
	}
	// в «Избранном» всё от владельца — и оно будит, как в Telegram
	maxOnEvent(context.Background(), loader, ev(maxc.EventNew, 0, &maxc.Message{ID: 2000, Sender: 100}))
	if FeedLast(s, "saved") != 2000 || isOutgoing("saved", 2000) {
		t.Fatal("сообщение владельца в Избранном должно будить подписку")
	}

	// подписка видит правки и удаления уже известных сообщений
	sub := &subscription{Chats: map[string]int{"team": 1001}}
	if err := editSubs(s, func(m map[string]*subscription) bool { m["sess"] = sub; return true }); err != nil {
		t.Fatal(err)
	}
	maxOnEvent(context.Background(), loader, ev(maxc.EventEdit, -9, &maxc.Message{ID: 1000, Status: "EDITED"}))
	maxOnEvent(context.Background(), loader, ev(maxc.EventDelete, -9, nil, 1001))
	subs := loadSubs(s)
	if got := subs["sess"]; got == nil || len(got.Edited["team"]) != 1 || got.Edited["team"][0] != 1000 ||
		len(got.Deleted["team"]) != 1 || got.Deleted["team"][0] != 1001 {
		t.Fatalf("правки и удаления: %+v", got)
	}
}

func TestMaxSerialize(t *testing.T) {
	maxEnv(t)
	m := maxc.Message{ID: 7, Time: 1792666937000, Sender: 5, Text: "", Status: "EDITED", UpdateTime: 1792666999000,
		Attaches: []map[string]any{{"_type": "PHOTO"}, {"_type": "CONTROL", "event": "joined"}},
		Link:     &maxc.Link{Type: "FORWARD", Message: &maxc.Message{ID: 3, Sender: 100, Text: "исходное", Time: 1792666000000}}}
	got := maxSerialize(context.Background(), nil, m)
	want := `{"id":7,"date":"2026-10-22T`
	if s := compact(got); !strings.HasPrefix(s, want) || !strings.Contains(s, `"from":{"id":5,"name":"Аня"}`) ||
		!strings.Contains(s, `"text":"исходное"`) || !strings.Contains(s, `"forwarded_from":{"from":{"id":100,"name":"Я"}`) ||
		!strings.Contains(s, `"media":"photo"`) || !strings.Contains(s, `"service_action":"joined"`) ||
		!strings.Contains(s, `"edited":"`) {
		t.Fatalf("сообщение: %s", s)
	}
	reply := maxSerialize(context.Background(), nil, maxc.Message{ID: 8, Sender: 100, Text: "да",
		Link: &maxc.Link{Type: "REPLY", MessageID: 7, Message: &maxc.Message{ID: 7, Sender: 5, Text: "вопрос"}}})
	if s := compact(reply); !strings.Contains(s, `"reply_to":7`) || !strings.Contains(s, `"reply_to_message":{"id":7`) {
		t.Fatalf("ответ: %s", s)
	}
}

func TestMaxDraftLimits(t *testing.T) {
	s, _ := maxEnv(t)
	s.SendPolicy = "bot_approval"
	if _, err := DraftMessage(context.Background(), s, "team", "x", nil, "", "", nil, false, 5, ""); err == nil {
		t.Fatal("темы в MAX нет")
	}
	text, els := maxText(&outbox.Draft{Text: "**да**", Fmt: "markdown"})
	if text != "да" || len(els) != 1 || els[0].Type != "STRONG" {
		t.Fatalf("markdown: %q %v", text, els)
	}
	if text, els = maxText(&outbox.Draft{Text: "**да**", Fmt: "plain"}); text != "**да**" || els != nil {
		t.Fatalf("plain: %q %v", text, els)
	}
	if _, err := maxReadChat(context.Background(), s, s.Chats["team"], ReadOpts{Topic: 3}, 10); err == nil {
		t.Fatal("тем в MAX нет")
	}
	if _, err := maxReadChat(context.Background(), s, s.Chats["team"], ReadOpts{Search: "x"}, 10); err != ErrNoMax {
		t.Fatalf("поиск без службы: %v", err)
	}
	if _, err := maxReadChat(context.Background(), s, s.Chats["team"], ReadOpts{}, 10); err != ErrNoMax {
		t.Fatalf("без службы: %v", err)
	}
}

func compact(m *omap.Map) string {
	raw, _ := omap.Marshal(m)
	return string(raw)
}

func TestMaxMediaKinds(t *testing.T) {
	for _, tc := range []struct {
		a    maxc.Attach
		kind string
	}{
		{maxc.Attach{"_type": "PHOTO"}, "photo"}, {maxc.Attach{"_type": "AUDIO"}, "voice"},
		{maxc.Attach{"_type": "VIDEO", "videoType": int8(1)}, "video_note"}, {maxc.Attach{"_type": "VIDEO"}, "video"},
		{maxc.Attach{"_type": "FILE"}, "document"}, {maxc.Attach{"_type": "STICKER"}, "sticker"},
	} {
		if got := maxMediaKind(tc.a); got != tc.kind {
			t.Errorf("%v → %s, ждали %s", tc.a, got, tc.kind)
		}
	}
	m := maxc.Message{Attaches: []map[string]any{{"_type": "INLINE_KEYBOARD"}, {"_type": "FILE", "name": "a.pdf", "size": int64(10)}}}
	out := maxSerialize(context.Background(), nil, m)
	if s := compact(out); !strings.Contains(s, `"media":"document"`) || !strings.Contains(s, `"file":{"name":"a.pdf","size":10}`) {
		t.Fatalf("файл: %s", s)
	}
	if !maxIsVoice(maxc.Attach{"_type": "AUDIO"}) || maxIsVoice(maxc.Attach{"_type": "VIDEO"}) {
		t.Fatal("голосовое — AUDIO и кружок")
	}
	for in, want := range map[string]string{"../dir/a<b>.txt": "a_b_.txt", "a:b|c?.txt": "a_b_c_.txt"} {
		if got := safeName(in); got != want {
			t.Fatalf("имя файла %q: %s, ждали %s", in, got, want)
		}
	}
}

func TestMaxMediaAlbum(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/p0":
			_, _ = w.Write([]byte("img-zero"))
		case "/p1":
			_, _ = w.Write([]byte("img-one-longer"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	m := maxc.Message{
		ID: 4242,
		Attaches: []map[string]any{
			{"_type": "INLINE_KEYBOARD"},
			{"_type": "PHOTO", "baseUrl": srv.URL + "/p0"},
			{"_type": "PHOTO", "baseUrl": srv.URL + "/p1"},
			{"_type": "FILE", "name": "hw.pdf", "size": int64(99)},
		},
	}

	out := maxSerialize(context.Background(), nil, m)
	raw := compact(out)
	for _, want := range []string{
		`"media":"photo"`,
		`"media_count":3`,
		`"attachments":[`,
		`{"index":0,"media":"photo"}`,
		`{"index":1,"media":"photo"}`,
		`{"index":2,"media":"document","file":{"name":"hw.pdf","size":99}}`,
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("альбом в maxSerialize: нет %s в %s", want, raw)
		}
	}

	if _, _, err := maxMediaAt(&m, -1); err == nil {
		t.Fatal("отрицательный index должен отказывать")
	}
	if _, _, err := maxMediaAt(&m, 3); err == nil {
		t.Fatal("index == len должен отказывать")
	}

	dir := t.TempDir()
	conn := &maxc.Conn{}
	g0, c0, err := maxDownloadAt(context.Background(), conn, 0, &m, 0, dir, 1<<20)
	if err != nil || c0 != 3 {
		t.Fatalf("index=0: %v count=%d", err, c0)
	}
	g1, c1, err := maxDownloadAt(context.Background(), conn, 0, &m, 1, dir, 1<<20)
	if err != nil || c1 != 3 {
		t.Fatalf("index=1: %v count=%d", err, c1)
	}
	if g0.Path == g1.Path {
		t.Fatalf("фото альбома перезаписали друг друга: %s", g0.Path)
	}
	b0, _ := os.ReadFile(g0.Path)
	b1, _ := os.ReadFile(g1.Path)
	if string(b0) != "img-zero" || string(b1) != "img-one-longer" {
		t.Fatalf("содержимое файлов: %q vs %q", string(b0), string(b1))
	}
	// Повторный вызов берёт кэш без повторного скачивания.
	g1b, _, err := maxDownloadAt(context.Background(), conn, 0, &m, 1, dir, 1<<20)
	if err != nil || !g1b.Cached || g1b.Path != g1.Path {
		t.Fatalf("кэш index=1: %+v %v", g1b, err)
	}

	// Коллизия имён: файл "1-hw.pdf" на index=0 и "hw.pdf" на index=1 не должны совпадать по пути.
	mCol := maxc.Message{
		ID: 42,
		Attaches: []map[string]any{
			{"_type": "PHOTO", "baseUrl": srv.URL + "/p0"},
			{"_type": "PHOTO", "baseUrl": srv.URL + "/p1"},
		},
	}
	cDir := t.TempDir()
	a0, _, err := maxDownloadAt(context.Background(), conn, 0, &mCol, 0, cDir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	a1, _, err := maxDownloadAt(context.Background(), conn, 0, &mCol, 1, cDir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(a1.Path, "42.1-photo-42.jpg") || a0.Path == a1.Path {
		t.Fatalf("ожидали разделитель 42.1-..., получили a0=%s a1=%s", a0.Path, a1.Path)
	}
}
