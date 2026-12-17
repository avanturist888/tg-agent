// Package bot — клиент Bot API: карточки подтверждения и кнопки под ними.
//
// Отдельный канал от пользовательской сессии: черновик показывает бот
// уведомлений, а отправляет уже аккаунт владельца.
package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"tgagent/internal/attach"
	"tgagent/internal/audit"
	"tgagent/internal/config"
	"tgagent/internal/outbox"
	"tgagent/internal/richtext"
)

const api = "https://api.telegram.org"

// UploadLimit — Bot API не принимает файлы больше.
const UploadLimit = 50 * 1024 * 1024

// Error — отказ Bot API или сети.
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

func client(proxy string, timeout time.Duration) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DialContext = (&net.Dialer{Timeout: 15 * time.Second}).DialContext
	tr.TLSHandshakeTimeout = 15 * time.Second
	if proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil {
			return nil, err
		}
		tr.Proxy = http.ProxyURL(u)
	}
	return &http.Client{Transport: tr, Timeout: timeout}, nil
}

func routes(s *config.Settings) []string {
	r := []string{""}
	if s.BotProxy != "" {
		r = append(r, s.BotProxy)
	}
	return r
}

type reply struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	Description string          `json:"description"`
}

// Call — вызов Bot API: сначала напрямую, при сетевом отказе — через прокси.
// Провайдер может резать api.telegram.org, а туннель умеет молча протухать.
func Call(ctx context.Context, s *config.Settings, method string, payload any, out any) error {
	if s.BotToken == "" {
		return &Error{"Не задан токен бота подтверждений."}
	}
	if payload == nil {
		payload = map[string]any{}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/bot%s/%s", api, s.BotToken, method)
	var last error
	for _, proxy := range routes(s) {
		for attempt := 1; attempt <= 2; attempt++ { // канал джиттерит, одна осечка — не отказ
			hc, err := client(proxy, 75*time.Second)
			if err != nil {
				return err
			}
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			resp, err := hc.Do(req)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				last = scrub(err, s)
				if attempt == 1 {
					sleep(ctx, 1500*time.Millisecond)
				}
				continue
			}
			return decode(resp, method, out)
		}
	}
	return &Error{fmt.Sprintf("%s: сеть недоступна ни напрямую, ни через прокси (%v)", method, last)}
}

func decode(resp *http.Response, method string, out any) error {
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return &Error{fmt.Sprintf("%s: %v", method, err)}
	}
	var r reply
	if err := json.Unmarshal(raw, &r); err != nil {
		return &Error{fmt.Sprintf("%s: %s", method, strings.TrimSpace(string(raw)))}
	}
	if !r.OK {
		desc := r.Description
		if desc == "" {
			desc = string(raw)
		}
		return &Error{fmt.Sprintf("%s: %s", method, desc)}
	}
	if out != nil {
		return json.Unmarshal(r.Result, out)
	}
	return nil
}

