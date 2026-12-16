package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"tgagent/internal/accounts"
	"tgagent/internal/attach"
	"tgagent/internal/audit"
	"tgagent/internal/bot"
	"tgagent/internal/config"
	"tgagent/internal/lock"
	"tgagent/internal/omap"
	"tgagent/internal/outbox"
	"tgagent/internal/store"
	"tgagent/internal/svc"
	"tgagent/internal/tgc"
)

// Подтверждение отправки кнопкой в боте.
//
// Карточка с текстом черновика уходит в бот уведомлений, под ней кнопки.
// Нажатие обрабатывает тот, кто в этот момент держит лок на getUpdates: либо
// демон `tg approvals`, либо сам ожидающий агент. Второго потребителя
// апдейтов Telegram не допускает, поэтому лок — ещё и признак «кто-то слушает».

const pollTimeout = 25

func isFinal(status string) bool {
	return status == outbox.Sent || status == outbox.Cancelled || status == outbox.Expired
}

// botID — id бота из его токена (часть до двоеточия): номера апдейтов у
// каждого бота свои, и смещение чужого бота съело бы все нажатия нового.
func botID(s *config.Settings) string {
	id, _, _ := strings.Cut(s.BotToken, ":")
	return id
}

// botOffset — смещение getUpdates и чей бот (kv bot_offset). Inflight и
// Tries — решение владельца, которое сейчас разбирается (смещение за него
// ещё не сдвинуто, см. Pump), и сколько раз его начинали.
type botOffset struct {
	Offset   int64  `json:"offset"`
	Bot      string `json:"bot"`
	Inflight int64  `json:"inflight,omitempty"`
	Tries    int    `json:"tries,omitempty"`
	Err      string `json:"err,omitempty"` // последний сбой его разбора
}

// maxUpdateTries — столько раз разбор одного решения может начаться заново
// (процесс умер посреди него); дальше оно пропускается: апдейт, роняющий
// службу, иначе ронял бы её по кругу.
const maxUpdateTries = 3

// startInflight — отметить, что решение id начали разбирать; вернёт, в
// который раз. Ошибка базы — 1: смещение тогда тоже не записалось бы, и
// разбор лучше повторить, чем потерять.
func startInflight(s *config.Settings, offset, id int64) (int, string) {
	db, err := stateDB(s)
	if err != nil {
		return 1, ""
	}
	tries, lastErr := 1, ""
	ctx := context.Background()
	err = db.Write(ctx, func(tx *sql.Tx) error {
		var v botOffset
		if ok, err := store.GetKV(ctx, tx, store.KeyBotOffset, &v); err != nil {
			return err
		} else if ok && v.Inflight == id && v.Bot == botID(s) {
			tries, lastErr = v.Tries+1, v.Err
		}
		return store.PutKV(ctx, tx, store.KeyBotOffset, botOffset{Offset: offset, Bot: botID(s), Inflight: id, Tries: tries, Err: lastErr})
	})
	if err != nil {
		_ = audit.Log(s.AuditPath(), "bot_offset_failed", "error", err.Error())
		return 1, ""
	}
	return tries, lastErr
}

// noteInflightErr — запомнить сбой разбора решения id: его покажет просьба
// владельцу нажать ещё раз, если повторы не помогут.
func noteInflightErr(s *config.Settings, id int64, e error) {
	db, err := stateDB(s)
	if err != nil {
		return
	}
	ctx := context.Background()
	_ = db.Write(ctx, func(tx *sql.Tx) error {
		var v botOffset
		if ok, err := store.GetKV(ctx, tx, store.KeyBotOffset, &v); err != nil || !ok || v.Inflight != id {
			return err
		}
		v.Err = e.Error()
		return store.PutKV(ctx, tx, store.KeyBotOffset, v)
	})
}

// isDecision — апдейт несёт решение владельца, разбор которого можно
// повторить без вреда (повтор видит уже принятое и ничего не меняет
// дважды): кнопки черновика, запроса доступа, «Разобрано». Такие сдвигают
// смещение только после разбора — умри процесс посреди, Telegram отдаст
// нажатие снова, а не потеряет его. Остальное (переключатель автоотправки,
// заметки, команды) повтор исполнил бы дважды — им смещение сдвигается до
// разбора: потерянное нажатие владелец видит (меню не ответило) и
// повторит, а двойное переключение молча сделало бы обратное.
func isDecision(u bot.Update) bool {
	if u.CallbackQuery == nil {
		return false
	}
	_, data := config.SplitCallback(u.CallbackQuery.Data)
	return strings.HasPrefix(data, "d:") || strings.HasPrefix(data, "a:") || data == upstreamAck
}

func loadOffset(s *config.Settings) (botOffset, bool) {
	var v botOffset
	db, err := stateDB(s)
	if err != nil {
		return v, false
	}
	ok, err := store.GetKV(context.Background(), db.Q(), store.KeyBotOffset, &v)
	return v, ok && err == nil
}

func readOffset(s *config.Settings) int64 {
	v, ok := loadOffset(s)
	if !ok {
		return 0
	}
	if v.Bot != "" && v.Bot != botID(s) {
		return 0 // бот сменился — его апдейты с начала
	}
	return v.Offset
}

// tagOffset — старая запись смещения без id бота: подписать текущим ботом,
// пока он не сменился (служба делает это при старте).
func tagOffset(s *config.Settings) {
	if v, ok := loadOffset(s); ok && v.Bot == "" {
		writeOffset(s, v.Offset)
	}
}

func writeOffset(s *config.Settings, offset int64) {
	db, err := stateDB(s)
	if err != nil {
		_ = audit.Log(s.AuditPath(), "bot_offset_failed", "error", err.Error())
		return
	}
	if err := db.Write(context.Background(), func(tx *sql.Tx) error {
		return store.PutKV(context.Background(), tx, store.KeyBotOffset, botOffset{Offset: offset, Bot: botID(s)})
	}); err != nil {
		_ = audit.Log(s.AuditPath(), "bot_offset_failed", "error", err.Error())
	}
}

var (
	sendDraftCard    = bot.SendDraftCard // тесты подменяют
	refreshDraftCard = bot.RefreshCard   // тесты подменяют
	scheduleLocal    = ScheduleLocal     // тесты подменяют: иначе запускался бы tgw send-due
	spawnSendCardFn  = spawnSendCard     // тесты подменяют: иначе запускался бы tgw send-card

	// draftCardWait — сколько ответ агенту ждёт показа карточки черновика.
	// Черновик к этому времени уже в базе: подвисший Bot API не должен
	// держать draft_id — иначе агент гадает, создан ли черновик, и рискует
	// создать второй (инцидент 13.11.2026). Тесты сокращают.
	draftCardWait = 10 * time.Second
	// draftCardLate — сколько карточку, не дождавшись, ещё досылают в стороне.
	draftCardLate = 5 * time.Minute
	// attachCardRetry — пауза между повторами AttachCard при занятой базе.
	attachCardRetry = 200 * time.Millisecond
	// cardPollInterval — шаг опроса BotMessageID при запуске send-card в отдельном процессе.
	cardPollInterval = 50 * time.Millisecond
	// lateCards — досылки карточек в стороне (тесты дожидаются их).
	lateCards sync.WaitGroup
)

// autoCardWait ограничивает ожидание карточки при автоотправке так, чтобы
// у агента оставался запас времени на tg_cancel_draft до sendAt.
func autoCardWait(sendAt time.Time) time.Duration {
	rem := time.Until(sendAt)
	if rem <= 0 {
		return 0
	}
	budget := rem / 3
	if budget > draftCardWait {
		return draftCardWait
	}
	return budget
}

// SendDraftCardNow — показать карточку черновика из отдельного процесса
// (`tgw send-card`), переживающего короткоживущий `tg tool-call`.
func SendDraftCardNow(ctx context.Context, loader func() (*config.Settings, error), draftID string, pin bool) error {
	s, err := loader()
	if err != nil {
		return err
	}
	if !s.BotReady() {
		return nil
	}
	d, err := outbox.New(s.DataDir()).Get(draftID)
	if err != nil {
		return err
	}
	if d.BotMessageID != nil && *d.BotMessageID != 0 {
		return nil
	}
	bctx, cancel := context.WithTimeout(ctx, draftCardLate)
	defer cancel()
	dc := *d
	cardID := Notify(bctx, s, &dc, title(s, &dc), dc.Note)
	afterCard(bctx, s, dc, cardID, pin)
	return nil
}

// postCard — показать карточку черновика d, ожидая Bot API не дольше wait.
// id — номер карточки (0 — бот отказал); late — бот не ответил вовремя:
// исход неизвестен, карточка может прийти позже. В долгоживущей службе
// (inService) досылка идёт в горутине; в короткоживущем процессе без службы
// (`tg tool-call`) — в отдельном отцеплённом процессе `tgw send-card`,
// который переживает выход вызывающего. Подтверждение это не меняет: карточка
// только показывает черновик, решение — по-прежнему за кнопкой или командой.
func postCard(ctx context.Context, s *config.Settings, d *outbox.Draft, chatTitle, note string, pin bool, wait time.Duration) (id int64, late bool) {
	if !inService() {
		return postCardDetached(ctx, s, d, pin, wait)
	}
	// без отмены вызывающего: агент ушёл с ответом, а карточку досылаем
	bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), draftCardLate)
	got, done := make(chan int64, 1), make(chan struct{})
	dc := *d // снимок текста/формата для сверки после запоздалой доставки
	lateCards.Add(1)
	go func() {
		defer lateCards.Done()
		defer cancel()
		defer close(done)
		cardID := Notify(bctx, s, &dc, chatTitle, note)
		got <- cardID
		afterCard(bctx, s, dc, cardID, pin)
	}()
	if wait <= 0 {
		logEvent(s, "card_late", "draft_id", dc.ID, "wait_sec", 0)
		return 0, true
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case id = <-got:
	case <-timer.C:
		logEvent(s, "card_late", "draft_id", dc.ID, "wait_sec", int(wait.Seconds()))
		return 0, true
	case <-ctx.Done():
		return 0, true
	}
	if id != 0 {
		d.BotMessageID = &id
	}
	// закрепление и итог — в том же сроке; не уложились — доделают в стороне
	select {
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
	}
	return id, false
}

