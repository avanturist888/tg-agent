package core

// Разбор входящих от незнакомых («Цербер», TG-60): [incoming_triage] в
// chats.toml. Написал незнакомый человек — диалог ждёт delay_sec: ответил
// владелец сам — разбора нет и больше не будет; не ответил — диалог
// становится активным, и его ведёт агент разбора.
//
// Здесь — состояние диалогов (таблица triage_chats) и часы; кто написал,
// решают проверки сетей (tgTriageProbe, maxTriageProbe, waTriageProbe). Они
// ходят в сеть, поэтому зовутся до транзакции, а внутри неё только
// перечитывается запись: пока шла проверка, владелец мог ответить.
//
// В ленты (feed) разбор не пишет: имя «triage-<id>» может быть занято чатом
// белого списка, и незнакомый человек попал бы в чужую подписку.

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"tgagent/internal/config"
	"tgagent/internal/outbox"
	"tgagent/internal/store"
	"tgagent/internal/tgc"
)

// TriageStatus — где сейчас разбор диалога.
type TriageStatus string

const (
	triageWaiting       TriageStatus = "waiting"         // ждём, не ответит ли владелец сам
	triageActive        TriageStatus = "active"          // ведёт агент разбора
	triageOwnerTookOver TriageStatus = "owner_took_over" // ответил владелец — агент отступил
	triageSpam          TriageStatus = "spam"
	triageParked        TriageStatus = "parked"
	triageClient        TriageStatus = "client"
	triageIgnored       TriageStatus = "ignored" // не наш случай: контакт, бот, старая переписка
)

// live — разбор ещё идёт; остальные состояния окончательные: сам диалог из
// них в разбор не возвращается.
func (st TriageStatus) live() bool { return st == triageWaiting || st == triageActive }

// TriageChat — диалог в разборе (таблица triage_chats, ключ — id чата).
type TriageChat struct {
	PeerID       int64        `json:"peer_id"`
	Alias        string       `json:"alias"` // имя диалога для агента разбора
	Title        string       `json:"title,omitempty"`
	Username     string       `json:"username,omitempty"`
	Status       TriageStatus `json:"status"`
	FirstMsgID   int          `json:"first_msg_id,omitempty"`
	LastMsgID    int          `json:"last_msg_id,omitempty"`
	ReadyAt      time.Time    `json:"ready_at,omitzero"`
	AgentReplies int          `json:"agent_replies,omitempty"`
	Verdict      string       `json:"verdict,omitempty"`
	Summary      string       `json:"summary,omitempty"`
	CreatedAt    time.Time    `json:"created_at"`
	UpdatedAt    time.Time    `json:"updated_at"`
}

// TriageProbe — что сеть знает о собеседнике и переписке. Eligible —
// незнакомый человек (не контакт, не бот); Outgoing — id наших сообщений в
// чате: владельца или агента, различает triageSentByAgent.
type TriageProbe struct {
	Eligible bool
	Outgoing []int64
	Title    string
	Username string
}

var (
	// errTriageOffline — связи с сетью ещё нет: решать рано
	errTriageOffline = errors.New("связи с сетью ещё нет")
	// errTriageEmpty — переписку удалили: разбирать нечего
	errTriageEmpty = errors.New("в чате нет сообщений")
)

var triageTab = store.NewTable[*TriageChat](store.TTriageChats)

const (
	triageEvery        = 5 * time.Second
	triageIdleEvery    = time.Minute // разбор выключен: настройки перечитываем редко
	triageProbeTimeout = time.Minute // на проверку вместе с очередью к ней
	triageRetry        = time.Minute // проверка перед разбором не вышла — повторить
	triageMaxEvents    = 256         // входящих в очереди на запись
	triageMaxProbes    = 16          // чатов, чья проверка идёт или ждёт
)

// triageProbeSlots — проверок одновременно: пачка незнакомцев (или
// пропущенное за простой службы) не должна стать пачкой запросов в сеть.
var triageProbeSlots = make(chan struct{}, 2)

