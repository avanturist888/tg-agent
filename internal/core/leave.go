package core

// Выход владельца из каналов и групп (tg_leave_chats). Действие
// разрушительное: в закрытый чат вернуться можно только по новому
// приглашению. Поэтому — черновик и только кнопка владельца в боте, без
// автоотправки; агенту из контейнера — нельзя вовсе. Чаты выбирают по id из
// tg_unfiled_chats / tg_folder_chats — с тем же правом manage_folders, что
// раскладка. При создании черновика список сводится в снимки (id,
// access_hash, название): выход идёт ровно по ним, без нового поиска.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"tgagent/internal/bot"
	"tgagent/internal/config"
	"tgagent/internal/omap"
	"tgagent/internal/outbox"
	"tgagent/internal/tgc"
)

// maxLeave — чатов за один черновик: карточка должна уместиться в бот.
const maxLeave = 50

// leaveLookup — снимки чатов по id и ошибка по каждому (в тестах — подделка).
var leaveLookup = func(ctx context.Context, s *config.Settings, ids []int64) ([]tgc.LeavePeer, []error, error) {
	peers, errs := make([]tgc.LeavePeer, len(ids)), make([]error, len(ids))
	err := tgc.Run(ctx, s, tgc.Opts{Wait: 30 * time.Second, Caller: "leave_chats"}, func(ctx context.Context, c *tgc.Conn) error {
		for i, id := range ids {
			if err := ctx.Err(); err != nil {
				return err
			}
			peers[i], errs[i] = c.LeaveInfo(ctx, id)
		}
		return nil
	})
	return peers, errs, err
}

// leaveAllowed — кто и где может выходить из чатов.
func leaveAllowed(s *config.Settings) error {
	if s.Agent != nil {
		return denied("Выйти из чатов агенту из контейнера нельзя: это решение владельца на его машине.")
	}
	if n := netOf(s); n != nil {
		return &Bad{Msg: fmt.Sprintf("Выход из чатов пока есть только в Telegram, в %s — нет.", n.name())}
	}
	return nil
}

// leaveReady — действующие права на выход: те же при создании черновика и
// перед самим выходом (в том числе при повторе), чтобы отозванное между ними
// право или выключенный бот подтверждений выход останавливали.
func leaveReady(s *config.Settings) error {
	if err := leaveAllowed(s); err != nil {
		return err
	}
	if !s.Manage.Folders {
		return denied("Выходить из чатов — с правом раскладывать чаты: по нему видны чаты вне белого списка. " +
			"Попроси владельца: tg_request_access(manage_folders=true, reason=…).")
	}
	if s.SendPolicy != "bot_approval" || !s.BotReady() {
		return &Bad{Msg: "Выйти из чатов можно только кнопкой владельца в боте подтверждений, а он не включён " +
			"(нужен send_policy=bot_approval)."}
	}
	return nil
}

// byButton — черновик одобрен нажатием владельца в боте подтверждений (а не
// tg approve, GUI или согласием в диалоге).
func byButton(d *outbox.Draft) bool {
	return strings.HasPrefix(d.ApprovedBy(), "telegram_button")
}

// leaveTitle — заголовок карточки выхода (чата у черновика нет).
func leaveTitle() string { return "Telegram" + accountMark() }

// DraftLeave — tg_leave_chats: черновик выхода из каналов и групп.
func DraftLeave(ctx context.Context, s *config.Settings, ids []int64, note string) (*omap.Map, error) {
	if err := leaveReady(s); err != nil {
		return nil, err
	}
	var uniq []int64
	for _, id := range ids {
		if id != 0 && !slices.Contains(uniq, id) {
			uniq = append(uniq, id)
		}
	}
	if len(uniq) == 0 {
		return nil, &Bad{Msg: "chat_ids — id каналов и групп из tg_unfiled_chats или tg_folder_chats."}
	}
	if len(uniq) > maxLeave {
		return nil, &Bad{Msg: fmt.Sprintf("За раз — не больше %d чатов (дано %d): раздели на несколько черновиков.", maxLeave, len(uniq))}
	}
	peers, errs, err := leaveLookup(ctx, s, uniq)
	if err != nil {
		return nil, err
	}
	chats, err := leaveSnaps(uniq, peers, errs)
	if err != nil {
		return nil, err
	}
	spec := &outbox.LeaveSpec{Chats: chats}
	// кнопка подтверждает только то, что владелец видел: весь список целиком
	if !bot.LeaveCardFits(&outbox.Draft{Status: outbox.Pending, Leave: spec}, leaveTitle(), note) {
		return nil, &Bad{Msg: fmt.Sprintf("Список из %d чатов с поводом не помещается в карточку бота целиком — "+
			"раздели его на партии поменьше (или сократи note) и создай несколько черновиков.", len(chats))}
	}
	d, err := outbox.New(s.DataDir()).Create(outbox.CreateOpts{TTLMin: s.DraftTTLMin, Note: note,
		Origin: draftOrigin(s), Leave: spec})
	if err != nil {
		return nil, err
	}
	logEvent(s, "draft_leave", "draft_id", d.ID, "count", len(chats), "chats", uniq)
	list := make([]*omap.Map, len(chats))
	for i, c := range chats {
		list[i] = omap.New().Set("id", c.ID).Set("title", c.Title).Set("kind", c.Kind)
	}
	out := omap.New().Set("draft_id", d.ID).Set("count", len(chats)).Set("chats", list).Set("expires_at", d.ExpiresAt)
	// выход необратим — только кнопкой владельца, даже где разрешена автоотправка
	return finishDraft(ctx, s, config.ChatRule{Title: leaveTitle()}, d, out, note, false)
}

