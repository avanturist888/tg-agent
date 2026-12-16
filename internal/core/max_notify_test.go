package core

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"tgagent/internal/config"
	"tgagent/internal/maxc"
)

func maxNotifyTestEnv(t *testing.T, mode string) (*config.Settings, func() []map[string]any, chan map[string]any) {
	t.Helper()
	s, _ := maxEnv(t)
	s.BotToken = "test-token"
	s.ApprovalChatID = 4242
	s.MaxNotify = mode
	maxNotifyResetSeen()
	t.Cleanup(maxNotifyResetSeen)

	maxRT.Lock()
	maxRT.chats = map[int64]maxc.Chat{
		700: {ID: 700, Type: "DIALOG", Title: "Коды подтверждения"},
		701: {ID: 701, Type: "DIALOG", Title: "Тихий", DontDisturbUntil: -1},
		702: {ID: 702, Type: "CHANNEL", Title: "Новости"},
		703: {ID: 703, Type: "CHAT", Title: "Рабочий <чат>"},
	}
	maxRT.names = map[int64]string{
		100: "Владелец",
		5:   "Аня & Co",
		9:   "Сервис",
	}
	maxRT.Unlock()
	t.Cleanup(func() {
		maxRT.Lock()
		maxRT.chats = nil
		maxRT.Unlock()
	})

	var mu sync.Mutex
	var sent []map[string]any
	ch := make(chan map[string]any, 16)
	oldBot := botCall
	botCall = func(_ context.Context, _ *config.Settings, method string, payload any, _ any) error {
		if method != "sendMessage" {
			return nil
		}
		m, _ := payload.(map[string]any)
		mu.Lock()
		sent = append(sent, m)
		mu.Unlock()
		select {
		case ch <- m:
		default:
		}
		return nil
	}
	t.Cleanup(func() { botCall = oldBot })

	getSent := func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return append([]map[string]any(nil), sent...)
	}
	return s, getSent, ch
}