// triageQueue — события сетей. Обработчик сети только кладёт сюда событие:
// занятая база не должна задерживать её цикл. Записи идут по одной и по
// порядку, проверки в сети — отдельно, по одной на чат.
type triageQueue struct {
	mu     sync.Mutex
	idle   sync.Cond // всё сделано
	events []func()
	busy   bool          // события разбираются
	probes map[int64]int // чат, чья проверка идёт или ждёт → последнее сообщение
	// pendingOwner — наши сообщения, которые ещё не записаны в базу: чат → id.
	// Пока они здесь, диалог нельзя отдать агенту (TriagePromoteDue)
	pendingOwner map[int64][]int64
	// sending — чаты, с которыми сейчас работает агент разбора. Эхо его
	// сообщения приходит раньше, чем id записан в outbox, и сошло бы за ответ
	// владельца: наши исходящие оттуда ждут здесь до endAgent
	sending map[int64][]func()
}

var triageWork = newTriageQueue()

func newTriageQueue() *triageQueue {
	q := &triageQueue{probes: map[int64]int{}, pendingOwner: map[int64][]int64{}, sending: map[int64][]func(){}}
	q.idle.L = &q.mu
	return q
}

// push — событие в очередь. Своё исходящее (must) берём всегда: незнакомцы
// его не умножат, а потеряй мы ответ владельца — агент остался бы отвечать
// поверх него.
func (q *triageQueue) push(must bool, fn func()) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !must && len(q.events) >= triageMaxEvents {
		return false
	}
	q.add(fn)
	return true
}

// add — push под уже взятым q.mu.
func (q *triageQueue) add(fns ...func()) {
	q.events = append(q.events, fns...)
	if !q.busy && len(q.events) > 0 {
		q.busy = true
		go q.drain()
	}
}

func (q *triageQueue) drain() {
	for {
		q.mu.Lock()
		if len(q.events) == 0 {
			q.busy, q.events = false, nil
			q.idle.Broadcast()
			q.mu.Unlock()
			return
		}
		fn := q.events[0]
		q.events[0] = nil
		q.events = q.events[1:]
		q.mu.Unlock()
		fn()
	}
}

// startOwner — наше сообщение ушло, но в базу ещё не записано; endOwner —
// записано.
func (q *triageQueue) startOwner(peerID, msgID int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pendingOwner[peerID] = append(q.pendingOwner[peerID], msgID)
}

func (q *triageQueue) endOwner(peerID, msgID int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	ids := q.pendingOwner[peerID]
	if i := slices.Index(ids, msgID); i >= 0 {
		ids = slices.Delete(ids, i, i+1)
	}
	if len(ids) == 0 {
		delete(q.pendingOwner, peerID)
	} else {
		q.pendingOwner[peerID] = ids
	}
}

// startAgent — агент разбора начал действие с личкой (peers — все её номера);
// false — предыдущее ещё идёт.
func (q *triageQueue) startAgent(peers []int64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if slices.ContainsFunc(peers, func(id int64) bool { _, busy := q.sending[id]; return busy }) {
		return false
	}
	for _, id := range peers {
		q.sending[id] = nil
	}
	return true
}

// endAgent — действие закончено, отправленное записано: придержанные
// исходящие — в очередь.
func (q *triageQueue) endAgent(peers []int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, id := range peers {
		q.add(q.sending[id]...)
		delete(q.sending, id)
	}
	q.idle.Broadcast()
}

// pushOwner — наше исходящее в очередь; агент сейчас пишет в этот чат —
// придержать до endAgent.
func (q *triageQueue) pushOwner(peerID int64, fn func()) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if held, busy := q.sending[peerID]; busy {
		q.sending[peerID] = append(held, fn)
		return
	}
	q.add(fn)
}

// ownerPending — в очереди ждёт записи ответ владельца в один из чатов peers
// (номера одной лички).
func (q *triageQueue) ownerPending(s *config.Settings, peers []int64) bool {
	for _, peerID := range peers {
		q.mu.Lock()
		ids := slices.Clone(q.pendingOwner[peerID])
		q.mu.Unlock()
		if slices.ContainsFunc(ids, func(id int64) bool { return !triageSentByAgent(s, peerID, id) }) {
			return true
		}
	}
	return false
}

// startProbe — занять место проверки чата. start — начинать; full — мест
// нет. Проверка этого чата уже есть — ей достанется только номер сообщения.
func (q *triageQueue) startProbe(peerID int64, msgID int) (start, full bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	last, ok := q.probes[peerID]
	if !ok && len(q.probes) >= triageMaxProbes {
		return false, true
	}
	q.probes[peerID] = max(last, msgID)
	return !ok, false
}