func postCardDetached(ctx context.Context, s *config.Settings, d *outbox.Draft, pin bool, wait time.Duration) (id int64, late bool) {
	done, err := spawnSendCardFn(d.ID, pin)
	if err != nil {
		logEvent(s, "card_spawn_failed", "draft_id", d.ID, "error", err.Error())
		return 0, false
	}
	if wait <= 0 {
		logEvent(s, "card_late", "draft_id", d.ID, "wait_sec", 0)
		return 0, true
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	tick := time.NewTicker(cardPollInterval)
	defer tick.Stop()
	box := outbox.New(s.DataDir())
	readCard := func() (cid int64, stop bool, ok bool) {
		cur, err := box.Get(d.ID)
		if err != nil {
			return 0, false, false
		}
		if cur.BotMessageID != nil && *cur.BotMessageID != 0 {
			cid = *cur.BotMessageID
			d.BotMessageID = &cid
			return cid, true, true
		}
		if isFinal(cur.Status) {
			return 0, true, true
		}
		return 0, false, true
	}
	for {
		if cid, stop, _ := readCard(); stop {
			return cid, false
		}
		select {
		case <-done:
			cid, _, ok := readCard()
			if !ok {
				return 0, true
			}
			return cid, false
		case <-tick.C:
		case <-deadline.C:
			logEvent(s, "card_late", "draft_id", d.ID, "wait_sec", int(wait.Seconds()))
			return 0, true
		case <-ctx.Done():
			return 0, true
		}
	}
}

// afterCard — карточка cardID показана (0 — нет): черновик могли уже решить,
// словить ошибку отправки или поправить текст в GUI, пока её слали — тогда
// сразу обновить карточку актуальным состоянием; ждёт владельца (pin) — закрепить.
func afterCard(ctx context.Context, s *config.Settings, sent outbox.Draft, cardID int64, pin bool) {
	if cardID == 0 {
		return
	}
	cur, err := outbox.New(s.DataDir()).Get(sent.ID)
	switch {
	case err != nil:
	case isFinal(cur.Status):
		card(ctx, s, &cardID, cur, finalSummary(s, cur))
	case cur.Status == outbox.Approved && cur.SendError != nil:
		card(ctx, s, &cardID, cur, "⚠️ **Не отправлено** — "+bot.MDEscape(*cur.SendError))
	default:
		if cur.Text != sent.Text || cur.Fmt != sent.Fmt {
			if err := refreshDraftCard(ctx, s, cardID, cur, title(s, cur), cur.Note); err != nil {
				_ = audit.Log(s.AuditPath(), "card_edit_failed", "message_id", cardID, "kind", "refresh_late", "error", err.Error())
			}
		}
		if pin && cur.Status == outbox.Pending {
			pinDraftCard(ctx, s, cur.ID, cardID) // ждёт владельца — не потеряться среди автоотправки
		}
	}
}

// Notify показывает черновик в боте; 0 — бот молчит или не удалось привязать карточку.
func Notify(ctx context.Context, s *config.Settings, d *outbox.Draft, title, note string) int64 {
	id, err := sendDraftCard(ctx, s, d, title, note)
	if err != nil {
		_ = audit.Log(s.AuditPath(), "card_failed", "draft_id", d.ID, "error", err.Error())
		return 0
	}
	box := outbox.New(s.DataDir())
	var attachErr error
	for i := 0; i < 3; i++ {
		if i > 0 {
			sleepCtx(ctx, time.Duration(i)*attachCardRetry)
		}
		if _, attachErr = box.AttachCard(d.ID, id); attachErr == nil {
			break
		}
	}
	if attachErr != nil {
		_ = audit.Log(s.AuditPath(), "card_attach_failed", "draft_id", d.ID, "message_id", id, "error", attachErr.Error())
		// не оставлять в боте бесхозную карточку с активными кнопками, если связь не сохранилась
		_ = botCall(ctx, s, "editMessageReplyMarkup", map[string]any{
			"chat_id":      s.ApprovalChatID,
			"message_id":   id,
			"reply_markup": map[string]any{"inline_keyboard": [][]any{}},
		}, nil)
		return 0
	}
	d.BotMessageID = &id
	_ = audit.Log(s.AuditPath(), "card_sent", "draft_id", d.ID, "message_id", id)
	return id
}

func title(s *config.Settings, d *outbox.Draft) string {
	if d.Leave != nil {
		return leaveTitle()
	}
	t := d.Chat
	if rule, ok := s.Chats[d.Chat]; ok {
		t = rule.Title
	}
	return t + accountMark()
}

// accountMark — у кого из аккаунтов чат (в карточках, пока аккаунтов несколько).
func accountMark() string {
	if !config.Multi() {
		return ""
	}
	return " · аккаунт " + config.AccountName()
}

// card переписывает карточку итогом (строка статуса — в markdown).
func card(ctx context.Context, s *config.Settings, cardID *int64, d *outbox.Draft, status string) {
	if status == "" {
		return // итог напишет тот, кто черновик сейчас отправляет (deliver)
	}
	// итог пишется и тогда, когда вызывающего уже обрывают (служба
	// останавливается): иначе карточка так и висела бы на «Отправляю…»
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if cardID != nil && *cardID != 0 {
		showCard(ctx, s, d, *cardID, status)
		unpinDraftCard(ctx, s, d.ID) // решено — внимание владельца больше не нужно
	}
}

// showCard — показать итог в карточке. Порядок итогов держит номер версии
// из базы (nextCardVersion): его выдают, когда итог появился, — раньше, чем
// путь начнёт ждать лок карточки. Под локом итог не показывается, если
//   - уже принят итог новее (показанный или ждущий): путь мог застрять перед
//     локом или в очереди к нему, а лок не держит порядок пришедших;
//   - он больше не правда о черновике (outcomeFits по свежему черновику из
//     базы): итог могли собрать по старому снимку (refreshFailedCards,
//     автоотправка), а черновик с тех пор, например, ушёл повтором.
//
// Итог сначала принимается (ждёт показа), потом показывается, потом
// отмечается показанным: упади процесс между ними — уборка покажет его, а не
// прежний ждущий поверх. Лок не отпускается между показом и записью: иначе
// уборка успела бы показать прежний итог поверх этого.
func showCard(ctx context.Context, s *config.Settings, d *outbox.Draft, cardID int64, status string) {
	db, err := stateDB(s)
	var ver int64
	if err == nil {
		ver, err = cardVersion(ctx, db, d.ID)
	}
	if err != nil {
		// без номера порядок не проверить и в очередь не поставить — показать
		// этот итог, только если он правда о свежем черновике (иначе старый
		// снимок затёр бы, например, «Отправлено» другого процесса). Не
		// проверить и это — не показывать: «Отправлено» покажет уборка по
		// CardDue, сбои — старт службы (refreshFailedCards)
		_ = audit.Log(s.AuditPath(), "card_version_failed", "draft_id", d.ID, "error", err.Error())
		if unlock, ok := lockCard(ctx, s, d.ID); ok {
			defer unlock()
			if fits, known, snap := freshFits(s, d.ID, status); fits && known {
				if finishCard(ctx, s, cardID, d, title(s, d), status, d.Note) && finalOutcome(status) {
					markCardShown(s, snap)
				}
			}
		}
		return
	}
	unlock, ok := lockCard(ctx, s, d.ID)
	if !ok {
		// и в очередь — только правда о черновике: проверка после выдачи
		// номера, так что итог, собранный по старому снимку, либо уже видит
		// новое состояние и отвергается, либо старше номером того, кто его
		// создал
		// (не прочитался черновик — тоже в очередь: уборка сверит его сама)
		if fits, known, _ := freshFits(s, d.ID, status); fits || !known {
			rememberCard(ctx, s, db, d.ID, cardID, status, ver, false)
		}
		return
	}
	defer unlock()
	if cur, ok, err := cardStates.Get(ctx, db.Q(), d.ID); err == nil && ok && cur.Ver > ver {
		return // уже принят итог новее — этот устарел, пока ждал
	}
	fits, known, snap := freshFits(s, d.ID, status)
	if !known {
		// не сверить — не показывать вслепую, а ждать: уборка (retryCard)
		// сверит итог с черновиком и покажет, если он ещё правда
		rememberCard(ctx, s, db, d.ID, cardID, status, ver, false)
		return
	}
	if !fits {
		_ = audit.Log(s.AuditPath(), "card_stale", "draft_id", d.ID)
		return
	}
	rememberCard(ctx, s, db, d.ID, cardID, status, ver, false) // промежуточный — не ждёт
	shown := finishCard(ctx, s, cardID, d, title(s, d), status, d.Note)
	if shown {
		rememberCard(ctx, s, db, d.ID, cardID, status, ver, true)
		if finalOutcome(status) {
			markCardShown(s, snap)
		}
	}
}

// finalOutcome — окончательный итог (отправлено, отменено, протухло): его
// показ снимает CardDue. Сверку с черновиком он уже прошёл (freshFits).
func finalOutcome(status string) bool {
	return strings.HasPrefix(status, "✅") || strings.HasPrefix(status, "✋") || strings.HasPrefix(status, "⌛")
}

// markCardShown — окончательный итог в карточке: снять у черновика CardDue,
// но только тот, что был при сверке (snap — черновик, с которым итог
// сверен): пока шёл показ, статус мог смениться (протухшее ушло — MarkSent
// поставил новый CardDue), и новый итог тогда ещё ждёт показа.
func markCardShown(s *config.Settings, snap *outbox.Draft) {
	if snap == nil {
		return
	}
	if err := outbox.New(s.DataDir()).CardShownIf(snap.ID, snap.Status, snap.CardDueAt); err != nil {
		_ = audit.Log(s.AuditPath(), "card_due_failed", "draft_id", snap.ID, "error", err.Error())
	}
}

// showDueCards — окончательный итог (отправлено, отменено, протухло) в
// карточки, где его так и не показали (CardDue): процесс умер между
// отметкой и карточкой или ни база, ни Bot API тогда не ответили. Свежие
// (до recoverOrphansAfter) не трогаем — их карточку сейчас показывает тот,
// кто менял статус.
func showDueCards(ctx context.Context, s *config.Settings) {
	drafts, err := outbox.New(s.DataDir()).List("")
	if err != nil {
		return
	}
	for _, d := range drafts {
		if ctx.Err() != nil {
			return
		}
		if !d.CardDue || d.BotMessageID == nil || !isFinal(d.Status) || (d.Status == outbox.Sent && d.MessageID == nil) {
			continue
		}
		since := d.CardDueAt // когда статус стал окончательным
		if d.Status == outbox.Sent && d.SentAt != nil {
			since = *d.SentAt
		}
		if at, err := time.Parse(time.RFC3339, since); err == nil && time.Since(at) < recoverOrphansAfter {
			continue
		}
		_ = audit.Log(s.AuditPath(), "card_due_shown", "draft_id", d.ID, "status", d.Status)
		card(ctx, s, d.BotMessageID, d, finalSummary(s, d))
	}
}

// freshFits — итог status всё ещё правда о черновике id (по базе): fits.
// known — удалось ли это узнать (черновика нет — узнали: показывать некуда;
// базу не прочесть — не узнали, и показывать вслепую нельзя).
// snap — черновик, с которым сверено.
func freshFits(s *config.Settings, id, status string) (fits, known bool, snap *outbox.Draft) {
	d, err := outbox.New(s.DataDir()).Get(id)
	var nf *outbox.NotFound
	if errors.As(err, &nf) {
		return false, true, nil // черновика нет — итог не о чем показывать
	}
	if err != nil {
		return false, false, nil
	}
	return outcomeFits(s, status, d), true, d
}

// outcomeFits — подходит ли итог status (по его значку) к состоянию
// черновика d: «Отправлено» — только отправленному (и ушедшему, чья
// отметка ещё не легла в базу, — sent-unsaved: для него в базе approved, но
// ни «Отправляю…», ни «Не отправлено» уже не правда), «Отправляю…» — только
// одобренному (ещё не ушедшему), «Не отправлено» — только одобренному и
// только о том сбое, что записан у него сейчас (status несёт его текст:
// deliver пишет в карточку ровно то, что записал MarkSendError), —
// сбой прошлой попытки после нового повтора уже неправда. «Отменено» —
// отменённому, «Протухло» — протухшему. Прочие итоги не проверяются.
func outcomeFits(s *config.Settings, status string, d *outbox.Draft) bool {
	_, unsaved := unsavedSent(s, d.ID) // ушло, отметка ещё не легла в базу
	switch {
	case strings.HasPrefix(status, "✅"):
		return unsaved || d.Status == outbox.Sent
	case strings.HasPrefix(status, "⚠️"):
		// сбой не записался (MarkSendError не смог) — сверять не с чем.
		// Текст в базе мог быть обрезан, а экранирование посимвольное:
		// экранированный обрезок — начало экранированного целого
		return !unsaved && d.Status == outbox.Approved && (d.SendError == nil || strings.Contains(status, bot.MDEscape(*d.SendError)))
	case intermediate(status):
		return !unsaved && d.Status == outbox.Approved
	case strings.HasPrefix(status, "✋"):
		return d.Status == outbox.Cancelled
	case strings.HasPrefix(status, "⌛"):
		return d.Status == outbox.Expired || d.IsExpired(time.Now())
	}
	return true
}

// lockCard — итог в карточку одного черновика показывают по одному, во всех
// процессах профиля (card и уборка retryCards): иначе уборка показала бы
// прежний итог поверх нового. Лок — блокировка ОС на файле data/cards/<id>,
// сетевой вызов — под ним, но вне транзакции базы. Не дождались — итог не
// показан (уйдёт в очередь).
func lockCard(ctx context.Context, s *config.Settings, draftID string) (func(), bool) {
	dir := filepath.Join(s.DataDir(), "cards")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, false
	}
	l := lock.New(filepath.Join(dir, draftID), cardLockWait)
	if err := l.Acquire(ctx); err != nil {
		_ = audit.Log(s.AuditPath(), "card_lock_failed", "draft_id", draftID, "error", err.Error())
		return nil, false
	}
	return l.Release, true
}