// leaveSnaps — снимки для черновика. Лички, боты, Избранное и ненайденные —
// отказ сразу, с перечнем: выходить из них нечего. Сбой сети, FLOOD_WAIT и
// прочие ошибки Telegram — не «не найден»: они возвращаются как есть.
func leaveSnaps(ids []int64, peers []tgc.LeavePeer, errs []error) ([]outbox.LeaveChat, error) {
	var (
		chats []outbox.LeaveChat
		bad   []string
	)
	for i, id := range ids {
		if err := errs[i]; err != nil && !errors.Is(err, tgc.ErrNotFound) {
			return nil, fmt.Errorf("чат %d: не удалось проверить: %w", id, err)
		}
	}
	for i, id := range ids {
		p := peers[i]
		switch {
		case errs[i] != nil:
			bad = append(bad, fmt.Sprintf("%d — не найден среди чатов аккаунта", id))
		case p.Kind == "channel" || p.Kind == "supergroup" || p.Kind == "group":
			chats = append(chats, outbox.LeaveChat{ID: p.ID, Kind: p.Kind, Hash: p.Hash, Title: p.Title, Username: p.Username})
		default:
			bad = append(bad, fmt.Sprintf("%d — личка, бот или Избранное: из них не выходят", id))
		}
	}
	if len(bad) > 0 {
		return nil, &Bad{Msg: "Черновик не создан: " + strings.Join(bad, "; ") +
			". Убери их из chat_ids — выходить можно только из каналов и групп."}
	}
	return chats, nil
}

// draftSendable — sendable для черновика. Выход из чатов ни в какой чат не
// пишет: его чаты — снимком в черновике, белый список его не касается.
func draftSendable(s *config.Settings, d *outbox.Draft) (config.ChatRule, error) {
	if d.Leave == nil {
		return sendable(s, d.Chat)
	}
	if err := leaveAllowed(s); err != nil {
		return config.ChatRule{}, err
	}
	return config.ChatRule{Title: leaveTitle()}, nil
}

// ── выполнение (DeliverApproved) ─────────────────────────────────────────

type leaver interface {
	LeaveChat(ctx context.Context, marked, hash int64) error
}

// loadLeaveSettings — свежие настройки профиля перед исполнением выхода
// (RunButtons мог загрузить настройки до 25с назад, а право manage_folders
// успели отозвать). Тесты подменяют.
var loadLeaveSettings = config.Load

// deliverLeave — владелец нажал «Выйти»: выход по снимкам, итог — в черновик.
func deliverLeave(ctx context.Context, s *config.Settings, d *outbox.Draft, by string) (*omap.Map, error) {
	if s.Agent != nil {
		return nil, denied("Агенту из контейнера запрещено выходить из каналов и групп.")
	}
	fresh, err := loadLeaveSettings()
	if err != nil {
		return nil, notSent(err)
	}
	if err := leaveReady(fresh); err != nil {
		return nil, err
	}
	s = fresh
	if !byButton(d) {
		return nil, denied("Черновик %s одобрен не кнопкой владельца в боте (%s): выход из чатов — только по ней.",
			d.ID, d.ApprovedBy())
	}
	var out *omap.Map
	started := false
	err = tgc.Run(ctx, s, tgc.Opts{Wait: 300 * time.Second, Caller: "leave_chats"}, func(ctx context.Context, c *tgc.Conn) error {
		started = true
		var err error
		out, err = runLeave(ctx, s, c, d)
		return err
	})
	if err != nil {
		if !started {
			return nil, notSent(err) // сессия не взялась: ни одного выхода не было
		}
		return nil, err
	}
	afterManage(ctx, s)
	box := outbox.New(s.DataDir())
	markSentDurably(s, box, d.ID, 0)
	left, failed, _ := leaveCounts(d.Leave)
	logEvent(s, "leave", "draft_id", d.ID, "approved_by", by, "left", left, "failed", failed)
	return out.Set("draft_id", d.ID), nil
}