// endProbe — проверка кончилась; more — за это время пришло сообщение last
// новее учтённого done: учесть его и закончить снова.
func (q *triageQueue) endProbe(peerID int64, done int) (last int, more bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if last = q.probes[peerID]; last > done {
		return last, true
	}
	delete(q.probes, peerID)
	q.idle.Broadcast()
	return 0, false
}

// wait — дождаться, пока всё начатое закончится (остановка службы, тесты).
func (q *triageQueue) wait() {
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.busy || len(q.probes) > 0 || len(q.sending) > 0 {
		q.idle.Wait()
	}
}

func triageKey(peerID int64) string { return strconv.FormatInt(peerID, 10) }

// triageAlias — имя диалога: «triage-123», у отрицательного id —
// «triage-n123».
func triageAlias(peerID int64) string {
	return "triage-" + strings.Replace(triageKey(peerID), "-", "n", 1)
}

func triageFailed(s *config.Settings, peerID int64, err error) {
	logEvent(s, "triage_failed", "chat_id", peerID, "error", err.Error())
}

// triageRules — белый список целиком: у агента разбора он скрыт (Restrict).
func triageRules(s *config.Settings) []config.ChatRule {
	return append(s.Rules(), slices.Collect(maps.Values(s.HiddenChats))...)
}

// triageRuled — чат уже в белом списке: им занимаются его агенты.
func triageRuled(s *config.Settings, peerID int64) bool {
	idOf := func(r config.ChatRule) (int64, error) { return rulePeerID(r), nil }
	if n := netOf(s); n != nil {
		idOf = n.ruleChatID
		if id, err := idOf(config.ChatRule{Peer: peerID}); err == nil {
			peerID = id
		}
	}
	return slices.ContainsFunc(triageRules(s), func(r config.ChatRule) bool {
		id, err := idOf(r)
		return err == nil && id == peerID
	})
}

// triageRuledName — чат в белом списке задан @username, а не id.
func triageRuledName(s *config.Settings, username string) bool {
	return username != "" && slices.ContainsFunc(triageRules(s), func(r config.ChatRule) bool {
		return strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(r.PeerString()), "@"), username)
	})
}

// triageRank — какая из записей одного человека главнее: законченный разбор
// важнее идущего, решение владельца — всего.
var triageRank = map[TriageStatus]int{triageWaiting: 1, triageActive: 2, triageIgnored: 3,
	triageSpam: 4, triageParked: 5, triageClient: 6, triageOwnerTookOver: 7}

// triageFold — две записи об одном человеке в одну.
func triageFold(a, b *TriageChat) *TriageChat {
	if triageRank[b.Status] > triageRank[a.Status] {
		a, b = b, a
	}
	out := *a
	out.Title, out.Username = cmp.Or(a.Title, b.Title), cmp.Or(a.Username, b.Username)
	out.Verdict, out.Summary = cmp.Or(a.Verdict, b.Verdict), cmp.Or(a.Summary, b.Summary)
	out.AgentReplies += b.AgentReplies
	out.LastMsgID = max(a.LastMsgID, b.LastMsgID)
	if a.FirstMsgID == 0 || (b.FirstMsgID != 0 && b.FirstMsgID < a.FirstMsgID) {
		out.FirstMsgID = b.FirstMsgID
	}
	if a.ReadyAt.IsZero() || (!b.ReadyAt.IsZero() && b.ReadyAt.Before(a.ReadyAt)) {
		out.ReadyAt = b.ReadyAt
	}
	if b.CreatedAt.Before(a.CreatedAt) {
		out.CreatedAt = b.CreatedAt
	}
	return &out
}

// triageEntry — запись диалога под его рабочим номером. Личка WhatsApp могла
// завестись дважды (под номером и под LID) и слиться позже — тогда записи
// сведены в одну, а stale — ключи тех, что она заменяет.
type triageEntry struct {
	id    int64
	peers []int64     // все номера этой лички: рабочий и слитые с ним
	rec   *TriageChat // nil — записи нет
	stale []string
}