// cardLockWait — сколько ждать, пока другой путь покажет итог той же карточки
// (тесты сокращают).
var cardLockWait = 30 * time.Second

// intermediate — промежуточный итог («Отправляю…»): за ним всегда идёт
// окончательный, повторять его незачем.
func intermediate(status string) bool { return strings.HasPrefix(status, "⏳") }

var finishCard = bot.FinishCard // тесты подменяют

// cardState — итоги карточки черновика (таблица card_states, ключ — id
// черновика). Номера версий выдаёт база по порядку появления итогов: часы
// процессов для этого не годятся — их поправляют и назад. Запись живёт, пока
// жив черновик, и после показа: по ней отвергается итог, опоздавший к локу.
type cardState struct {
	Card   int64  `json:"card,omitempty"`
	Status string `json:"status,omitempty"` // итог версии Ver
	Ver    int64  `json:"ver"`              // последний принятый итог
	Next   int64  `json:"next"`             // последний выданный номер
	Shown  bool   `json:"shown"`            // итог Ver уже в карточке
}

// pending — принятый итог ещё не показан: уборка повторит.
func (c cardState) pending() bool { return !c.Shown && c.Status != "" }

var cardStates = store.NewTable[cardState](store.TCardStates)

// editCardState — прочитать, решить и записать состояние карточки одной
// транзакцией (между процессами — тоже).
func editCardState(ctx context.Context, db *store.DB, id string, fn func(cur cardState, ok bool) (cardState, bool)) error {
	return db.Write(ctx, func(tx *sql.Tx) error {
		cur, ok, err := cardStates.Get(ctx, tx, id)
		if err != nil {
			return err
		}
		next, write := fn(cur, ok)
		if !write {
			return nil
		}
		return cardStates.Put(ctx, tx, id, next)
	})
}

// nextCardVersion — номер для нового итога карточки черновика id.
var cardVersion = nextCardVersion // тесты подменяют

func nextCardVersion(ctx context.Context, db *store.DB, id string) (int64, error) {
	var v int64
	err := editCardState(ctx, db, id, func(cur cardState, ok bool) (cardState, bool) {
		if !ok {
			cur.Shown = true // ждущего показа итога нет
		}
		cur.Next = max(cur.Next, cur.Ver) + 1
		v = cur.Next
		return cur, true
	})
	return v, err
}

// rememberCard — принять итог версии ver: показан — он теперь в карточке (и
// снимает прежний ждущий); не показан — ждёт, retryCards покажет, когда Bot
// API ответит, — иначе карточка так и висела бы на «Отправляю…». Итог старше
// уже принятого не принимается: новый главнее, даже если тот ещё не показан.
func rememberCard(ctx context.Context, s *config.Settings, db *store.DB, draftID string, cardID int64, status string, ver int64, shown bool) {
	err := editCardState(ctx, db, draftID, func(cur cardState, _ bool) (cardState, bool) {
		if cur.Ver > ver {
			return cur, false
		}
		if !shown && intermediate(status) {
			return cur, false // промежуточный не повторяем, прежний ждущий — главнее
		}
		cur.Card, cur.Status, cur.Ver, cur.Shown = cardID, status, ver, shown
		cur.Next = max(cur.Next, ver)
		return cur, true
	})
	if err != nil {
		_ = audit.Log(s.AuditPath(), "card_pending_failed", "draft_id", draftID, "error", err.Error())
	}
}

// retryCards — уборка службы: показать итоги, которые не показались, и
// забыть карточки удалённых черновиков.
func retryCards(ctx context.Context, s *config.Settings) {
	db, err := stateDB(s)
	if err != nil {
		return
	}
	_ = db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM "+store.TCardStates+" WHERE key NOT IN (SELECT id FROM drafts)")
		return err
	})
	states, err := cardStates.All(ctx, db.Q())
	if err != nil {
		return
	}
	box := outbox.New(s.DataDir())
	for id, st := range states {
		if ctx.Err() != nil {
			return
		}
		if st.pending() {
			retryCard(ctx, s, db, box, id)
		}
	}
}

// retryCard — показать ждущий итог черновика id. Состояние перечитывается
// под локом карточки (его мог поменять card в другом процессе), а показанным
// отмечается, только если принятый итог всё тот же: новый, пришедший позже,
// уборка не трогает.
func retryCard(ctx context.Context, s *config.Settings, db *store.DB, box *outbox.Outbox, id string) {
	unlock, ok := lockCard(ctx, s, id)
	if !ok {
		return
	}
	defer unlock()
	st, ok, err := cardStates.Get(ctx, db.Q(), id)
	if err != nil || !ok || !st.pending() {
		return
	}
	d, err := box.Get(id)
	var nf *outbox.NotFound
	if errors.As(err, &nf) {
		_ = db.Write(ctx, func(tx *sql.Tx) error { return cardStates.Delete(ctx, tx, id) }) // черновика нет — и карточку держать незачем
		return
	}
	if err != nil {
		return
	}
	if !outcomeFits(s, st.Status, d) {
		// ждущий итог больше не правда (черновик с тех пор ушёл, отменён):
		// не показывать; свой итог новое состояние покажет само
		_ = editCardState(ctx, db, id, func(cur cardState, ok bool) (cardState, bool) {
			if !ok || cur.Ver != st.Ver {
				return cur, false
			}
			cur.Status = ""
			return cur, true
		})
		_ = audit.Log(s.AuditPath(), "card_stale", "draft_id", id)
		return
	}
	if !finishCard(ctx, s, st.Card, d, title(s, d), st.Status, d.Note) {
		return
	}
	_ = editCardState(ctx, db, id, func(cur cardState, ok bool) (cardState, bool) {
		if !ok || cur.Ver != st.Ver {
			return cur, false
		}
		cur.Shown = true
		return cur, true
	})
	_ = audit.Log(s.AuditPath(), "card_recovered", "draft_id", id, "message_id", st.Card)
}