// scrub убирает токен из текста ошибки: net/http пишет полный URL.
func scrub(err error, s *config.Settings) error {
	if s.BotToken == "" {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), s.BotToken, "<token>"))
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// UploadFile — файл из снимка черновика: photo — sendPhoto (как уйдёт в
// чат: картинкой в ленте), иначе sendDocument.
func UploadFile(ctx context.Context, s *config.Settings, path, caption string, photo bool) (int64, error) {
	if s.BotToken == "" {
		return 0, &Error{"Не задан токен бота подтверждений."}
	}
	method, field := "sendDocument", "document"
	if photo {
		method, field = "sendPhoto", "photo"
	}
	endpoint := fmt.Sprintf("%s/bot%s/%s", api, s.BotToken, method)
	var last error
	for _, proxy := range routes(s) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		_ = w.WriteField("chat_id", fmt.Sprint(s.ApprovalChatID))
		_ = w.WriteField("caption", truncate(caption, 1000))
		if !photo {
			_ = w.WriteField("disable_content_type_detection", "true")
		}
		part, err := w.CreateFormFile(field, filepath.Base(path))
		if err != nil {
			return 0, err
		}
		f, err := os.Open(path)
		if err != nil {
			return 0, err
		}
		_, err = io.Copy(part, f)
		f.Close()
		if err != nil {
			return 0, err
		}
		w.Close()
		hc, err := client(proxy, 7*time.Minute)
		if err != nil {
			return 0, err
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &buf)
		req.Header.Set("Content-Type", w.FormDataContentType())
		resp, err := hc.Do(req)
		if err != nil {
			last = scrub(err, s)
			continue
		}
		var msg struct {
			MessageID int64 `json:"message_id"`
		}
		if err := decode(resp, method, &msg); err != nil {
			return 0, err
		}
		return msg.MessageID, nil
	}
	return 0, &Error{fmt.Sprintf("%s: сеть недоступна (%v)", method, last)}
}

const mdSpecial = "\\`*_[]()#+-.!|>~=<{}$^"

// MDEscape экранирует служебные символы rich markdown в подставляемых значениях.
func MDEscape(text string) string {
	var b strings.Builder
	for _, ch := range text {
		if strings.ContainsRune(mdSpecial, ch) {
			b.WriteByte('\\')
		}
		b.WriteRune(ch)
	}
	return b.String()
}

// htmlFromStatus — строка статуса в markdown (**жирный**) → HTML для запасной карточки.
func htmlFromStatus(status string) string {
	parts := strings.Split(status, "**")
	var b strings.Builder
	for i, p := range parts {
		if i%2 == 0 {
			b.WriteString(html.EscapeString(p))
		} else {
			b.WriteString("<b>" + html.EscapeString(p) + "</b>")
		}
	}
	return b.String()
}

// Separator — видимая черта текстом: rich-блок Divider Telegram рисует почти незаметно.
var Separator = strings.Repeat("─", 24)

func fileLabel(f outbox.FileSnap, md bool) string {
	name := html.EscapeString(f.Name)
	if md {
		name = MDEscape(f.Name)
	}
	extra := ""
	if f.Size > UploadLimit {
		extra = " — не показан, больше 50 МБ"
	}
	return fmt.Sprintf("%s (%s%s)", name, attach.HumanSize(f.Size), extra)
}

func heading(d *outbox.Draft) string {
	who := "Агент"
	if name := d.AgentName(); name != "" {
		who = "Агент " + name // из контейнера: владелец видит, чей черновик
	}
	if d.EditOf != 0 {
		if d.Status == outbox.Scheduled || d.ApprovedBy() == "auto_send" {
			return who + " исправляет своё сообщение (автоотправка)"
		}
		return who + " просит исправить своё сообщение"
	}
	if d.DeleteOf != 0 {
		if d.Status == outbox.Scheduled || d.ApprovedBy() == "auto_send" {
			return who + " удаляет своё сообщение (автоотправка)"
		}
		return who + " просит удалить своё сообщение"
	}
	if d.Leave != nil { // автоотправки у выхода нет
		return who + " просит выйти из каналов и групп"
	}
	if d.Status == outbox.Scheduled || d.ApprovedBy() == "auto_send" {
		if d.Poll != nil {
			return who + " отправляет опрос (автоотправка)"
		}
		if d.Vote != nil {
			return who + " голосует от вашего имени (автоотправка)"
		}
		if d.Bot != nil {
			return who + " выполняет действие в BotFather (автоотправка)"
		}
		if d.Sticker != "" {
			return who + " отправляет стикер (автоотправка)"
		}
		return who + " отправляет сообщение (автоотправка)"
	}
	if d.Poll != nil {
		return who + " просит отправить опрос"
	}
	if d.Vote != nil {
		return who + " просит проголосовать от вашего имени"
	}
	if d.Bot != nil {
		return who + " просит выполнить действие в BotFather"
	}
	if d.Sticker != "" {
		return who + " просит отправить стикер"
	}
	return who + " просит отправить сообщение"
}