func triageFind(ctx context.Context, q store.Querier, s *config.Settings, peerID int64) (triageEntry, error) {
	e := triageEntry{id: peerID}
	var merged []int64
	var err error
	if n := netOf(s); n != nil {
		if e.id, merged, err = n.chatIDs(ctx, peerID); err != nil {
			return e, err
		}
	}
	e.peers = append([]int64{e.id}, merged...)
	if e.rec, _, err = triageTab.Get(ctx, q, triageKey(e.id)); err != nil {
		return e, err
	}
	for _, id := range merged {
		old, ok, err := triageTab.Get(ctx, q, triageKey(id))
		if err != nil {
			return e, err
		}
		if !ok {
			continue
		}
		e.stale = append(e.stale, triageKey(id))
		if e.rec == nil {
			e.rec = old
		} else {
			e.rec = triageFold(e.rec, old)
		}
	}
	if len(e.stale) > 0 {
		e.rec.PeerID, e.rec.Alias = e.id, triageAlias(e.id)
	}
	return e, nil
}

func (e triageEntry) save(ctx context.Context, tx *sql.Tx) error {
	for _, key := range e.stale {
		if err := triageTab.Delete(ctx, tx, key); err != nil {
			return err
		}
	}
	return triageTab.Put(ctx, tx, triageKey(e.id), e.rec)
}

// touch — ещё одно сообщение в диалоге: идущему разбору — его номер, слитые
// записи — в одну.
func (e triageEntry) touch(ctx context.Context, tx *sql.Tx, msgID int) error {
	if e.rec.Status.live() {
		e.rec.LastMsgID, e.rec.UpdatedAt = max(e.rec.LastMsgID, msgID), time.Now()
	} else if len(e.stale) == 0 {
		return nil
	}
	return e.save(ctx, tx)
}

// triageSeen — о диалоге уже всё известно без проверки: он в белом списке
// или запись есть (идущему разбору сообщение дописано). Базу прочитать не
// вышло — тоже true: без записи решать нечего.
func triageSeen(ctx context.Context, s *config.Settings, peerID int64, msgID int) bool {
	if triageRuled(s, peerID) {
		return true
	}
	db, err := stateDB(s)
	if err != nil {
		triageFailed(s, peerID, err)
		return true
	}
	e, err := triageFind(ctx, db.Q(), s, peerID)
	if err != nil {
		triageFailed(s, peerID, err)
		return true
	}
	if e.rec == nil {
		return false
	}
	if !e.rec.Status.live() && len(e.stale) == 0 {
		return true // законченный разбор — база на запись не нужна
	}
	err = db.Write(ctx, func(tx *sql.Tx) error {
		e, err := triageFind(ctx, tx, s, peerID)
		if err != nil || e.rec == nil {
			return err
		}
		return e.touch(ctx, tx, msgID)
	})
	if err != nil {
		triageFailed(s, peerID, err)
	}
	return true
}

// triageIncoming — TriageOnIncoming из обработчика событий сети: только в
// очередь. ctx — время жизни соединения: с ним кончаются и проверки.
func triageIncoming(ctx context.Context, s *config.Settings, peerID int64, msgID int, check func(ctx context.Context) (TriageProbe, error)) {
	if !s.Triage.Enabled || peerID == 0 {
		return
	}
	deadline := time.Now().Add(triageProbeTimeout) // срок — вместе с очередью
	dropped := func() { logEvent(s, "triage_dropped", "chat_id", peerID, "message_id", msgID) }
	queued := triageWork.push(false, func() {
		if ctx.Err() != nil || triageSeen(ctx, s, peerID, msgID) {
			return
		}
		start, full := triageWork.startProbe(peerID, msgID)
		if full {
			dropped()
		}
		if start {
			go triageRunProbe(ctx, deadline, s, peerID, msgID, check)
		}
	})
	if !queued {
		dropped()
	}
}

// triageSlot — дождаться места среди проверок в сети; release — освободить.
func triageSlot(ctx context.Context) (release func(), err error) {
	if ctx.Err() == nil {
		select {
		case triageProbeSlots <- struct{}{}:
			return func() { <-triageProbeSlots }, nil
		case <-ctx.Done():
		}
	}
	return nil, fmt.Errorf("проверка не дождалась очереди: %w", ctx.Err())
}

func triageRunProbe(ctx context.Context, deadline time.Time, s *config.Settings, peerID int64, msgID int, check func(ctx context.Context) (TriageProbe, error)) {
	defer func() {
		for done := msgID; ; {
			last, more := triageWork.endProbe(peerID, done)
			if !more {
				return
			}
			triageSeen(ctx, s, peerID, last)
			done = last
		}
	}()
	pctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	release, err := triageSlot(pctx)
	if err != nil {
		logEvent(s, "triage_probe_failed", "chat_id", peerID, "error", err.Error())
		return
	}
	defer release()
	TriageOnIncoming(pctx, s, peerID, msgID, check)
}