var sendClaimed = deliverClaimed // тесты подменяют

// retryPause — пауза перед повтором того, что точно не дошло (тесты сокращают).
var retryPause = 15 * time.Second

// deliver — отправить одобренный черновик и вернуть строку итога для карточки.
// Человек уже нажал «Отправить» (или окно отмены закрылось): временные сбои
// переживаем сами, прежде чем сдаваться и звать агента.
//
// Черновик, который уже отправляет другой путь (этот или другой процесс),
// не отправляется второй раз: deliver сразу возвращает "" и карточку не
// трогает — итог в неё пишет тот, кто отправляет (deliver — через своего
// вызывающего, DeliverApproved — сам). Ждать его не нужно: ожидание держало
// бы разбор кнопок и следующие черновики.
//
// Черновик, который уже не approved (его успели отправить, отменить, он
// протух), не отправляется: итог — по его статусу.
//
// Черновик, у которого уже записан сбой, сам по себе не отправляется
// (кнопка, автоотправка, досылка): сбой мог случиться после того, как часть
// ушла. Проверка — по черновику, прочитанному вместе с захватом, а не по
// списку, с которого вызывающий начинал: пока он шёл, другой путь мог
// отправить часть и записать отказ. Повтор после сбоя — только явный
// (tg_send_draft → DeliverApproved).
func deliver(ctx context.Context, s *config.Settings, draftID, by string) string {
	box := outbox.New(s.DataDir())
	claim, cur, err := box.ClaimSend(draftID)
	switch {
	case errors.Is(err, outbox.ErrSending):
		_ = audit.Log(s.AuditPath(), "send_already_running", "draft_id", draftID, "by", by)
		return ""
	case err != nil:
		// без захвата отправлять нельзя: другой процесс мог бы отправить тот же
		// черновик; сбой виден, повтор — tg_send_draft
		msg := "не удалось взять черновик в отправку: " + err.Error()
		_, _ = box.MarkSendError(draftID, msg)
		return "⚠️ **Не отправлено** — " + bot.MDEscape(msg)
	case claim == nil:
		_ = audit.Log(s.AuditPath(), "send_skipped", "draft_id", draftID, "by", by, "status", cur.Status)
		return finalSummary(s, cur)
	}
	defer claim.Release()
	if cur.SendError != nil {
		_ = audit.Log(s.AuditPath(), "send_skipped_failed", "draft_id", draftID, "by", by, "error", *cur.SendError)
		return ""
	}
	if claim.Retry {
		if _, sent := unsavedSent(s, draftID); sent {
			return "" // ушло, отметку допишет уборка (finishUnsaved)
		}
		// прошлая попытка прервалась без итога (процесс умер, не записалась
		// ошибка или отметка): сообщение могло уйти частью или целиком —
		// повторять вслепую нельзя, решает человек или агент
		msg := "прошлая попытка отправки прервалась без итога — сообщение могло уйти частью или целиком. " +
			"Проверь чат; повторить — tg_send_draft"
		if cur.ScheduleAt != nil {
			msg = "прошлая попытка отправки прервалась без итога. " + scheduleCheck
		}
		_ = audit.Log(s.AuditPath(), "send_uncertain", "draft_id", draftID, "by", by)
		if _, err := box.MarkSendError(draftID, msg); err != nil {
			_ = audit.Log(s.AuditPath(), "mark_error_failed", "draft_id", draftID, "error", err.Error())
		}
		return "⚠️ **Не отправлено автоматически** — " + bot.MDEscape(msg)
	}
	var (
		result    *omap.Map
		errMsg    string
		uncertain bool // последняя попытка могла дойти
	)
	for attempt := 1; attempt <= 3; attempt++ {
		r, err := sendClaimed(ctx, s, draftID, by)
		if err == nil {
			result = r
			break
		}
		errMsg, uncertain = fmt.Sprintf("%s: %v", errName(err), err), maybeSent(err)
		var (
			d *Denied
			u *Uncertain
		)
		// запрет (чат закрыт, статус не тот, часть ушла) — повтор не поможет;
		// могло уйти (обрыв после начала отправки) — повтор задвоил бы.
		// Повторяем только то, что точно не дошло (NotSent) или без отправки
		if errors.As(err, &d) || errors.As(err, &u) {
			break
		}
		_ = audit.Log(s.AuditPath(), "send_failed", "draft_id", draftID, "attempt", attempt, "error", err.Error())
		if scheduleMissed(cur) {
			break // к назначенному времени уже не успеть
		}
		if attempt < 3 {
			select {
			case <-ctx.Done():
				attempt = 3
			case <-time.After(retryPause):
			}
		}
	}
	if result == nil {
		// сбой мог случиться уже после отправки — тогда «Не отправлено» было бы враньём
		if d, err := box.Get(draftID); err == nil && d.Status == outbox.Sent && d.MessageID != nil {
			result = omap.New().Set("sent", true).Set("message_id", *d.MessageID)
		}
	}
	if result == nil {
		if errMsg == "" {
			errMsg = "неизвестная ошибка"
		}
		if _, err := box.MarkSendError(draftID, errMsg, uncertain); err != nil {
			_ = audit.Log(s.AuditPath(), "mark_error_failed", "draft_id", draftID, "error", err.Error())
		}
		return "⚠️ **Не отправлено** — " + bot.MDEscape(errMsg)
	}
	mid, _ := result.Get("message_id")
	if d, err := box.Get(draftID); err == nil {
		return sentSummary(s, d, mid)
	}
	return fmt.Sprintf("✅ **Отправлено** в %s (id %v)", time.Now().Format("15:04"), mid)
}

func errName(err error) string {
	var (
		d *Denied
		b *lock.Busy
	)
	var u *Uncertain
	switch {
	case errors.As(err, &d):
		return "Denied"
	case errors.As(err, &u):
		return "Uncertain"
	case errors.As(err, &b):
		return "SessionBusy"
	}
	return "Error"
}

// ownsUpdates — этот аккаунт сам разбирает апдейты своего бота. У общего бота
// их разбирает основная служба: второй getUpdates сорвал бы её.
func ownsUpdates(s *config.Settings) bool { return s.BotReady() && !s.SharedBot }

// retryable — решение владельца не принято из-за сбоя (паника, база,
// служба аккаунта не ответила), а не по существу: разбор нажатия надо
// повторить (Pump не сдвигает смещение за ним).
type retryable struct{ err error }

func (r retryable) Error() string { return r.err.Error() }
func (r retryable) Unwrap() error { return r.err }

// isRetry — сбой, после которого нажатие надо разобрать снова.
func isRetry(err error) bool {
	var r retryable
	return errors.As(err, &r)
}

// refusal — ошибка изменения черновика: отказ по существу (BadState —
// статус уже другой, ErrSending — его сейчас отправляют) решён, прочее —
// сбой, повторить.
func refusal(err error) error {
	var bs *outbox.BadState
	if errors.As(err, &bs) || errors.Is(err, outbox.ErrSending) {
		return nil
	}
	return retryable{err}
}

var (
	answerCallback      = bot.AnswerCallback // тесты подменяют
	callAccountCallback = func(ctx context.Context, account string, q *bot.CallbackQuery) error {
		return accounts.Call(ctx, account, "callback", q, nil)
	}
)