// oldShown — сколько прежнего текста показать в карточке правки.
const oldShown = 1500

func topicLabel(d *outbox.Draft) string {
	if d.TopicTitle != "" {
		return d.TopicTitle
	}
	return fmt.Sprintf("#%d", d.Topic)
}

// CardMarkdown — карточка: шапка, разделитель, сам текст, отрисованный так, как уйдёт.
// Необязательный chatURL делает название чата кликабельной ссылкой на диалог/чат.
func CardMarkdown(d *outbox.Draft, title, note, status string, chatURL ...string) string {
	chatTitle := "**" + MDEscape(title) + "**"
	if len(chatURL) > 0 && chatURL[0] != "" {
		chatTitle = fmt.Sprintf("**[%s](%s)**", MDEscape(title), chatURL[0])
	}
	head := []string{
		"🤖 **" + heading(d) + "**",
		fmt.Sprintf("Чат: %s (`%s`)", chatTitle, d.Chat),
	}
	if d.Leave != nil {
		head[1] = "Где: **" + MDEscape(title) + "**"
	}
	if d.Topic != 0 {
		head = append(head, "Тема: **"+MDEscape(topicLabel(d))+"**")
	}
	if at := d.ScheduleLabel(); at != "" {
		head = append(head, "⏰ Отложено на: "+at)
	}
	if note != "" {
		head = append(head, "Повод: "+richtext.PreserveBreaks(MDEscape(note)))
	}
	if d.ReplyTo != nil {
		head = append(head, fmt.Sprintf("Ответом на сообщение #%d", *d.ReplyTo))
	}
	if len(d.Files) > 0 {
		labels := make([]string, len(d.Files))
		for i, f := range d.Files {
			labels[i] = fileLabel(f, true)
		}
		head = append(head, "📎 Файлы: "+strings.Join(labels, ", "))
	}
	if d.EditOf != 0 {
		head = append(head, fmt.Sprintf("Сообщение #%d. **Было:**", d.EditOf), quoteMD(truncate(d.EditOld, oldShown)),
			"**Станет:**")
	}
	if d.DeleteOf != 0 {
		head = append(head, fmt.Sprintf("🗑 Сообщение #%d (будет удалено):", d.DeleteOf))
	}
	body := "*без текста — только файлы*"
	if d.DeleteOf != 0 {
		if d.DeleteOld != "" {
			body = quoteMD(truncate(d.DeleteOld, oldShown))
		} else {
			body = "*без текста*"
		}
	} else if d.Poll != nil {
		body = pollMD(d.Poll)
	} else if d.Vote != nil {
		body = "🗳 " + richtext.PreserveBreaks(MDEscape(voteLine(d.Vote)))
	} else if d.Bot != nil {
		body = "🤖 " + MDEscape(BotLine(d.Bot))
	} else if d.Leave != nil {
		what, lines := LeaveLines(d.Leave)
		for i, l := range lines {
			lines[i] = MDEscape(l)
		}
		body = richtext.PreserveBreaks("🚪 **" + MDEscape(what) + "**\n\n" + strings.Join(lines, "\n"))
	} else if d.Sticker != "" {
		body = "🧩 Стикер: " + MDEscape(d.Sticker)
	} else if d.Text != "" {
		if d.Fmt == "markdown" {
			body = richtext.EscapeDollars(richtext.PreserveBreaks(d.Text))
		} else {
			body = richtext.PreserveBreaks(MDEscape(d.Text))
		}
	}
	card := strings.Join(head, "\n\n") + "\n\n" + Separator + "\n\n" + body
	if status != "" {
		card += "\n\n" + Separator + "\n\n" + status
	}
	return card
}