// TriageOnIncoming — пришло сообщение в личку peerID. Новый диалог проверяет
// check (ходит в сеть, зовётся вне транзакции): незнакомый человек, которому
// мы не писали, — ждать ответа владельца, иначе запомнить, что разбирать
// нечего. Проверка не вышла — не запоминаем ничего, следующее сообщение
// проверит снова.
func TriageOnIncoming(ctx context.Context, s *config.Settings, peerID int64, msgID int, check func(ctx context.Context) (TriageProbe, error)) {
	if !s.Triage.Enabled || peerID == 0 || triageSeen(ctx, s, peerID, msgID) {
		return
	}
	probe, err := check(ctx)
	if err != nil {
		logEvent(s, "triage_probe_failed", "chat_id", peerID, "error", err.Error())
		return
	}
	stranger := probe.Eligible && len(probe.Outgoing) == 0
	if stranger && triageRuledName(s, probe.Username) {
		return
	}
	db, err := stateDB(s)
	if err != nil {
		triageFailed(s, peerID, err)
		return
	}
	now := time.Now()
	fresh := &TriageChat{Status: triageIgnored, CreatedAt: now, UpdatedAt: now}
	if stranger {
		fresh.Status, fresh.Title, fresh.Username = triageWaiting, probe.Title, probe.Username
		fresh.FirstMsgID, fresh.LastMsgID = msgID, msgID
		fresh.ReadyAt = now.Add(time.Duration(s.Triage.DelaySec) * time.Second)
	}
	event := ""
	ctx = context.WithoutCancel(ctx) // срок был на проверку; её итог записываем
	err = db.Write(ctx, func(tx *sql.Tx) error {
		event = ""
		e, err := triageFind(ctx, tx, s, peerID)
		if err != nil {
			return err
		}
		if e.rec != nil { // запись появилась, пока шла проверка: владелец ответил сам или чат слился
			return e.touch(ctx, tx, msgID)
		}
		if stranger {
			all, err := triageTab.All(ctx, tx)
			if err != nil {
				return err
			}
			recent := 0
			for _, r := range all {
				if r.Status != triageIgnored && now.Sub(r.CreatedAt) < time.Hour {
					recent++
				}
			}
			if recent >= s.Triage.RateLimitPerHour {
				event = "triage_rate_limited"
				return nil
			}
			event = "triage_queued"
		}
		e.rec, fresh.PeerID, fresh.Alias = fresh, e.id, triageAlias(e.id)
		return e.save(ctx, tx)
	})
	if err != nil {
		triageFailed(s, peerID, err)
		return
	}
	if event != "" {
		logEvent(s, event, "chat_id", peerID, "message_id", msgID)
	}
}

// triageOutgoing — TriageOnOutgoing из обработчика событий сети: только в
// очередь; чьё сообщение ушло, решает outbox. Ещё до записи в базу о нём
// знает startOwner: диалог в это время агенту не отдадут.
func triageOutgoing(s *config.Settings, peerID int64, msgID int) {
	if s.Triage.Enabled && peerID != 0 {
		triageWork.startOwner(peerID, int64(msgID))
		triageWork.pushOwner(peerID, func() {
			if err := triageOnOutgoing(s, peerID, triageSentByAgent(s, peerID, int64(msgID))); err == nil {
				triageWork.endOwner(peerID, int64(msgID))
			}
		})
	}
}

// triageSentByAgent — это сообщение отправил шлюз по черновику агента: id
// точно совпал с отправленным в этот же чат. Любое сомнение (черновика нет,
// id ещё не записан, база не открылась) — владелец: агент лишний раз
// отступит, но не останется отвечать поверх человека.
func triageSentByAgent(s *config.Settings, peerID, msgID int64) bool {
	drafts, err := outbox.New(s.DataDir()).List(outbox.Sent)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(drafts, func(d *outbox.Draft) bool {
		// id сообщений повторяются в разных чатах; у отложенных вместо него id очереди
		sameChat := d.PeerID == peerID || (d.PeerID == 0 && d.Chat == triageAlias(peerID))
		if d.Scheduled || !sameChat {
			return false
		}
		return d.HasMessageID(msgID)
	})
}