// HandleCallback — нажатие кнопки под карточкой. Ошибка (retryable) —
// решение не принято из-за сбоя: нажатие надо разобрать снова.
func HandleCallback(ctx context.Context, s *config.Settings, q *bot.CallbackQuery) (err error) {
	defer func() {
		if r := recover(); r != nil {
			_ = audit.Log(s.AuditPath(), "callback_failed", "error", fmt.Sprint(r))
			err = retryable{fmt.Errorf("паника: %v", r)}
		}
	}()
	data := q.Data
	acct, rest := config.SplitCallback(data)
	// «@work|…» — кнопка аккаунта work под общим ботом: проверяем владельца
	// и передаём его службе
	if acct != "" && !config.IsOwnAccount(acct) {
		target := config.FindAccount(acct)
		if target == "" {
			answerCallback(ctx, s, q.ID, "Аккаунта "+acct+" больше нет.")
			return nil
		}
		expected := config.ApprovalChatIDOf(target)
		if !config.SharesBotWith(target, config.AccountName()) || expected == 0 || q.From.ID != expected {
			answerCallback(ctx, s, q.ID, "Эта кнопка не для вас.")
			_ = audit.Log(s.AuditPath(), "callback_rejected", "sender", q.From.ID, "account", target, "data", data)
			return nil
		}
		return passCallback(ctx, s, q, target)
	}
	if acct != "" {
		data = rest
		q.Data = rest
	}
	if strings.HasPrefix(data, "am:") {
		if len(menuAccountsForChat(s, q.From.ID)) == 0 {
			answerCallback(ctx, s, q.ID, "Эта кнопка не для вас.")
			_ = audit.Log(s.AuditPath(), "callback_rejected", "sender", q.From.ID, "data", data)
			return
		}
		handleAutoMenuCallback(ctx, s, q) // фильтр и страницы меню /auto
		return
	}
	if strings.HasPrefix(data, "n:") {
		accts := menuAccountsForChat(s, q.From.ID)
		if len(accts) == 0 {
			answerCallback(ctx, s, q.ID, "Эта кнопка не для вас.")
			_ = audit.Log(s.AuditPath(), "callback_rejected", "sender", q.From.ID, "data", data)
			return
		}
		handleNotesCallback(ctx, s, q, accts) // заметки к аккаунтам (/notes)
		return
	}
	if s.ApprovalChatID == 0 || q.From.ID != s.ApprovalChatID {
		answerCallback(ctx, s, q.ID, "Эта кнопка не для вас.")
		_ = audit.Log(s.AuditPath(), "callback_rejected", "sender", q.From.ID, "data", data)
		return
	}
	if strings.HasPrefix(data, "s:") {
		handleAutoCallback(ctx, s, q) // переключатель автоотправки (/auto)
		return
	}
	if strings.HasPrefix(data, "a:") {
		err = handleAccessCallback(ctx, s, q) // запрос доступа к чату
		return
	}
	if data == upstreamAck {
		err = handleUpstreamCallback(ctx, s, q) // «Разобрано» под карточкой обновления
		return
	}
	if !strings.HasPrefix(data, "d:") {
		return
	}
	parts := strings.SplitN(data, ":", 3)
	for len(parts) < 3 {
		parts = append(parts, "")
	}
	draftID, verdict := parts[1], parts[2]
	box := outbox.New(s.DataDir())
	d, gerr := box.Get(draftID)
	if gerr != nil {
		var nf *outbox.NotFound
		if !errors.As(gerr, &nf) {
			err = retryable{gerr}
			return
		}
		bot.AnswerCallback(ctx, s, q.ID, "Черновик не найден.")
		return
	}
	// Под rich-сообщением callback может прийти без message — id карточки и
	// так записан в черновике при её отправке.
	var fromCallback *int64
	if q.Message != nil {
		fromCallback = &q.Message.MessageID
	}
	if !samePtr(fromCallback, d.BotMessageID) {
		_ = audit.Log(s.AuditPath(), "callback_card_mismatch", "draft_id", draftID, "from_callback", fromCallback,
			"stored", d.BotMessageID)
	}
	cardID := d.BotMessageID
	if cardID == nil {
		cardID = fromCallback
	}

	// «Отправить сейчас» у автоотправки идёт обычным путём ниже: Approve
	// принимает и scheduled, а таймер после этого черновик уже не тронет.
	if d.Status == outbox.Scheduled && verdict == "no" {
		if _, cerr := box.Cancel(draftID, fmt.Sprintf("telegram_button:%d", q.From.ID)); cerr != nil {
			if err = refusal(cerr); err != nil {
				return
			}
			bot.AnswerCallback(ctx, s, q.ID, "Поздно — уже отправляется.")
			return
		}
		attach.Drop(s, draftID)
		_ = audit.Log(s.AuditPath(), "reject", "draft_id", draftID, "chat", d.Chat, "by", "telegram_button")
		bot.AnswerCallback(ctx, s, q.ID, "Отменено.")
		card(ctx, s, cardID, d, "✋ **Отменено** — сообщение не ушло.")
		return
	}
	if d.Status == outbox.Approved {
		// его сейчас отправляет другой путь — итог в карточку напишет он
		bot.AnswerCallback(ctx, s, q.ID, "Уже отправляется.")
		return
	}
	if isFinal(d.Status) {
		// кнопки остались (карточку не обновили) — показать настоящий итог
		bot.AnswerCallback(ctx, s, q.ID, "Уже "+d.Status+".")
		card(ctx, s, cardID, d, finalSummary(s, d))
		return
	}
	if d.IsExpired(time.Now()) {
		bot.AnswerCallback(ctx, s, q.ID, "Черновик протух.")
		card(ctx, s, cardID, d, "⌛ **Протухло** — агент готовил это давно.")
		return
	}

	var summary string
	if verdict == "ok" {
		if _, aerr := box.Approve(draftID, fmt.Sprintf("telegram_button:%d", q.From.ID)); aerr != nil {
			if err = refusal(aerr); err != nil {
				return
			}
			bot.AnswerCallback(ctx, s, q.ID, aerr.Error())
			return
		}
		_ = audit.Log(s.AuditPath(), "approve", "draft_id", draftID, "chat", d.Chat, "by", "telegram_button")
		bot.AnswerCallback(ctx, s, q.ID, "Отправляю…")
		// кнопки убираем сразу: отправка может занять секунды, а повторное
		// нажатие за это время сбивает с толку
		card(ctx, s, cardID, d, "⏳ **Отправляю…**")
		summary = deliver(ctx, s, draftID, "telegram_button")
	} else {
		if _, cerr := box.Cancel(draftID, fmt.Sprintf("telegram_button:%d", q.From.ID)); cerr != nil {
			if err = refusal(cerr); err != nil {
				return
			}
			bot.AnswerCallback(ctx, s, q.ID, cerr.Error())
			return
		}
		attach.Drop(s, draftID)
		_ = audit.Log(s.AuditPath(), "reject", "draft_id", draftID, "chat", d.Chat, "by", "telegram_button")
		bot.AnswerCallback(ctx, s, q.ID, "Отклонено.")
		summary = "✋ **Отклонено** — сообщение не ушло."
	}
	card(ctx, s, cardID, d, summary)
	return
}

// passCallback — отдать нажатие службе аккаунта acct (без неё — дочернему
// процессу того аккаунта).
// Не передалось (служба аккаунта и его процесс не ответили) — retryable:
// нажатие разберётся снова, а не потеряется.
func passCallback(ctx context.Context, s *config.Settings, q *bot.CallbackQuery, acct string) error {
	name := config.FindAccount(acct)
	if name == "" {
		answerCallback(ctx, s, q.ID, "Аккаунта "+acct+" больше нет.")
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Minute) // «Отправить» ждёт отправки
	defer cancel()
	if err := callAccountCallback(cctx, name, q); err != nil {
		_ = audit.Log(s.AuditPath(), "callback_pass_failed", "account", name, "error", err.Error())
		return retryable{err}
	}
	return nil
}

func samePtr(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// CloseCard гасит карточку, если черновик решили мимо кнопок.
func CloseCard(ctx context.Context, s *config.Settings, draftID string, result *omap.Map, summary string) {
	d, err := outbox.New(s.DataDir()).Get(draftID)
	if err != nil {
		return
	}
	if summary == "" {
		var mid any
		if result != nil {
			mid, _ = result.Get("message_id")
		}
		summary = fmt.Sprintf("✅ **Отправлено** в %s (id %v)", time.Now().Format("15:04"), mid)
		if d.Leave != nil {
			summary = leaveSummary(d)
		} else if d.ScheduleAt != nil {
			summary = sentSummary(s, d, mid)
		}
	}
	card(ctx, s, d.BotMessageID, d, summary)
}

// ── автоотправка ─────────────────────────────────────────────────────────

var (
	sendingDue sync.Mutex
	inService  = tgc.InService // тесты подменяют
	autoSend   = newAutoSendDispatcher()
)

type autoSendItem struct {
	s      *config.Settings
	load   func() (*config.Settings, error)
	d      *outbox.Draft
	by     string
	budget time.Duration // 0 — без отдельного таймаута (ctx службы)
}

// autoSendDispatcher — асинхронная очередь автоотправки в службе: долгая
// загрузка файлов в один чат не задерживает сообщения в другие чаты, а
// сообщения в один и тот же чат по-прежнему уходят по порядку (FIFO).
type autoSendDispatcher struct {
	mu     sync.Mutex
	queues map[string][]autoSendItem // ключ: DataDir + "\x00" + chat
	queued map[string]struct{}       // ключ: DataDir + "\x00" + draftID
	wg     sync.WaitGroup
}

func newAutoSendDispatcher() *autoSendDispatcher {
	return &autoSendDispatcher{
		queues: map[string][]autoSendItem{},
		queued: map[string]struct{}{},
	}
}

func autoSendChatKey(s *config.Settings, chat string) string {
	return filepath.Clean(s.DataDir()) + "\x00" + chat
}

func autoSendDraftKey(s *config.Settings, draftID string) string {
	return filepath.Clean(s.DataDir()) + "\x00" + draftID
}

// enqueue ставит черновик в очередь своего чата; вернёт false, если он уже в ней.
func (p *autoSendDispatcher) enqueue(ctx context.Context, item autoSendItem) bool {
	if item.load == nil {
		snap := item.s
		item.load = func() (*config.Settings, error) { return snap, nil }
	}
	if item.by == "" {
		item.by = "auto_send"
	}
	chatKey := autoSendChatKey(item.s, item.d.Chat)
	draftKey := autoSendDraftKey(item.s, item.d.ID)
	p.mu.Lock()
	if _, exists := p.queued[draftKey]; exists {
		p.mu.Unlock()
		return false
	}
	p.queued[draftKey] = struct{}{}
	q, active := p.queues[chatKey]
	p.queues[chatKey] = append(q, item)
	if !active {
		p.wg.Add(1)
		go p.runChat(ctx, chatKey)
	}
	p.mu.Unlock()
	return true
}

func (p *autoSendDispatcher) runChat(ctx context.Context, chatKey string) {
	defer p.wg.Done()
	for {
		p.mu.Lock()
		q := p.queues[chatKey]
		if len(q) == 0 {
			delete(p.queues, chatKey)
			p.mu.Unlock()
			return
		}
		item := q[0]
		p.queues[chatKey] = q[1:]
		p.mu.Unlock()

		reloadFailed := false
		func() {
			defer func() {
				if r := recover(); r != nil {
					_ = audit.Log(item.s.AuditPath(), "auto_send_panic", "draft_id", item.d.ID, "error", fmt.Sprint(r))
				}
				p.mu.Lock()
				delete(p.queued, autoSendDraftKey(item.s, item.d.ID))
				if reloadFailed {
					// чтобы не нарушить FIFO в чате, сбрасываем хвост очереди этого чата:
					// все оставшиеся approved-черновики дошлёт recoverApproved в порядке seq
					for _, rest := range p.queues[chatKey] {
						delete(p.queued, autoSendDraftKey(rest.s, rest.d.ID))
					}
					delete(p.queues, chatKey)
				}
				p.mu.Unlock()
			}()
			if ctx.Err() != nil {
				return
			}
			// перечитываем настройки перед отправкой: пока очередь чата ждала
			// загрузки файлов, владелец мог убрать чат из белого списка или
			// снять право на отправку. Ошибка чтения — оставляем approved для досылки.
			fresh, err := item.load()
			if err != nil {
				reloadFailed = true
				_ = audit.Log(item.s.AuditPath(), "auto_send_reload_failed", "draft_id", item.d.ID, "error", err.Error())
				return
			}
			dctx := ctx
			var cancel context.CancelFunc
			if item.budget > 0 {
				dctx, cancel = context.WithTimeout(ctx, item.budget)
				defer cancel()
			}
			deliverAutoSend(dctx, fresh, item.d, item.by, true)
		}()
		if reloadFailed {
			return
		}
	}
}

func (p *autoSendDispatcher) isQueued(s *config.Settings, draftID string) bool {
	p.mu.Lock()
	_, ok := p.queued[autoSendDraftKey(s, draftID)]
	p.mu.Unlock()
	return ok
}

func (p *autoSendDispatcher) wait() { p.wg.Wait() }

func deliverAutoSend(ctx context.Context, s *config.Settings, d *outbox.Draft, by string, asyncCard bool) {
	summary := deliver(ctx, s, d.ID, by)
	// карточку — после отправки, а в службе ещё и в стороне: подвисший
	// Bot API не должен задерживать ни это сообщение, ни следующие.
	// Короткоживущий send-due обновляет её сам — иначе не успеет до выхода.
	update := func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		card(cctx, s, d.BotMessageID, d, summary)
	}
	if asyncCard {
		go update()
	} else {
		update()
	}
}