// BotLine — что агент сделает в BotFather (для карточки).
func BotLine(b *outbox.BotSpec) string {
	token := "; токен — в хранилище tg-agent, сообщение BotFather с ним будет удалено из чата"
	env := ""
	if b.EnvFile != "" {
		env = fmt.Sprintf("; ещё и в %s (%s)", b.EnvFile, b.EnvKey)
	}
	switch b.Action {
	case "newbot":
		return fmt.Sprintf("Новый бот «%s» @%s%s%s", b.Name, strings.TrimPrefix(b.Username, "@"), token, env)
	case "token":
		return "Взять действующий токен " + b.Bot + token + env
	case "revoke":
		return "Перевыпустить токен " + b.Bot + " (прежний перестанет работать)" + token + env
	case "deletebot":
		return "УДАЛИТЬ бота " + b.Bot + " навсегда"
	case "purge_tokens":
		return "Убрать из чата BotFather все сообщения с токенами (действующие — сначала в хранилище tg-agent)"
	}
	line := "/" + b.Action + " для " + b.Bot
	if b.Value != "" {
		line += ": «" + truncate(b.Value, 500) + "»"
	}
	return line
}

// voteLine — за что голос: «Вопрос → вариант, вариант» (или снять голос).
func voteLine(v *outbox.VoteSpec) string {
	q := fmt.Sprintf("Опрос #%d «%s»", v.MessageID, v.Question)
	if len(v.Labels) == 0 {
		return q + " → снять голос владельца"
	}
	return q + " → " + strings.Join(v.Labels, ", ")
}

// pollLines — опрос в карточке: настройки и варианты (верные — ✅).
func pollLines(p *outbox.PollSpec) (kind string, options []string) {
	var flags []string
	if p.Quiz {
		flags = append(flags, "викторина")
	}
	if p.Anonymous {
		flags = append(flags, "анонимный")
	} else {
		flags = append(flags, "открытый: видно, кто как голосовал")
	}
	if p.Multiple {
		flags = append(flags, "можно несколько ответов")
	}
	for i, o := range p.Options {
		mark := fmt.Sprintf("%d.", i+1)
		if p.Quiz && slices.Contains(p.Correct, i) {
			mark += " ✅"
		}
		options = append(options, mark+" "+o)
	}
	return strings.Join(flags, ", "), options
}

func pollMD(p *outbox.PollSpec) string {
	kind, options := pollLines(p)
	for i, o := range options {
		options[i] = MDEscape(o)
	}
	out := "📊 **Опрос:** " + MDEscape(p.Question) + "\n\n" + strings.Join(options, "\n") + "\n\n*" + MDEscape(kind) + "*"
	if p.Solution != "" {
		out += "\n\nПояснение: " + MDEscape(p.Solution)
	}
	return richtext.PreserveBreaks(out)
}

func pollHTML(p *outbox.PollSpec) string {
	kind, options := pollLines(p)
	for i, o := range options {
		options[i] = html.EscapeString(o)
	}
	out := "📊 <b>Опрос:</b> " + html.EscapeString(p.Question) + "\n\n" + strings.Join(options, "\n") +
		"\n\n<i>" + html.EscapeString(kind) + "</i>"
	if p.Solution != "" {
		out += "\n\nПояснение: " + html.EscapeString(p.Solution)
	}
	return out
}

// quoteMD — прежний текст цитатой, без разметки (как простой текст).
func quoteMD(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(MDEscape(text), "\n")
	for i, l := range lines {
		lines[i] = "> " + l
	}
	return strings.Join(lines, "  \n")
}