// TriageOnOutgoing — в личку peerID ушло сообщение. Написал владелец —
// идущий разбор сразу заканчивается; разбора не было — запоминаем, что
// владелец переписывается сам, и ответ собеседника в разбор не попадёт.
func TriageOnOutgoing(s *config.Settings, peerID int64, byAgent bool) {
	_ = triageOnOutgoing(s, peerID, byAgent)
}

func triageOnOutgoing(s *config.Settings, peerID int64, byAgent bool) error {
	if !s.Triage.Enabled || byAgent || peerID == 0 {
		return nil
	}
	db, err := stateDB(s)
	if err != nil {
		triageFailed(s, peerID, err)
		return err
	}
	ctx := context.Background()
	e, err := triageFind(ctx, db.Q(), s, peerID)
	if err != nil {
		triageFailed(s, peerID, err)
		return err
	}
	if e.rec == nil && triageRuled(s, peerID) {
		return nil
	}
	if e.rec != nil && !e.rec.Status.live() && len(e.stale) == 0 {
		return nil
	}
	took := false
	err = db.Write(ctx, func(tx *sql.Tx) error {
		took = false
		e, err := triageFind(ctx, tx, s, peerID)
		if err != nil {
			return err
		}
		now := time.Now()
		switch {
		case e.rec == nil:
			e.rec = &TriageChat{PeerID: e.id, Alias: triageAlias(e.id), Status: triageIgnored, CreatedAt: now}
		case e.rec.Status.live():
			e.rec.Status, took = triageOwnerTookOver, true
		case len(e.stale) == 0:
			return nil
		}
		e.rec.UpdatedAt = now
		return e.save(ctx, tx)
	})
	if err != nil {
		triageFailed(s, peerID, err)
		return err
	}
	if took {
		logEvent(s, "triage_owner_took_over", "chat_id", peerID)
	}
	return nil
}

// triageCheck — проверка сети перед разбором: ответ владельца мог прийти,
// пока связи не было. Тесты подменяют.
var triageCheck = func(ctx context.Context, s *config.Settings, peerID int64) (TriageProbe, error) {
	if n := netOf(s); n != nil {
		return n.triageProbe(ctx, peerID)
	}
	if !tgc.InService() {
		return TriageProbe{}, errTriageOffline
	}
	if connected, authorized := tgc.ServiceAuthorized(); !connected || !authorized {
		return TriageProbe{}, errTriageOffline
	}
	var p TriageProbe
	err := tgc.Run(ctx, s, tgc.Opts{Caller: "triage"}, func(ctx context.Context, c *tgc.Conn) (err error) {
		p, err = tgTriageProbe(ctx, c, peerID)
		return err
	})
	return p, err
}

