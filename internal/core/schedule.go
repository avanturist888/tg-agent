package core

// Нативные отложенные сообщения Telegram (schedule_at): сообщение после
// обычного одобрения уходит в очередь Telegram, а публикует его сам Telegram.
// Окно автоотправки (Draft.SendAt) — отдельный, местный отсчёт до отправки.

import (
	"slices"
	"strings"
	"time"

	"tgagent/internal/config"
	"tgagent/internal/outbox"
	"tgagent/internal/tgc"
)

const (
	scheduleMinAhead = 30 * time.Second
	scheduleMaxAhead = 365 * 24 * time.Hour // предел Telegram
	// scheduleSendLead — сколько должно оставаться до публикации, когда
	// черновик уходит: впритык Telegram не отложит, а опубликует сразу.
	scheduleSendLead = tgc.ScheduleLead

	// scheduleCheck — сообщение могло дойти: новый черновик вслепую задвоил бы его.
	scheduleCheck = "Не повторяй и не создавай новый черновик вслепую: сообщение целиком или часть могли встать в " +
		"отложенные Telegram или уже выйти. Сначала проверь историю чата (tg_read_chat) и отложенные (их видит " +
		"только владелец в Telegram) — новый черновик лишь на то, чего там нет."
)

// parseScheduleAt — schedule_at из запроса агента; "" — nil, публикация сразу.
func parseScheduleAt(s *config.Settings, auto bool, raw string) (*time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if n := netOf(s); n != nil {
		return nil, &Bad{Msg: "В " + n.name() + " нет нативных отложенных сообщений — используй schedule_at только для Telegram."}
	}
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, &Bad{Msg: "schedule_at: нужно время RFC3339 с часовым поясом, например 2026-12-17T22:22:00+03:00."}
	}
	least := scheduleMinAhead
	if auto { // раньше, чем кончится окно на отмену, черновик не уйдёт
		least = max(least, time.Duration(s.AutoSendDelaySec)*time.Second+scheduleSendLead+5*time.Second)
	}
	switch left := at.Sub(tgc.ServerNow()); {
	case left < least:
		return nil, &Bad{Msg: "schedule_at: время уже прошло или слишком близко — нужно не раньше чем через " + least.String() + "."}
	case left > scheduleMaxAhead:
		return nil, &Bad{Msg: "schedule_at: Telegram откладывает не дальше чем на 365 дней."}
	}
	return &at, nil
}

// scheduleText — schedule_at черновика в ответах агенту.
func scheduleText(d *outbox.Draft) string { return d.ScheduleAt.Format(time.RFC3339) }

// scheduleMissed — отложить к назначенному времени уже не успеть.
func scheduleMissed(d *outbox.Draft) bool {
	return d.ScheduleAt != nil && d.ScheduleAt.Sub(tgc.ServerNow()) < scheduleSendLead
}

// scheduleAdvice — что делать с черновиком, который уже не отправить к schedule_at.
func scheduleAdvice(d *outbox.Draft) string {
	if d.MaybeSent {
		return scheduleCheck
	}
	return "Сообщение не ушло, повторять этот черновик бесполезно. Нужно ещё — новый черновик с новым schedule_at."
}

// wasQueued — Telegram действительно отложил сообщение: оно ещё ждёт
// публикации или уже вышло из очереди (RelinkScheduled).
func wasQueued(d *outbox.Draft) bool {
	return d.HasScheduledPending() || slices.ContainsFunc(d.HistoryEvents(), func(h map[string]any) bool {
		return h["event"] == "scheduled_sent"
	})
}

// mixedSchedule — при отложенной отправке часть слотов встала в очередь,
// а часть Telegram опубликовал сразу (ещё до обычной публикации по расписанию).
func mixedSchedule(d *outbox.Draft) bool {
	if d.ScheduleAt == nil || !d.HasScheduledPending() || len(d.FileScheduled) == 0 {
		return false
	}
	if slices.ContainsFunc(d.HistoryEvents(), func(h map[string]any) bool {
		return h["event"] == "scheduled_sent"
	}) {
		return false
	}
	if d.MessageID != nil && *d.MessageID > 0 && !d.MainScheduled {
		return true
	}
	return slices.Contains(d.FileScheduled, false)
}