// CardHTML — запасная карточка на старом HTML, если rich markdown не прошёл.
// Необязательный chatURL делает название чата кликабельной ссылкой на диалог/чат.
func CardHTML(d *outbox.Draft, title, note, status string, chatURL ...string) string {
	chatTitle := "<b>" + html.EscapeString(title) + "</b>"
	if len(chatURL) > 0 && chatURL[0] != "" {
		chatTitle = fmt.Sprintf(`<b><a href="%s">%s</a></b>`, html.EscapeString(chatURL[0]), html.EscapeString(title))
	}
	head := []string{
		"🤖 <b>" + heading(d) + "</b>",
		fmt.Sprintf("Чат: %s (<code>%s</code>)", chatTitle, html.EscapeString(d.Chat)),
	}
	if d.Leave != nil {
		head[1] = "Где: <b>" + html.EscapeString(title) + "</b>"
	}
	if d.Topic != 0 {
		head = append(head, "Тема: <b>"+html.EscapeString(topicLabel(d))+"</b>")
	}
	if at := d.ScheduleLabel(); at != "" {
		head = append(head, "⏰ Отложено на: "+at)
	}
	if note != "" {
		head = append(head, "Повод: "+html.EscapeString(note))
	}
	if d.ReplyTo != nil {
		head = append(head, fmt.Sprintf("Ответом на сообщение #%d", *d.ReplyTo))
	}
	if len(d.Files) > 0 {
		labels := make([]string, len(d.Files))
		for i, f := range d.Files {
			labels[i] = fileLabel(f, false)
		}
		head = append(head, "📎 Файлы: "+strings.Join(labels, ", "))
	}
	if d.EditOf != 0 {
		head = append(head, fmt.Sprintf("Сообщение #%d. <b>Было:</b>\n<blockquote>%s</blockquote>\n<b>Станет:</b>",
			d.EditOf, html.EscapeString(truncate(d.EditOld, oldShown))))
	}
	if d.DeleteOf != 0 {
		head = append(head, fmt.Sprintf("🗑 Сообщение #%d (будет удалено):", d.DeleteOf))
	}
	body := "<pre>" + html.EscapeString(d.Text) + "</pre>"
	if d.DeleteOf != 0 {
		if d.DeleteOld != "" {
			body = "<blockquote>" + html.EscapeString(truncate(d.DeleteOld, oldShown)) + "</blockquote>"
		} else {
			body = "<i>без текста</i>"
		}
	} else if d.Poll != nil {
		body = pollHTML(d.Poll)
	} else if d.Vote != nil {
		body = "🗳 " + html.EscapeString(voteLine(d.Vote))
	} else if d.Bot != nil {
		body = "🤖 " + html.EscapeString(BotLine(d.Bot))
	} else if d.Leave != nil {
		what, lines := LeaveLines(d.Leave)
		body = "🚪 <b>" + html.EscapeString(what) + "</b>\n\n" + html.EscapeString(strings.Join(lines, "\n"))
	} else if d.Sticker != "" {
		body = "🧩 Стикер: " + html.EscapeString(d.Sticker)
	}
	card := strings.Join(head, "\n") + "\n\n" + body
	if status != "" {
		card += "\n\n" + htmlFromStatus(status)
	}
	return card
}

// verb — что делает кнопка: отправляет сообщение, применяет правку или удаляет.
func verb(d *outbox.Draft) string {
	if d.EditOf != 0 {
		return "Исправить"
	}
	if d.DeleteOf != 0 {
		return "Удалить"
	}
	if d.Vote != nil {
		return "Проголосовать"
	}
	if d.Bot != nil {
		return "Выполнить"
	}
	if d.Leave != nil {
		return "Выйти"
	}
	if d.ScheduleAt != nil {
		return "Отложить"
	}
	return "Отправить"
}

// leaveCardBudget — сколько символов (UTF-16, как считает Telegram) может
// занять карточка выхода без итога: сообщение бота — до 4096, а простой
// текст режется на 4000 (truncate); запас — под итог, который допишется
// после нажатия («✅ Вышел из …», «⚠️ Не отправлено — …»).
const leaveCardBudget = 4000 - 600