// enqueueInterruptedForChat — перед постановкой нового черновика автоотправки
// в чат поставить в его же очередь более старые approved-черновики автоотправки
// от прошлой службы, если уборка при старте ещё не успела до них дойти.
// skip — id черновиков из текущей пачки ClaimDue, чтобы они не попали сюда
// в секунду старта службы (у ApprovedAt точность до секунды).
func enqueueInterruptedForChat(ctx context.Context, s *config.Settings, loader func() (*config.Settings, error), chat string, skip map[string]bool) {
	drafts, err := outbox.New(s.DataDir()).List(outbox.Approved)
	if err != nil {
		return
	}
	for _, d := range drafts {
		if skip[d.ID] || d.Chat != chat || d.ApprovedBy() != "auto_send" || d.SendError != nil || !approvedBefore(d, processStarted) {
			continue
		}
		if autoSend.enqueue(ctx, autoSendItem{
			s:      s,
			load:   loader,
			d:      d,
			by:     "auto_send (дослано после перезапуска службы)",
			budget: recoverBudget,
		}) {
			_ = audit.Log(s.AuditPath(), "recover_interrupted", "draft_id", d.ID, "chat", d.Chat, "why", "дослано после перезапуска службы")
		}
	}
}

// SendDue — отправить запланированные черновики, чьё время пришло. Захват
// идёт под локом очереди, поэтому черновик уйдёт ровно один раз, сколько бы
// процессов ни пытались. В службе отправка уходит в фоновые воркеры по чатам,
// чтобы долгая загрузка в один чат не тормозила автоотправку в другие.
func SendDue(ctx context.Context, s *config.Settings) {
	sendDueWith(ctx, s, nil)
}

func sendDueWith(ctx context.Context, s *config.Settings, loader func() (*config.Settings, error)) {
	if inService() {
		due, err := outbox.New(s.DataDir()).ClaimDue(time.Now())
		if err != nil {
			_ = audit.Log(s.AuditPath(), "auto_send_claim_failed", "error", err.Error())
			return
		}
		current := make(map[string]bool, len(due))
		for _, d := range due {
			current[d.ID] = true
		}
		checked := map[string]bool{}
		for _, d := range due {
			if !checked[d.Chat] {
				checked[d.Chat] = true
				enqueueInterruptedForChat(ctx, s, loader, d.Chat, current)
			}
			_ = audit.Log(s.AuditPath(), "approve", "draft_id", d.ID, "chat", d.Chat, "by", "auto_send")
			autoSend.enqueue(ctx, autoSendItem{s: s, load: loader, d: d, by: "auto_send"})
		}
		return
	}
	sendingDue.Lock()
	defer sendingDue.Unlock()
	due, err := outbox.New(s.DataDir()).ClaimDue(time.Now())
	if err != nil {
		_ = audit.Log(s.AuditPath(), "auto_send_claim_failed", "error", err.Error())
		return
	}
	for _, d := range due {
		_ = audit.Log(s.AuditPath(), "approve", "draft_id", d.ID, "chat", d.Chat, "by", "auto_send")
		deliverAutoSend(ctx, s, d, "auto_send", false)
	}
}

// RunAutoSend — служба: досылать автоотправку точно в срок. Отдельно от
// разбора кнопок: getUpdates при подвисшей сети стоит до таймаута, и
// автоотправка из его цикла опаздывала на минуту.
func RunAutoSend(ctx context.Context, loader func() (*config.Settings, error)) {
	defer autoSend.wait()
	var swept time.Time
	for ctx.Err() == nil {
		// черновик могут создать в любой момент — смотрим очередь дважды в секунду
		sleepCtx(ctx, 500*time.Millisecond)
		s, err := loader()
		if err != nil {
			continue
		}
		if next, err := outbox.New(s.DataDir()).NextDue(); err == nil && next != nil && !time.Now().Before(*next) {
			sendDueWith(ctx, s, loader)
		}
		maybeSweep(ctx, s, &swept) // карточки, недосланное, запросы без карточки
	}
}

// ScheduleLocal — если службы нет, автоотправку дошлёт отдельный процесс
// `tgw send-due`: процесс вызова инструмента живёт только до ответа агенту.
// Слушатель, если есть, отправит сам — захват под локом не даст отправить дважды.
func ScheduleLocal(s *config.Settings, d *outbox.Draft) {
	if d.SendAt == nil || svc.Up(context.Background()) || lock.Held(s.UpdatesLockPath()) {
		return
	}
	if err := spawnSendDue(); err != nil {
		_ = audit.Log(s.AuditPath(), "auto_send_spawn_failed", "draft_id", d.ID, "error", err.Error())
	}
}

// SendDueLoop — ждать ближайшую автоотправку, отправить, и так пока
// запланированное не кончится.
func SendDueLoop(ctx context.Context, loader func() (*config.Settings, error)) error {
	for ctx.Err() == nil {
		if svc.Up(ctx) {
			return nil // служба запущена — дошлёт сама
		}
		s, err := loader()
		if err != nil {
			return err
		}
		next, err := outbox.New(s.DataDir()).NextDue()
		if err != nil {
			return err
		}
		if next == nil {
			return nil
		}
		delay := time.Until(*next) + 500*time.Millisecond
		if delay < 500*time.Millisecond {
			delay = 500 * time.Millisecond
		}
		sleepCtx(ctx, delay)
		SendDue(ctx, s)
	}
	return ctx.Err()
}

// ── разбор апдейтов ──────────────────────────────────────────────────────

// getUpdates — опрос апдейтов Bot API (тесты подменяют).
var getUpdates = bot.GetUpdates

// Pump качает апдейты, пока не истечёт время или не сработает stop.
// Вызывается только тем, кто держит лок на getUpdates. Попутно отправляет
// запланированные черновики, чьё время пришло.
func Pump(ctx context.Context, s *config.Settings, until time.Time, stop func() bool) {
	if s.SharedBot {
		return // апдейты общего бота — забота основной службы
	}
	if _, err := stateDB(s); err != nil {
		// Нельзя опрашивать Bot API, если state.db не открылась: offset=0 и
		// потеря записи смещения позволили бы повторно применить нажатие владельца.
		_ = audit.Log(s.AuditPath(), "poll_failed", "error", err.Error())
		if rem := time.Until(until); rem > 0 {
			sleepCtx(ctx, min(5*time.Second, rem))
		}
		return
	}
	offset := readOffset(s)
	for time.Now().Before(until) {
		if ctx.Err() != nil {
			return
		}
		if stop != nil && stop() {
			return
		}
		if !inService() {
			SendDue(ctx, s)
		}
		window := int(time.Until(until).Seconds())
		window = max(1, min(pollTimeout, window))
		// ближайшая автоотправка — не ждём дольше неё (в службе этим занимается RunAutoSend)
		if !inService() {
			if next, err := outbox.New(s.DataDir()).NextDue(); err == nil && next != nil {
				window = max(1, min(window, int(time.Until(*next).Seconds())+1))
			}
		}
		updates, err := getUpdates(ctx, s, offset, window)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			_ = audit.Log(s.AuditPath(), "poll_failed", "error", err.Error())
			sleepCtx(ctx, 5*time.Second)
			continue
		}
		var stalled bool
		if offset, stalled = pumpUpdates(ctx, s, offset, updates); stalled {
			sleepCtx(ctx, retryPauseUpdate) // решение не принялось — повтор чуть погодя
		}
	}
}

// retryPauseUpdate — пауза перед повторным разбором решения, которое не
// принялось из-за сбоя (тесты сокращают).
var retryPauseUpdate = 5 * time.Second

var updateHandler = handleUpdate // тесты подменяют