func TestMaxForwardNotifyDialogAndHTML(t *testing.T) {
	s, getSent, ch := maxNotifyTestEnv(t, "on")
	// 700 («Коды подтверждения») НЕ в белом списке s.Chats — всё равно пересылается через maxOnEvent
	loader := func() (*config.Settings, error) { return s, nil }
	maxOnEvent(context.Background(), loader, maxc.Event{
		Kind:   maxc.EventNew,
		ChatID: 700,
		Message: &maxc.Message{
			ID:     101,
			Sender: 9,
			Text:   "Код <1234> & вход",
		},
	})

	select {
	case msg := <-ch:
		if msg["chat_id"] != int64(4242) || msg["parse_mode"] != "HTML" {
			t.Fatalf("неверные параметры sendMessage: %+v", msg)
		}
		want := "💬 <b>MAX · Коды подтверждения</b>\nКод &lt;1234&gt; &amp; вход"
		if msg["text"] != want {
			t.Fatalf("текст:\n%s\nждали:\n%s", msg["text"], want)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("уведомление из maxOnEvent не пришло")
	}

	if got := getSent(); len(got) != 1 {
		t.Fatalf("ожидали 1 отправку, получили %d", len(got))
	}
}

func TestMaxForwardNotifyFilters(t *testing.T) {
	s, getSent, _ := maxNotifyTestEnv(t, "dialogs")

	// Замьюченный диалог — пропускается
	maxForwardNotify(s, maxc.Event{
		Kind:    maxc.EventNew,
		ChatID:  701,
		Message: &maxc.Message{ID: 201, Sender: 5, Text: "тихо"},
	})
	// Канал — пропускается
	maxForwardNotify(s, maxc.Event{
		Kind:    maxc.EventNew,
		ChatID:  702,
		Message: &maxc.Message{ID: 202, Sender: 5, Text: "новость"},
	})
	// Группа в режиме dialogs — пропускается
	maxForwardNotify(s, maxc.Event{
		Kind:    maxc.EventNew,
		ChatID:  703,
		Message: &maxc.Message{ID: 203, Sender: 5, Text: "привет группе"},
	})
	// Своё исходящее — пропускается
	maxForwardNotify(s, maxc.Event{
		Kind:    maxc.EventNew,
		ChatID:  700,
		Message: &maxc.Message{ID: 204, Sender: 100, Text: "я написал"},
	})
	// Избранное (SavedChat) — пропускается
	maxForwardNotify(s, maxc.Event{
		Kind:    maxc.EventNew,
		ChatID:  maxc.SavedChat,
		Message: &maxc.Message{ID: 205, Sender: 5, Text: "в избранное"},
	})
	// Удалённое — пропускается
	maxForwardNotify(s, maxc.Event{
		Kind:    maxc.EventNew,
		ChatID:  700,
		Message: &maxc.Message{ID: 206, Sender: 5, Text: "стерто", Status: "REMOVED"},
	})
	// Пустое — пропускается
	maxForwardNotify(s, maxc.Event{
		Kind:    maxc.EventNew,
		ChatID:  700,
		Message: &maxc.Message{ID: 207, Sender: 5, Text: "   "},
	})

	if got := getSent(); len(got) != 0 {
		t.Fatalf("ничего не должно было уйти, ушло: %+v", got)
	}
}

func TestMaxForwardNotifyGroupModeAll(t *testing.T) {
	s, getSent, _ := maxNotifyTestEnv(t, "all")

	// Группа в режиме all — пересылается с названием группы и отправителем
	maxForwardNotify(s, maxc.Event{
		Kind:    maxc.EventNew,
		ChatID:  703,
		Message: &maxc.Message{ID: 301, Sender: 5, Text: "собрание в 15:00"},
	})
	// Канал в режиме all всё равно пропускается
	maxForwardNotify(s, maxc.Event{
		Kind:    maxc.EventNew,
		ChatID:  702,
		Message: &maxc.Message{ID: 302, Sender: 5, Text: "канал"},
	})

	got := getSent()
	if len(got) != 1 {
		t.Fatalf("ждали 1 отправку, получили %d: %+v", len(got), got)
	}
	want := "💬 <b>MAX · Рабочий &lt;чат&gt;</b> — Аня &amp; Co\nсобрание в 15:00"
	if got[0]["text"] != want {
		t.Fatalf("текст:\n%s\nждали:\n%s", got[0]["text"], want)
	}
}

func TestMaxForwardNotifyDedupAndAttachments(t *testing.T) {
	s, getSent, _ := maxNotifyTestEnv(t, "on")

	// Дубликат (chatID, msgID) не шлётся дважды
	ev := maxc.Event{
		Kind:    maxc.EventNew,
		ChatID:  700,
		Message: &maxc.Message{ID: 401, Sender: 9, Text: "раз"},
	}
	maxForwardNotify(s, ev)
	maxForwardNotify(s, ev)

	// Сообщение только с вложением (без текста) → теги [photo] [voice]
	maxForwardNotify(s, maxc.Event{
		Kind:   maxc.EventNew,
		ChatID: 700,
		Message: &maxc.Message{
			ID:     402,
			Sender: 9,
			Attaches: []map[string]any{
				{"_type": "PHOTO"},
				{"_type": "AUDIO"},
			},
		},
	})

	// Новый диалог без записи в maxRT.chats (Type == "") → имя из maxRT.names[Sender]
	maxForwardNotify(s, maxc.Event{
		Kind:    maxc.EventNew,
		ChatID:  999,
		Message: &maxc.Message{ID: 403, Sender: 5, Text: "привет"},
	})

	got := getSent()
	if len(got) != 3 {
		t.Fatalf("ждали 3 отправки, получили %d: %+v", len(got), got)
	}
	if want := "💬 <b>MAX · Коды подтверждения</b>\n[photo] [voice]"; got[1]["text"] != want {
		t.Fatalf("вложения:\n%s\nждали:\n%s", got[1]["text"], want)
	}
	if want := "💬 <b>MAX · Аня &amp; Co</b>\nпривет"; got[2]["text"] != want {
		t.Fatalf("новый диалог:\n%s\nждали:\n%s", got[2]["text"], want)
	}
}

func TestMaxForwardNotifyErrorDoesNotLogText(t *testing.T) {
	s, _, _ := maxNotifyTestEnv(t, "on")
	botCall = func(_ context.Context, _ *config.Settings, _ string, _ any, _ any) error {
		return errors.New("telegram timeout")
	}

	secretCode := "SUPER-SECRET-998877"
	maxForwardNotify(s, maxc.Event{
		Kind:    maxc.EventNew,
		ChatID:  700,
		Message: &maxc.Message{ID: 501, Sender: 9, Text: secretCode},
	})

	raw, err := os.ReadFile(s.AuditPath())
	if err != nil {
		t.Fatalf("чтение аудита: %v", err)
	}
	auditText := string(raw)
	if !strings.Contains(auditText, `"max_notify_failed"`) {
		t.Fatalf("ожидали событие max_notify_failed в аудите:\n%s", auditText)
	}
	if strings.Contains(auditText, secretCode) {
		t.Fatalf("текст сообщения попал в аудит:\n%s", auditText)
	}
}