// LeaveLines — карточка выхода: заголовок «Выйти из N чатов» и по строке на
// КАЖДЫЙ чат (название, @username, вид и id — две группы с одинаковым
// названием различимы). Список не укорачивается: что владелец не увидел,
// кнопка не подтверждает; влезет ли карточка — LeaveCardFits.
func LeaveLines(l *outbox.LeaveSpec) (head string, lines []string) {
	kinds := map[string]string{"channel": "канал", "supergroup": "супергруппа", "group": "группа"}
	head = fmt.Sprintf("Выйти из %d %s:", len(l.Chats), plural(len(l.Chats), "чата", "чатов", "чатов"))
	for i, c := range l.Chats {
		name := c.Title
		if name == "" {
			name = "без названия"
		}
		line := fmt.Sprintf("%d. %s", i+1, truncate(name, 60))
		if c.Username != "" {
			line += " (@" + c.Username + ")"
		}
		if k := kinds[c.Kind]; k != "" {
			line += " — " + k
		}
		lines = append(lines, line+fmt.Sprintf(", id %d", c.ID))
	}
	return head, lines
}

// LeaveCardFits — карточка выхода со всеми чатами и поводом целиком
// помещается в сообщение бота в обоих видах (Markdown и HTML), с запасом под
// итог. Не помещается — черновик не создают: список делят на партии.
func LeaveCardFits(d *outbox.Draft, title, note string) bool {
	for _, card := range []string{CardMarkdown(d, title, note, ""), CardHTML(d, title, note, "")} {
		if len(utf16.Encode([]rune(card))) > leaveCardBudget {
			return false
		}
	}
	return true
}

func plural(n int, one, few, many string) string {
	switch {
	case n%10 == 1 && n%100 != 11:
		return one
	case n%10 >= 2 && n%10 <= 4 && (n%100 < 10 || n%100 >= 20):
		return few
	}
	return many
}

// Keyboard — кнопки под карточкой. У автоотправки — «Отправить сейчас»
// (не ждать окна) и «Отменить».
// У профиля с общим ботом в callback_data — метка аккаунта (CallbackPrefix).
func Keyboard(s *config.Settings, d *outbox.Draft) map[string]any {
	p := s.CallbackPrefix() + "d:" + d.ID
	if d.Status == outbox.Scheduled {
		return map[string]any{"inline_keyboard": [][]map[string]string{{
			{"text": "✅ " + verb(d) + " сейчас", "callback_data": p + ":ok"},
			{"text": "✋ Отменить", "callback_data": p + ":no"},
		}}}
	}
	return map[string]any{"inline_keyboard": [][]map[string]string{{
		{"text": "✅ " + verb(d), "callback_data": p + ":ok"},
		{"text": "✋ Отклонить", "callback_data": p + ":no"},
	}}}
}

// ScheduledStatus — строка статуса под карточкой автоотправки.
func ScheduledStatus(d *outbox.Draft) string {
	when := "скоро"
	if d.SendAt != nil {
		if at, err := time.Parse(time.RFC3339, *d.SendAt); err == nil {
			when = at.Local().Format("15:04:05")
		}
	}
	if d.DeleteOf != 0 {
		return fmt.Sprintf("⏳ **Удалится в %s**, если не отменить. Можно удалить сразу.", when)
	}
	if at := d.ScheduleLabel(); at != "" {
		return fmt.Sprintf("⏳ **Встанет в отложенные в %s** (выйдет %s), если не отменить. Можно поставить сразу.", when, at)
	}
	return fmt.Sprintf("⏳ **Уйдёт в %s**, если не отменить. Можно отправить сразу.", when)
}