// pumpUpdates — разобрать пачку апдейтов, вернуть новое смещение. Решения
// владельца (isDecision) сдвигают записанное смещение после разбора,
// остальное — до. Решение не принялось из-за сбоя (retryable) — пачка
// обрывается на нём, смещение за ним не сдвигается (stalled): Telegram
// отдаст его снова. Начатое maxUpdateTries раз — пропускается, а владельцу
// приходит просьба нажать ещё раз: молча оно не теряется.
func pumpUpdates(ctx context.Context, s *config.Settings, offset int64, updates []bot.Update) (int64, bool) {
	for _, u := range updates {
		if u.UpdateID < offset {
			continue // уже разобран
		}
		decision := isDecision(u)
		if decision {
			if tries, lastErr := startInflight(s, offset, u.UpdateID); tries > maxUpdateTries {
				// пропустить — только сказав владельцу: не дошла просьба —
				// нажатие остаётся за смещением, повтор скажет снова
				text := "⚠️ Нажатие кнопки не удалось разобрать"
				if lastErr != "" {
					text += " (" + html.EscapeString(lastErr) + ")"
				}
				notice := text + ". Нажми её ещё раз."
				var sayErrResult error
				if u.CallbackQuery != nil && u.CallbackQuery.From.ID != 0 && u.CallbackQuery.From.ID != s.ApprovalChatID &&
					len(menuAccountsForChat(s, u.CallbackQuery.From.ID)) > 0 {
					sayErrResult = sayToErr(ctx, s, u.CallbackQuery.From.ID, notice)
				} else {
					sayErrResult = sayErr(ctx, s, notice)
				}
				if sayErrResult != nil {
					_ = audit.Log(s.AuditPath(), "bot_update_skip_unsaid", "update_id", u.UpdateID, "error", sayErrResult.Error())
					return offset, true
				}
				_ = audit.Log(s.AuditPath(), "bot_update_skipped", "update_id", u.UpdateID, "tries", tries-1, "error", lastErr)
				offset = u.UpdateID + 1
				writeOffset(s, offset)
				continue
			}
		} else {
			writeOffset(s, u.UpdateID+1)
		}
		err := updateHandler(ctx, s, u)
		if decision && isRetry(err) {
			_ = audit.Log(s.AuditPath(), "callback_retry", "update_id", u.UpdateID, "error", err.Error())
			noteInflightErr(s, u.UpdateID, err)
			return offset, true
		}
		offset = u.UpdateID + 1
		if decision {
			writeOffset(s, offset)
		}
	}
	return offset, false
}

// handleUpdate — разобрать один апдейт бота; паника не роняет службу.
func handleUpdate(ctx context.Context, s *config.Settings, u bot.Update) error {
	var err error
	if u.CallbackQuery != nil {
		err = HandleCallback(ctx, s, u.CallbackQuery) // панику ловит сам
	}
	if u.Message != nil {
		func() {
			defer func() {
				if r := recover(); r != nil {
					_ = audit.Log(s.AuditPath(), "command_failed", "error", fmt.Sprint(r))
				}
			}()
			HandleMessage(ctx, s, u.Message)
		}()
	}
	return err
}