// triageDecide — что делать с диалогом, чей срок вышел: разбирать, отступить
// (владелец ответил сам) или забыть (контакт, белый список). Пусто без
// ошибки — переписку удалили, запись не нужна.
func triageDecide(ctx context.Context, s *config.Settings, r *TriageChat) (TriageStatus, error) {
	if triageRuled(s, r.PeerID) || triageRuledName(s, r.Username) {
		return triageIgnored, nil
	}
	ctx, cancel := context.WithTimeout(ctx, triageProbeTimeout)
	defer cancel()
	release, err := triageSlot(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	p, err := triageCheck(ctx, s, r.PeerID)
	switch {
	case errors.Is(err, errTriageEmpty):
		return "", nil
	case err != nil:
		return "", err
	case slices.ContainsFunc(p.Outgoing, func(id int64) bool { return !triageSentByAgent(s, r.PeerID, id) }):
		return triageOwnerTookOver, nil
	case !p.Eligible || triageRuledName(s, p.Username):
		return triageIgnored, nil
	}
	return triageActive, nil
}

// triageReconcile — личка WhatsApp могла слиться без нового сообщения
// (история): идущий разбор свести с записью под другим её номером, иначе он
// остался бы рядом с уже законченным.
func triageReconcile(ctx context.Context, s *config.Settings, db *store.DB, r *TriageChat) {
	e, err := triageFind(ctx, db.Q(), s, r.PeerID)
	if err == nil && len(e.stale) > 0 {
		err = db.Write(ctx, func(tx *sql.Tx) error {
			e, err := triageFind(ctx, tx, s, r.PeerID)
			if err != nil || len(e.stale) == 0 {
				return err
			}
			return e.save(ctx, tx)
		})
	}
	if err != nil {
		triageFailed(s, r.PeerID, err)
	}
}

// TriagePromoteDue — диалоги, где владелец за delay_sec не ответил, отдать в
// разбор, ещё раз спросив сеть (вне транзакции), не ответил ли он всё-таки.
// Связи с сетью нет — диалоги ждут дальше. Возвращает, сколько стало
// активными.
func TriagePromoteDue(ctx context.Context, s *config.Settings, now time.Time) int {
	if !s.Triage.Enabled {
		return 0
	}
	db, err := stateDB(s)
	if err != nil {
		triageFailed(s, 0, err)
		return 0
	}
	all, err := triageTab.All(ctx, db.Q())
	if err != nil {
		triageFailed(s, 0, err)
		return 0
	}
	for _, r := range all {
		if r.Status == triageActive {
			triageReconcile(ctx, s, db, r)
		}
	}
	due := func(r *TriageChat) bool { return r.Status == triageWaiting && !now.Before(r.ReadyAt) }
	activated := 0
	for _, r := range all {
		if !due(r) {
			continue
		}
		status, cerr := triageDecide(ctx, s, r)
		if ctx.Err() != nil || errors.Is(cerr, errTriageOffline) {
			break
		}
		if cerr != nil {
			logEvent(s, "triage_probe_failed", "chat_id", r.PeerID, "error", cerr.Error())
		}
		var changed *TriageChat
		var peers []int64
		err := db.Write(ctx, func(tx *sql.Tx) error {
			changed = nil
			peers = nil
			e, err := triageFind(ctx, tx, s, r.PeerID)
			if err != nil || e.rec == nil {
				return err
			}
			peers = e.peers
			switch {
			case !due(e.rec): // владелец успел ответить, или чат слился с уже решённым
				if len(e.stale) == 0 {
					return nil
				}
			case cerr != nil:
				e.rec.ReadyAt = now.Add(triageRetry)
			case status == "":
				for _, key := range append(e.stale, triageKey(e.id)) {
					if err := triageTab.Delete(ctx, tx, key); err != nil {
						return err
					}
				}
				return nil
			default:
				e.rec.Status, e.rec.UpdatedAt = status, now
				if status == triageActive && triageWork.ownerPending(s, e.peers) {
					e.rec.Status = triageOwnerTookOver // ответ владельца ещё в очереди на запись
				}
				changed = e.rec
			}
			return e.save(ctx, tx)
		})
		if err != nil {
			triageFailed(s, r.PeerID, err)
			continue
		}
		if changed == nil {
			continue
		}
		// Если владелец ответил в узком окне между ownerPending и коммитом db.Write,
		// не эмитим triage_activated — сразу фиксируем owner_took_over.
		if changed.Status == triageActive && triageWork.ownerPending(s, peers) {
			_ = triageOnOutgoing(s, changed.PeerID, false)
			continue
		}
		switch changed.Status {
		case triageActive:
			activated++
			logEvent(s, "triage_activated", "chat_id", changed.PeerID, "message_id", changed.LastMsgID)
		case triageOwnerTookOver:
			logEvent(s, "triage_owner_took_over", "chat_id", changed.PeerID)
		}
	}
	return activated
}

// RunTriage — служба: отдавать в разбор диалоги, чей срок вышел.
func RunTriage(ctx context.Context, loader func() (*config.Settings, error)) {
	defer triageWork.wait()
	for ctx.Err() == nil {
		pause := triageIdleEvery
		if s, err := loader(); err == nil && s.Triage.Enabled {
			pause = triageEvery
			TriagePromoteDue(ctx, s, time.Now())
		}
		sleepCtx(ctx, pause)
	}
}

// TriageArchiveChat — убрать диалог (спам) в архив сети профиля.
func TriageArchiveChat(ctx context.Context, s *config.Settings, peerID int64) error {
	if n := netOf(s); n != nil {
		return n.archiveChat(ctx, peerID)
	}
	return tgc.Run(ctx, s, tgc.Opts{Wait: 30 * time.Second, Caller: "triage_archive"}, func(ctx context.Context, c *tgc.Conn) error {
		// в архиве чат может попасть в открытую агентам папку (как в ArchiveChat)
		if err := blockForAgent(s, peerID); err != nil {
			return err
		}
		return c.SetArchived(ctx, peerID, true)
	})
}