// leaveSave — записать итог одного чата в черновик (тесты подменяют).
var leaveSave = func(s *config.Settings, draftID string, i int, ch outbox.LeaveChat) error {
	_, err := outbox.New(s.DataDir()).Update(draftID, func(x *outbox.Draft) error {
		if x.Leave == nil || i >= len(x.Leave.Chats) || x.Leave.Chats[i].ID != ch.ID {
			return fmt.Errorf("в черновике %s нет чата %d на месте %d", draftID, ch.ID, i+1)
		}
		x.Leave.Chats[i] = ch
		return nil
	})
	return err
}

// leaveUnknown — пометка в Error: запрос ушёл, ответ Telegram потерян.
const leaveUnknown = "исход неизвестен — ответ Telegram потерян"

// runLeave — выйти из каждого чата снимка. Итог каждого чата записывается в
// черновик сразу, до следующего: обрыв посередине не теряет, из каких уже
// вышли. Не записался — дальше не иду (ошибка, без «sent»). Сбой одного чата
// остальные не останавливает; итог по каждому — в аудит и в черновик
// (tg_wait_approval). Не вышло ни из одного — Denied: повтор — tg_send_draft.
func runLeave(ctx context.Context, s *config.Settings, c leaver, d *outbox.Draft) (*omap.Map, error) {
	chats := slices.Clone(d.Leave.Chats)
	defer func() { d.Leave.Chats = chats }()
	for i := range chats {
		ch := &chats[i]
		if ch.Left {
			continue // прошлая попытка уже вышла
		}
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("выход прерван до чата %d: %w", ch.ID, err)
		}
		ch.Error = ""
		err := c.LeaveChat(ctx, ch.ID, ch.Hash)
		switch {
		case err == nil:
			ch.Left = true
			logEvent(s, "chat_left", "draft_id", d.ID, "chat_id", ch.ID, "title", ch.Title)
		case tgc.RPCMessage(err) == "USER_NOT_PARTICIPANT":
			ch.Left = true
			logEvent(s, "chat_left", "draft_id", d.ID, "chat_id", ch.ID, "title", ch.Title, "already", true)
		case tgc.Rejected(err) || tgc.BeforeSend(err):
			ch.Error = truncate(err.Error(), 300)
			logEvent(s, "chat_leave_failed", "draft_id", d.ID, "chat_id", ch.ID, "title", ch.Title, "error", ch.Error)
		default:
			ch.Error = truncate(leaveUnknown+": "+err.Error()+" — проверь, остался ли аккаунт в чате", 300)
			logEvent(s, "chat_leave_failed", "draft_id", d.ID, "chat_id", ch.ID, "title", ch.Title, "error", ch.Error,
				"unknown", true)
		}
		if err := leaveSave(s, d.ID, i, *ch); err != nil {
			logEvent(s, "leave_save_failed", "draft_id", d.ID, "chat_id", ch.ID, "error", err.Error())
			return nil, fmt.Errorf("итог выхода из чата %d не записался в черновик (%v) — остальные чаты не трогаю; "+
				"что уже сделано — в аудите (chat_left)", ch.ID, err)
		}
	}
	if left, _, first := leaveCounts(&outbox.LeaveSpec{Chats: chats}); left == 0 {
		return nil, denied("Выход не подтверждён ни для одного из %d чатов (%s). Итог по каждому — tg_wait_approval; "+
			"повтор — tg_send_draft(draft_id).", len(chats), first)
	}
	return leaveResult(&outbox.LeaveSpec{Chats: chats}).Set("format", "leave"), nil
}

// leaveResult — итог агенту: из каких вышел, где не вышло и почему, а до
// выхода — какие ждут (pending).
func leaveResult(l *outbox.LeaveSpec) *omap.Map {
	left, failed, rest := []any{}, []any{}, []any{}
	for _, c := range l.Chats {
		item := omap.New().Set("id", c.ID).Set("title", c.Title)
		switch {
		case c.Left:
			left = append(left, item)
		case c.Error != "":
			failed = append(failed, item.Set("error", c.Error))
		default:
			rest = append(rest, item)
		}
	}
	out := omap.New().Set("left", left).Set("failed", failed)
	if len(rest) > 0 {
		out.Set("pending", rest)
	}
	return out
}

// leaveCounts — сколько вышло, сколько нет и первая ошибка.
func leaveCounts(l *outbox.LeaveSpec) (left, failed int, first string) {
	for _, c := range l.Chats {
		switch {
		case c.Left:
			left++
		case c.Error != "":
			if failed == 0 {
				first = c.Error
			}
			failed++
		}
	}
	return left, failed, first
}

// leaveSummary — итог в карточке.
func leaveSummary(d *outbox.Draft) string {
	left, failed, _ := leaveCounts(d.Leave)
	at := time.Now()
	if d.SentAt != nil {
		if t, err := time.Parse(time.RFC3339, *d.SentAt); err == nil {
			at = t.Local()
		}
	}
	out := fmt.Sprintf("✅ **Вышел** из %d из %d в %s", left, len(d.Leave.Chats), at.Format("15:04"))
	if failed > 0 {
		out += fmt.Sprintf("; выход не подтверждён — %d (подробности у агента)", failed)
	}
	return out
}
