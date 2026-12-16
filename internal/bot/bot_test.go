package bot

import (
	"strings"
	"testing"
	"time"

	"tgagent/internal/outbox"
)

func TestCardMarkdownPreservesBreaksForMarkdownDraft(t *testing.T) {
	mdDraft := &outbox.Draft{
		Chat: "test",
		Fmt:  "markdown",
		Text: "Что готово:\n— пункт 1\n— пункт 2",
	}
	card := CardMarkdown(mdDraft, "Тест", "", "")
	wantBody := "Что готово:  \n— пункт 1  \n— пункт 2"
	if !strings.HasSuffix(card, "\n\n"+wantBody) {
		t.Fatalf("CardMarkdown markdown body:\ngot:\n%q\nwant suffix:\n%q", card, wantBody)
	}

	plainDraft := &outbox.Draft{
		Chat: "test",
		Fmt:  "plain",
		Text: "*не жирный*\nвторая строка",
	}
	plainCard := CardMarkdown(plainDraft, "Тест", "", "")
	wantPlain := `\*не жирный\*  ` + "\nвторая строка"
	if !strings.HasSuffix(plainCard, "\n\n"+wantPlain) {
		t.Fatalf("CardMarkdown plain body:\ngot:\n%q\nwant suffix:\n%q", plainCard, wantPlain)
	}

	pollDraft := &outbox.Draft{
		Chat: "test",
		Poll: &outbox.PollSpec{Question: "Куда?\nСейчас", Options: []string{"А", "Б"}},
	}
	pollCard := CardMarkdown(pollDraft, "Тест", "", "")
	if !strings.Contains(pollCard, "Куда?  \nСейчас") || !strings.Contains(pollCard, `1\. А  `+"\n"+`2\. Б`) {
		t.Fatalf("CardMarkdown poll missing hard line breaks:\n%q", pollCard)
	}

	editDraft := &outbox.Draft{
		Chat:    "test",
		EditOf:  10,
		EditOld: "строка 1\r\nстрока 2",
		Text:    "новый текст",
	}
	editCard := CardMarkdown(editDraft, "Тест", "", "")
	if !strings.Contains(editCard, "> строка 1  \n> строка 2") {
		t.Fatalf("CardMarkdown quoteMD missing hard line break:\n%q", editCard)
	}
}

func TestCardMarkdownEscapesDollarsForMarkdownDraft(t *testing.T) {
	mdDraft := &outbox.Draft{
		Chat: "test",
		Fmt:  "markdown",
		Text: "Цена $100 и $200, формула $E = mc^2$",
	}
	card := CardMarkdown(mdDraft, "Тест", "", "")
	wantBody := `Цена \$100 и \$200, формула $E = mc^2$`
	if !strings.HasSuffix(card, "\n\n"+wantBody) {
		t.Fatalf("CardMarkdown markdown body:\ngot:\n%q\nwant suffix:\n%q", card, wantBody)
	}
}

func TestCardDeleteDraft(t *testing.T) {
	d := &outbox.Draft{
		ID:        "0101-1200-abcdef",
		Chat:      "test",
		Status:    outbox.Pending,
		DeleteOf:  777,
		DeleteOld: "Промежуточный статус <v1>\nвторая строка",
	}
	md := CardMarkdown(d, "Тест", "устарел", "")
	for _, want := range []string{
		"Агент просит удалить своё сообщение",
		"Сообщение #777",
		"> Промежуточный статус \\<v1\\>",
		"> вторая строка",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("CardMarkdown missing %q:\n%s", want, md)
		}
	}
	h := CardHTML(d, "Тест", "устарел", "")
	for _, want := range []string{
		"Агент просит удалить своё сообщение",
		"Сообщение #777",
		"<blockquote>Промежуточный статус &lt;v1&gt;\nвторая строка</blockquote>",
	} {
		if !strings.Contains(h, want) {
			t.Fatalf("CardHTML missing %q:\n%s", want, h)
		}
	}
	if verb(d) != "Удалить" {
		t.Fatalf("verb = %q, want Удалить", verb(d))
	}

	d.Status = outbox.Scheduled
	mdAuto := CardMarkdown(d, "Тест", "", ScheduledStatus(d))
	for _, want := range []string{"Агент удаляет своё сообщение (автоотправка)", "Удалится в"} {
		if !strings.Contains(mdAuto, want) {
			t.Fatalf("CardMarkdown auto_send missing %q:\n%s", want, mdAuto)
		}
	}
}

// Время отложенной публикации — в обеих карточках, местное; на кнопке — что
// она делает. Без него карточка прежняя.
func TestCardScheduleAt(t *testing.T) {
	at := time.Date(2026, 12, 17, 22, 22, 0, 0, time.Local)
	sendAt := time.Now().Add(10 * time.Second).Format(time.RFC3339)
	utc := at.UTC()
	d := &outbox.Draft{ID: "x", Chat: "test", Fmt: "markdown", Text: "пост", ScheduleAt: &utc}
	for _, card := range []string{CardMarkdown(d, "Тест", "", ""), CardHTML(d, "Тест", "", "")} {
		if !strings.Contains(card, "⏰ Отложено на: 17.12.2026 22:22") {
			t.Fatalf("нет времени публикации:\n%s", card)
		}
	}
	if verb(d) != "Отложить" {
		t.Fatalf("кнопка: %s", verb(d))
	}
	d.Status, d.SendAt = outbox.Scheduled, &sendAt
	if st := ScheduledStatus(d); !strings.Contains(st, "отложенные") || !strings.Contains(st, "17.12.2026 22:22") {
		t.Fatalf("статус автоотправки: %s", st)
	}
	d.ScheduleAt = nil
	if strings.Contains(CardMarkdown(d, "Тест", "", ""), "Отложено") || verb(d) != "Отправить" {
		t.Fatal("обычный черновик показан отложенным")
	}
}