// SendDraftCard показывает черновик в боте и возвращает id карточки.
func SendDraftCard(ctx context.Context, s *config.Settings, d *outbox.Draft, title, note string) (int64, error) {
	// Сначала сами файлы — чтобы было видно, что именно уйдёт, — потом карточка с кнопками
	for _, f := range d.Files {
		if f.Size > UploadLimit {
			continue
		}
		photo := f.Kind == outbox.KindPhoto
		_, err := UploadFile(ctx, s, f.Path, fmt.Sprintf("📎 %s — к черновику %s", f.Name, d.ID), photo)
		if err != nil && photo {
			_, err = UploadFile(ctx, s, f.Path, fmt.Sprintf("📎 %s — к черновику %s", f.Name, d.ID), false)
		}
		if err != nil {
			_ = audit.Log(s.AuditPath(), "card_file_failed", "draft_id", d.ID, "name", f.Name, "error", err.Error())
		}
	}
	status := ""
	if d.Status == outbox.Scheduled {
		status = ScheduledStatus(d)
	}
	var msg struct {
		MessageID int64 `json:"message_id"`
	}
	chatURL := ChatURL(s, d)
	err := Call(ctx, s, "sendRichMessage", map[string]any{
		"chat_id":      s.ApprovalChatID,
		"reply_markup": Keyboard(s, d),
		"rich_message": map[string]string{"markdown": CardMarkdown(d, title, note, status, chatURL)},
	}, &msg)
	if err != nil {
		// markdown агента или ссылка на чат (например tg://user?id=…) могли не
		// пройти разбор Bot API — карточку всё равно показываем
		_ = audit.Log(s.AuditPath(), "card_rich_failed", "draft_id", d.ID, "error", err.Error())
		err = Call(ctx, s, "sendMessage", map[string]any{
			"chat_id":                  s.ApprovalChatID,
			"reply_markup":             Keyboard(s, d),
			"text":                     CardHTML(d, title, note, status, chatURL),
			"parse_mode":               "HTML",
			"disable_web_page_preview": true,
		}, &msg)
		if err != nil && chatURL != "" {
			err = Call(ctx, s, "sendMessage", map[string]any{
				"chat_id":                  s.ApprovalChatID,
				"reply_markup":             Keyboard(s, d),
				"text":                     CardHTML(d, title, note, status),
				"parse_mode":               "HTML",
				"disable_web_page_preview": true,
			}, &msg)
		}
		if err != nil {
			return 0, err
		}
	}
	return msg.MessageID, nil
}

// FinishCard переписывает карточку итогом и снимает кнопки, чтобы не нажали
// дважды. Каждая неудача идёт в журнал: молчаливый проглот однажды уже
// оставил кнопки висеть под обработанным черновиком.
// Возвращает, показан ли итог (уже такой — тоже показан).
func FinishCard(ctx context.Context, s *config.Settings, messageID int64, d *outbox.Draft, title, status, note string) bool {
	base := func() map[string]any {
		return map[string]any{"chat_id": s.ApprovalChatID, "message_id": messageID}
	}
	chatURL := ChatURL(s, d)
	rich := base()
	rich["rich_message"] = map[string]string{"markdown": CardMarkdown(d, title, note, status, chatURL)}
	plain := base()
	plain["text"] = truncate(CardHTML(d, title, note, status, chatURL), 4000)
	plain["parse_mode"] = "HTML"
	plain["disable_web_page_preview"] = true
	attempts := []struct {
		kind    string
		payload map[string]any
	}{{"rich", rich}, {"html", plain}}
	if chatURL != "" {
		plainNoLink := base()
		plainNoLink["text"] = truncate(CardHTML(d, title, note, status), 4000)
		plainNoLink["parse_mode"] = "HTML"
		plainNoLink["disable_web_page_preview"] = true
		attempts = append(attempts, struct {
			kind    string
			payload map[string]any
		}{"html_nolink", plainNoLink})
	}
	for _, a := range attempts {
		err := Call(ctx, s, "editMessageText", a.payload, nil)
		if err == nil || strings.Contains(err.Error(), "message is not modified") {
			return true
		}
		_ = audit.Log(s.AuditPath(), "card_edit_failed", "message_id", messageID, "kind", a.kind, "error", err.Error())
	}
	if err := Call(ctx, s, "editMessageReplyMarkup", base(), nil); err != nil {
		_ = audit.Log(s.AuditPath(), "card_strip_failed", "message_id", messageID, "error", err.Error())
	}
	return false
}