func sleepCtx(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// WaitForDecision — дождаться нажатия кнопки. Работает и с демоном, и без него.
func WaitForDecision(ctx context.Context, s *config.Settings, draftID string, timeout time.Duration) (*omap.Map, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	box := outbox.New(s.DataDir())
	deadline := time.Now().Add(timeout)
	resolved := func() bool {
		d, err := box.Get(draftID)
		if err != nil {
			var nf *outbox.NotFound
			return errors.As(err, &nf)
		}
		// одобрено, но отправка сорвалась — агенту надо знать сразу
		return isFinal(d.Status) || (d.Status == outbox.Approved && d.SendError != nil)
	}
	// A running service owns delivery. Observers must not enter SendDue:
	// its mutex covers the whole upload batch and may be held for minutes.
	serviceUp := tgc.InService() || svc.Up(ctx)
	updates := lock.New(s.UpdatesLockPath(), 500*time.Millisecond)
	if !serviceUp && ownsUpdates(s) && updates.Acquire(ctx) == nil {
		// службы нет — качаем апдейты бота сами, пока ждём
		Pump(ctx, s, deadline, resolved)
		updates.Release()
	} else {
		// апдейты разбирает демон, нам остаётся следить за статусом
		for time.Now().Before(deadline) && !resolved() && ctx.Err() == nil {
			if !serviceUp {
				SendDue(ctx, s) // без службы и бота: прежний самостоятельный путь
			}
			sleepCtx(ctx, min(2*time.Second, time.Until(deadline)))
		}
	}

	d, err := box.Get(draftID)
	if err != nil {
		var nf *outbox.NotFound
		if errors.As(err, &nf) {
			return omap.New().Set("draft_id", draftID).Set("status", "not_found"), nil
		}
		return nil, err
	}
	if d.Status == outbox.Approved && d.SendError != nil && d.Bot != nil {
		return omap.New().Set("draft_id", draftID).Set("chat", s.Ref(d.Chat)).Set("status", "send_failed").
			Set("error", *d.SendError).Set("botfather", botOpResult(s, draftID)).Set("hint",
			"Действие в BotFather не вышло (error, botfather_replies). Повтор — tg_send_draft(draft_id) "+
				"или новый tg_botfather, если BotFather отказал по существу."), nil
	}
	if d.Status == outbox.Approved && d.SendError != nil && d.Leave != nil {
		return omap.New().Set("draft_id", draftID).Set("status", "send_failed").Set("error", *d.SendError).
			Set("leave", leaveResult(d.Leave)).Set("hint",
			"Владелец НАЖАЛ «Выйти», но выйти не вышло (error, leave.failed). Повтор — tg_send_draft(draft_id): "+
				"новое подтверждение не нужно, уже покинутые чаты пропускаются."), nil
	}
	if d.Status == outbox.Approved && d.SendError != nil && d.ScheduleAt != nil && (d.MaybeSent || scheduleMissed(d)) {
		return omap.New().Set("draft_id", draftID).Set("chat", s.Ref(d.Chat)).Set("status", "send_failed").
			Set("error", *d.SendError).Set("schedule_at", scheduleText(d)).Set("hint",
			scheduleAdvice(d)), nil
	}
	if d.Status == outbox.Approved && d.SendError != nil {
		return omap.New().Set("draft_id", draftID).Set("chat", s.Ref(d.Chat)).Set("status", "send_failed").
			Set("error", *d.SendError).Set("hint",
			"Владелец НАЖАЛ «Отправить», но отправка сорвалась (см. error). Черновик "+
				"одобрен — повтори отправку через tg_send_draft(draft_id), новое "+
				"подтверждение не нужно. Если снова не выйдет, скажи владельцу."), nil
	}
	if d.Status == outbox.Approved {
		hint := "Владелец нажал «Отправить», отправка идёт — проверь через tg_list_drafts чуть позже."
		if d.ApprovedBy() == "auto_send" {
			hint = "Автоотправка идёт — проверь через tg_list_drafts чуть позже."
		}
		return omap.New().Set("draft_id", draftID).Set("chat", s.Ref(d.Chat)).Set("status", "sending").
			Set("hint", hint), nil
	}
	if d.Status == outbox.Scheduled {
		hint := "Черновик на автоотправке, время ещё не пришло. Отменить — tg_cancel_draft."
		if d.SendAt != nil {
			if at, err := time.Parse(time.RFC3339, *d.SendAt); err == nil && !time.Now().Before(at) {
				hint = "Время автоотправки уже наступило, черновик ждёт очереди на отправку — проверь через tg_list_drafts чуть позже. Отменить — tg_cancel_draft."
			}
		}
		return omap.New().Set("draft_id", draftID).Set("chat", s.Ref(d.Chat)).Set("status", "scheduled").
			Set("send_at", d.SendAt).
			Set("hint", hint), nil
	}
	status := "waiting"
	if isFinal(d.Status) {
		status = d.Status
	}
	var hint string
	switch d.Status {
	case outbox.Sent:
		if d.Leave != nil {
			hint = "Выход выполнен: left — из каких вышел, failed — где не вышло и почему."
		} else if d.DeleteOf != 0 {
			hint = "Удалено."
		} else if d.ScheduleAt != nil && d.HasScheduledPending() {
			if mixedSchedule(d) {
				hint = "Часть сообщений стоит в отложенных Telegram (опубликуется в schedule_at, их id пока из очереди и " +
					"сменятся после публикации — tg_list_drafts), но часть Telegram опубликовал сразу в чат — скажи владельцу."
			} else {
				hint = "Стоит в отложенных Telegram: опубликуется само в schedule_at. message_id — пока id очереди, " +
					"после публикации он сменится на настоящий (tg_list_drafts)."
			}
		} else if d.ScheduleAt != nil && !wasQueued(d) {
			hint = "Telegram не отложил сообщение, а опубликовал сразу: оно уже в чате — скажи владельцу."
		} else {
			hint = "Отправлено."
		}
	case outbox.Cancelled:
		hint = "Человек отклонил отправку — не переспрашивай и не пересоздавай черновик без новой просьбы."
	case outbox.Expired:
		hint = "Черновик протух."
	default:
		hint = "Человек пока не нажал кнопку. Карточка в боте жива: сообщи об этом и займись другим."
	}
	out := omap.New().Set("draft_id", draftID).Set("chat", s.Ref(d.Chat)).Set("status", status).
		Set("message_id", d.MessageID).Set("hint", hint)
	if len(d.FileMessageIDs) > 0 {
		out.Set("file_message_ids", d.FileMessageIDs)
	}
	if d.ScheduleAt != nil {
		out.Set("schedule_at", scheduleText(d))
	}
	if d.Bot != nil {
		if r := botOpResult(s, draftID); r != nil {
			out.Set("botfather", r)
		}
	}
	if d.Leave != nil {
		out.Delete("message_id")
		out.Set("leave", leaveResult(d.Leave))
	}
	return out, nil
}

// RecoverInterrupted досылает то, что одобрили кнопкой (или автоотправкой),
// но прошлая служба не успела взять в отправку — её убили между нажатием и
// захватом. Убили уже посреди отправки — deliver не повторит, а отметит
// сбоем «могло уйти» (Claim.Retry). В режимах без бота статус approved
// законно ждёт агента или CLI.
func RecoverInterrupted(ctx context.Context, s *config.Settings) {
	refreshFailedCards(ctx, s)
	showDueCards(ctx, s)
	recoverApproved(ctx, s, processStarted, "дослано после перезапуска службы")
}

// refreshFailedCards — итог сорвавшихся черновиков ещё раз в их карточки:
// прошлая служба могла записать сбой, но не успеть (или не суметь) показать
// его — карточка висела бы на «Отправляю…», а владелец не знал бы, что
// одобренное не ушло.
func refreshFailedCards(ctx context.Context, s *config.Settings) {
	drafts, err := outbox.New(s.DataDir()).List(outbox.Approved)
	if err != nil {
		return
	}
	for _, d := range drafts {
		if ctx.Err() != nil {
			return
		}
		if d.SendError != nil && d.BotMessageID != nil && *d.BotMessageID != 0 {
			card(ctx, s, d.BotMessageID, d, "⚠️ **Не отправлено** — "+bot.MDEscape(*d.SendError))
		}
	}
}

// recoverOrphansAfter — одобренное раньше этого срока и всё ещё не
// отправленное служба досылает сама (раз в минуту, sweepMinute): тот, кто
// одобрил, умер, не взяв черновик в отправку (tg tool-call без службы,
// перенос очереди старой сборки уже после запуска службы). Пока отправляет
// живой процесс, черновик держит его захват (ClaimSend) — второй отправки нет.
var recoverOrphansAfter = time.Minute // тесты сокращают

// recoverApproved — дослать одобренное кнопкой или автоотправкой раньше
// cutoff, которое никто не отправил.
func recoverApproved(ctx context.Context, s *config.Settings, cutoff time.Time, why string) {
	drafts, err := outbox.New(s.DataDir()).List(outbox.Approved)
	if err != nil {
		return
	}
	for _, d := range drafts {
		by := d.ApprovedBy()
		byButton := strings.HasPrefix(by, "telegram_button") && s.SendPolicy == "bot_approval"
		if !byButton && by != "auto_send" {
			continue
		}
		if d.SendError != nil {
			continue // уже сорвалось и об этом знают — не долбим повторно
		}
		if autoSend.isQueued(s, d.ID) {
			continue // уже стоит в очереди автоотправки этого процесса
		}
		// одобренное уже этим процессом отправляет его же путь (автоотправка
		// захватила черновик секундой раньше) — 12.11.2026 оно ушло дважды
		if !approvedBefore(d, cutoff) {
			continue
		}
		if ctx.Err() != nil {
			return // служба останавливается: остальные — следующему проходу
		}
		if inService() && by == "auto_send" {
			// в службе досылаем через ту же очередь чата, чтобы не
			// обогнать и не пойти параллельно с другими черновиками того же чата
			if autoSend.enqueue(ctx, autoSendItem{
				s:      s,
				load:   config.Load,
				d:      d,
				by:     by + " (" + why + ")",
				budget: recoverBudget,
			}) {
				_ = audit.Log(s.AuditPath(), "recover_interrupted", "draft_id", d.ID, "chat", d.Chat, "why", why)
			}
			continue
		}
		_ = audit.Log(s.AuditPath(), "recover_interrupted", "draft_id", d.ID, "chat", d.Chat, "why", why)
		// у каждого черновика свой срок: долгий сбой одного не съедает время
		// остальных (тогда они получили бы ошибку без попытки отправить)
		dctx, cancel := context.WithTimeout(ctx, recoverBudget)
		summary := deliver(dctx, s, d.ID, by+" ("+why+")")
		cancel()
		card(ctx, s, d.BotMessageID, d, summary)
	}
}

// recoverBudget — на досылку одного черновика: три попытки с паузами по 15 с
// и сама отправка (файлы могут грузиться долго).
const recoverBudget = 5 * time.Minute

// processStarted — когда запущен этот процесс: черновики, одобренные позже,
// не «прерваны прошлой службой».
var processStarted = time.Now()

// approvedBefore — черновик одобрен раньше t (без отметки — считаем, что
// раньше). Отметка — с точностью до секунды: одобренное в ту же секунду, что
// t, тоже «раньше» — пусть лучше досылка попробует (от второй отправки
// бережёт claimDelivery и перечитанный статус), чем черновик застрянет.
func approvedBefore(d *outbox.Draft, t time.Time) bool {
	if d.ApprovedAt == nil {
		return true
	}
	at, err := time.Parse(time.RFC3339, *d.ApprovedAt)
	return err != nil || !at.After(t.Truncate(time.Second))
}

// finalSummary — итог для карточки по решённому черновику ("" — ещё не решён).
func finalSummary(s *config.Settings, d *outbox.Draft) string {
	switch d.Status {
	case outbox.Sent:
		if d.MessageID != nil {
			return sentSummary(s, d, *d.MessageID)
		}
		return "✅ **Отправлено**"
	case outbox.Cancelled:
		return "✋ **Отменено** — сообщение не ушло."
	case outbox.Expired:
		return "⌛ **Протухло** — агент готовил это давно."
	}
	return ""
}

func sentSummary(s *config.Settings, d *outbox.Draft, mid any) string {
	if d.Leave != nil {
		return leaveSummary(d)
	}
	done := "Отправлено"
	if d.EditOf != 0 {
		done = "Исправлено"
	} else if d.DeleteOf != 0 {
		done = "Удалено"
	}
	at := time.Now()
	if d.SentAt != nil { // итог мог показаться позже (уборка) — время отправки, а не показа
		if t, err := time.Parse(time.RFC3339, *d.SentAt); err == nil {
			at = t.Local()
		}
	}
	if label := d.ScheduleLabel(); label != "" && wasQueued(d) {
		if mixedSchedule(d) {
			return fmt.Sprintf("✅ **Часть отложена на %s, часть вышла сразу** в «%s» (в %s)", label, bot.MDEscape(title(s, d)), at.Format("15:04"))
		}
		return fmt.Sprintf("✅ **Отложено на %s** в «%s» (поставлено в %s)", label, bot.MDEscape(title(s, d)), at.Format("15:04"))
	}
	return fmt.Sprintf("✅ **%s** в «%s» в %s (id %v)", done, bot.MDEscape(title(s, d)), at.Format("15:04"), mid)
}

// RunButtons — постоянный слушатель кнопок бота (часть службы): нажатие
// срабатывает, даже если агент ушёл; заодно досылает автоотправку в срок.
func RunButtons(ctx context.Context, s *config.Settings, loader func() (*config.Settings, error)) error {
	// Лок может держать ожидающий агент (пока демона не было, кнопки разбирал
	// он). Выходить нельзя — тогда после ухода агента не останется никого.
	updates := lock.New(s.UpdatesLockPath(), 500*time.Millisecond)
	for {
		err := updates.Acquire(ctx)
		if err == nil {
			break
		}
		if !lock.IsBusy(err) {
			return err
		}
		sleepCtx(ctx, 5*time.Second)
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	defer updates.Release()

	tagOffset(s)
	setCommands(ctx, s)
	RecoverInterrupted(ctx, s)
	for ctx.Err() == nil {
		if fresh, err := loader(); err == nil {
			s = fresh // белый список и права могли поменяться
		}
		Pump(ctx, s, time.Now().Add(pollTimeout*time.Second), nil)
	}
	return nil
}

// SweepOnce — разобрать накопившиеся нажатия и выйти, если демон не крутится.
func SweepOnce(ctx context.Context, s *config.Settings) (int64, error) {
	if s.SharedBot {
		return 0, &Bad{Msg: "Бот общий с основным профилем: нажатия разбирает основная служба."}
	}
	before := readOffset(s)
	err := lock.With(ctx, s.UpdatesLockPath(), 5*time.Second, func() error {
		Pump(ctx, s, time.Now().Add(3*time.Second), nil)
		return nil
	})
	return readOffset(s) - before, err
}

// PendingSummary — что ждёт нажатия кнопки.
func PendingSummary(s *config.Settings) ([]*outbox.Draft, error) {
	return outbox.New(s.DataDir()).List(outbox.Pending)
}

// ApproveAndSend — одобрить и отправить черновик из GUI (как кнопка в боте).
func ApproveAndSend(ctx context.Context, s *config.Settings, draftID, by string) (string, error) {
	box := outbox.New(s.DataDir())
	d, err := box.Get(draftID)
	if err != nil {
		return "", err
	}
	if d.Leave != nil {
		return "", denied("Выход из каналов и групп подтверждается только кнопкой «Выйти» в боте подтверждений.")
	}
	if _, err := draftSendable(s, d); err != nil {
		return "", err
	}
	if _, err := box.Approve(draftID, by); err != nil {
		return "", err
	}
	_ = audit.Log(s.AuditPath(), "approve", "draft_id", draftID, "chat", d.Chat, "by", by)
	card(ctx, s, d.BotMessageID, d, "⏳ **Отправляю…**")
	summary := deliver(ctx, s, draftID, by)
	card(ctx, s, d.BotMessageID, d, summary)
	if summary == "" { // отправляет другой путь — итог в карточку напишет он
		summary = "⏳ **Уже отправляется** — итог появится в карточке"
	}
	return summary, nil
}

// EditDraft — владелец правит текст черновика до решения (из GUI).
// Карточка в боте перерисовывается, чтобы там был ровно тот текст, что уйдёт.
func EditDraft(ctx context.Context, s *config.Settings, draftID, text, by string) error {
	text = strings.TrimSpace(text)
	if n := len([]rune(text)); n > 32768 {
		return &Bad{fmt.Sprintf("Слишком длинно: %d символов, предел Telegram — 32768.", n)}
	}
	box := outbox.New(s.DataDir())
	if d, err := box.Get(draftID); err == nil {
		if d.DeleteOf != 0 {
			return &Bad{"Черновик удаления нельзя править текстом."}
		}
		if d.Sticker != "" {
			return &Bad{"Черновик стикера нельзя править текстом."}
		}
		if d.Leave != nil {
			return &Bad{"Черновик выхода из чатов нельзя править текстом."}
		}
		if text == "" && len(d.Files) == 0 {
			return &Bad{"Пустое сообщение: нужен текст или файлы."}
		}
	}
	d, err := box.EditText(draftID, text, by)
	if err != nil {
		return err
	}
	_ = audit.Log(s.AuditPath(), "edit", "draft_id", draftID, "chat", d.Chat, "by", by, "chars", len([]rune(text)))
	if d.BotMessageID != nil {
		if err := bot.RefreshCard(ctx, s, *d.BotMessageID, d, title(s, d), d.Note); err != nil {
			_ = audit.Log(s.AuditPath(), "card_edit_failed", "message_id", *d.BotMessageID, "kind", "refresh", "error", err.Error())
		}
	}
	return nil
}
