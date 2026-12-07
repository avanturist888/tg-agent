package bot

import (
	"fmt"
	"strings"
	"testing"

	"tgagent/internal/outbox"
)

// Карточка выхода: «Выйти из N чатов», названия, id КАЖДОГО чата (две группы
// с одинаковым названием различимы), кнопка «Выйти»; список не укорачивается.
func TestLeaveCard(t *testing.T) {
	d := &outbox.Draft{ID: "x", Status: outbox.Pending, Leave: &outbox.LeaveSpec{Chats: []outbox.LeaveChat{
		{ID: -1001234567890, Kind: "channel", Title: "Новости", Username: "news"},
		{ID: -1002, Kind: "supergroup", Title: "Болталка"},
		{ID: -7, Kind: "group", Title: "Дача"},
		{ID: -8, Kind: "group", Title: "Дача"},
	}}}
	for name, card := range map[string]string{
		"markdown": CardMarkdown(d, "Telegram", "чистка подписок", ""),
		"html":     CardHTML(d, "Telegram", "чистка подписок", ""),
	} {
		for _, want := range []string{"Выйти из 4 чатов", "Новости", "news", "Болталка", "Дача", "канал", "супергруппа",
			"просит выйти из каналов и групп", "чистка подписок"} {
			if !strings.Contains(card, want) {
				t.Errorf("%s: нет %q в\n%s", name, want, card)
			}
		}
		for _, c := range d.Leave.Chats {
			if !containsID(card, c.ID) {
				t.Errorf("%s: нет id %d в\n%s", name, c.ID, card)
			}
		}
		if strings.Contains(card, "Чат:") || strings.Contains(card, "ещё") {
			t.Errorf("%s: лишнее в карточке выхода:\n%s", name, card)
		}
	}
	if verb(d) != "Выйти" {
		t.Fatalf("кнопка: %s", verb(d))
	}
	if !LeaveCardFits(d, "Telegram", "чистка подписок") {
		t.Fatal("короткая карточка «не влезает»")
	}
	if h, _ := LeaveLines(&outbox.LeaveSpec{Chats: d.Leave.Chats[:1]}); h != "Выйти из 1 чата:" {
		t.Fatalf("один чат: %s", h)
	}
}

// containsID — id есть в карточке как есть или с экранированным минусом
// (Markdown).
func containsID(card string, id int64) bool {
	s := fmt.Sprint(id)
	return strings.Contains(card, s) || strings.Contains(card, `\`+s)
}

// Длинный список не укорачивается, а честно «не влезает»: все строки целиком
// в обоих видах, иначе черновик не создают.
func TestLeaveCardFits(t *testing.T) {
	long := &outbox.Draft{Status: outbox.Pending, Leave: &outbox.LeaveSpec{}}
	for i := range 50 {
		long.Leave.Chats = append(long.Leave.Chats, outbox.LeaveChat{ID: int64(-1000 - i), Kind: "channel",
			Title: fmt.Sprintf("%02d %s", i, strings.Repeat("я", 120)), Username: "u" + strings.Repeat("x", 30)})
	}
	head, lines := LeaveLines(long.Leave)
	if head != "Выйти из 50 чатов:" || len(lines) != 50 {
		t.Fatalf("заголовок %q, строк %d", head, len(lines))
	}
	for _, card := range []string{CardMarkdown(long, "Telegram", "", ""), CardHTML(long, "Telegram", "", "")} {
		for _, c := range long.Leave.Chats {
			if !containsID(card, c.ID) {
				t.Fatalf("нет id %d", c.ID)
			}
		}
	}
	if LeaveCardFits(long, "Telegram", "") {
		t.Fatal("50 длинных чатов «влезли»")
	}
	// короткий список с длинным поводом — тоже не влезает целиком
	short := &outbox.Draft{Status: outbox.Pending, Leave: &outbox.LeaveSpec{Chats: long.Leave.Chats[:2]}}
	if !LeaveCardFits(short, "Telegram", "") || LeaveCardFits(short, "Telegram", strings.Repeat("п", 3600)) {
		t.Fatal("повод не учитывается")
	}
}