// AnswerCallback — всплывашка после нажатия; не критична.
func AnswerCallback(ctx context.Context, s *config.Settings, callbackID, text string) {
	_ = Call(ctx, s, "answerCallbackQuery", map[string]any{
		"callback_query_id": callbackID, "text": truncate(text, 190),
	}, nil)
}

// Update — апдейт бота: нажатия кнопок и команды владельца.
type Update struct {
	UpdateID      int64          `json:"update_id"`
	CallbackQuery *CallbackQuery `json:"callback_query"`
	Message       *Message       `json:"message"`
}

// Message — сообщение боту (команды вроде /auto).
type Message struct {
	MessageID int64 `json:"message_id"`
	From      struct {
		ID    int64 `json:"id"`
		IsBot bool  `json:"is_bot"`
	} `json:"from"`
	Chat struct {
		ID int64 `json:"id"`
	} `json:"chat"`
	Text string `json:"text"`
}

type CallbackQuery struct {
	ID   string `json:"id"`
	Data string `json:"data"`
	From struct {
		ID int64 `json:"id"`
	} `json:"from"`
	Message *struct {
		MessageID int64 `json:"message_id"`
	} `json:"message"`
}

func GetUpdates(ctx context.Context, s *config.Settings, offset int64, timeout int) ([]Update, error) {
	// long poll отвечает через timeout секунд; дольше — соединение подвисло,
	// и ждать общий таймаут Call (75 с) значит не видеть нажатий минуту
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeout+10)*time.Second)
	defer cancel()
	var ups []Update
	err := Call(ctx, s, "getUpdates", map[string]any{
		"offset": offset, "timeout": timeout, "allowed_updates": []string{"callback_query", "message"},
	}, &ups)
	return ups, err
}

// Me — getMe для doctor.
func Me(ctx context.Context, s *config.Settings) (string, error) {
	var me struct {
		Username string `json:"username"`
	}
	err := Call(ctx, s, "getMe", nil, &me)
	return me.Username, err
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// RefreshCard перерисовывает ещё не решённую карточку, сохраняя кнопки
// (после правки текста владельцем).
func RefreshCard(ctx context.Context, s *config.Settings, messageID int64, d *outbox.Draft, title, note string) error {
	status := ""
	if d.Status == outbox.Scheduled {
		status = ScheduledStatus(d)
	}
	chatURL := ChatURL(s, d)
	err := Call(ctx, s, "editMessageText", map[string]any{
		"chat_id":      s.ApprovalChatID,
		"message_id":   messageID,
		"rich_message": map[string]string{"markdown": CardMarkdown(d, title, note, status, chatURL)},
		"reply_markup": Keyboard(s, d),
	}, nil)
	if err == nil {
		return nil
	}
	err = Call(ctx, s, "editMessageText", map[string]any{
		"chat_id":                  s.ApprovalChatID,
		"message_id":               messageID,
		"text":                     truncate(CardHTML(d, title, note, status, chatURL), 4000),
		"parse_mode":               "HTML",
		"disable_web_page_preview": true,
		"reply_markup":             Keyboard(s, d),
	}, nil)
	if err != nil && chatURL != "" {
		return Call(ctx, s, "editMessageText", map[string]any{
			"chat_id":                  s.ApprovalChatID,
			"message_id":               messageID,
			"text":                     truncate(CardHTML(d, title, note, status), 4000),
			"parse_mode":               "HTML",
			"disable_web_page_preview": true,
			"reply_markup":             Keyboard(s, d),
		}, nil)
	}
	return err
}
