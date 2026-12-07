package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/gotd/td/tgerr"

	"tgagent/internal/audit"
	"tgagent/internal/config"
	"tgagent/internal/omap"
	"tgagent/internal/outbox"
	"tgagent/internal/tgc"
)

// leaveEnv — профиль с ботом подтверждений и правом раскладки; снимки чатов
// отдаёт peers (без сети), ошибки поиска — lookupErrs; карточка уходит с id 501.
func leaveEnv(t *testing.T, peers map[int64]tgc.LeavePeer) (*config.Settings, *cardFake) {
	return leaveEnvCard(t, peers, nil, func(context.Context, *outbox.Draft) (int64, error) { return 501, nil })
}

func leaveEnvCard(t *testing.T, peers map[int64]tgc.LeavePeer, lookupErrs map[int64]error,
	send func(context.Context, *outbox.Draft) (int64, error)) (*config.Settings, *cardFake) {
	t.Helper()
	s, f := cardEnv(t, send, nil)
	s.SendPolicy, s.DraftTTLMin = "bot_approval", 60
	s.Manage.Folders = true
	old, oldLoad := leaveLookup, loadLeaveSettings
	loadLeaveSettings = func() (*config.Settings, error) { return s, nil }
	leaveLookup = func(_ context.Context, _ *config.Settings, ids []int64) ([]tgc.LeavePeer, []error, error) {
		out, errs := make([]tgc.LeavePeer, len(ids)), make([]error, len(ids))
		for i, id := range ids {
			p, ok := peers[id]
			switch {
			case lookupErrs[id] != nil:
				errs[i] = lookupErrs[id]
			case !ok:
				errs[i] = fmt.Errorf("чат %d: %w", id, tgc.ErrNotFound)
			}
			out[i] = p
		}
		return out, errs, nil
	}
	t.Cleanup(func() { leaveLookup, loadLeaveSettings = old, oldLoad })
	return s, f
}

var leavePeers = map[int64]tgc.LeavePeer{
	-1001: {ID: -1001, Kind: "channel", Hash: 11, Title: "Канал", Username: "chan"},
	-1002: {ID: -1002, Kind: "supergroup", Hash: 22, Title: "Супер"},
	-7:    {ID: -7, Kind: "group", Title: "Группа"},
	555:   {ID: 555, Kind: "user", Title: "Вася"},
	777:   {ID: 777, Kind: "self", Title: "Избранное"},
}

func TestDraftLeaveChecks(t *testing.T) {
	ctx := context.Background()
	remote := &config.Settings{Agent: &config.Agent{Name: "bala"}, Manage: config.Manage{Folders: true}}
	var dn *Denied
	if _, err := DraftLeave(ctx, remote, []int64{-1001}, ""); !errors.As(err, &dn) {
		t.Fatalf("агент из контейнера: %v", err)
	}
	var bad *Bad
	for _, n := range []string{config.NetMAX, config.NetWA} {
		if _, err := DraftLeave(ctx, &config.Settings{Network: n, Manage: config.Manage{Folders: true}}, []int64{-1001}, ""); !errors.As(err, &bad) {
			t.Fatalf("%s: %v", n, err)
		}
	}
	s, _ := leaveEnv(t, leavePeers)
	s.Manage.Folders = false
	if _, err := DraftLeave(ctx, s, []int64{-1001}, ""); !errors.As(err, &dn) {
		t.Fatalf("без manage_folders: %v", err)
	}
	s.Manage.Folders = true
	for name, ids := range map[string][]int64{
		"пусто":     {0},
		"личка":     {-1001, 555},
		"Избранное": {777},
		"не найден": {-1001, -999},
	} {
		if _, err := DraftLeave(ctx, s, ids, ""); !errors.As(err, &bad) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	many := make([]int64, maxLeave+1)
	for i := range many {
		many[i] = int64(-100 - i)
	}
	if _, err := DraftLeave(ctx, s, many, ""); !errors.As(err, &bad) {
		t.Fatalf("больше %d: %v", maxLeave, err)
	}
	if drafts, _ := outbox.New(s.DataDir()).List(""); len(drafts) != 0 {
		t.Fatalf("при отказе созданы черновики: %d", len(drafts))
	}
}

// Список, который не помещается в карточку целиком, — отказ с подсказкой
// разбить его: кнопка не подтверждает чаты, которых владелец не видел.
func TestDraftLeaveTooLongCard(t *testing.T) {
	peers := map[int64]tgc.LeavePeer{}
	var ids []int64
	for i := range maxLeave {
		id := int64(-1000000 - i)
		peers[id] = tgc.LeavePeer{ID: id, Kind: "channel", Hash: 1, Title: fmt.Sprintf("%02d %s", i, strings.Repeat("я", 80)),
			Username: "u" + strings.Repeat("x", 30)}
		ids = append(ids, id)
	}
	s, _ := leaveEnv(t, peers)
	var bad *Bad
	_, err := DraftLeave(context.Background(), s, ids, "")
	if !errors.As(err, &bad) || !strings.Contains(err.Error(), "партии") {
		t.Fatalf("длинный список: %v", err)
	}
	if drafts, _ := outbox.New(s.DataDir()).List(""); len(drafts) != 0 {
		t.Fatalf("создан черновик: %d", len(drafts))
	}
	// первые несколько — помещаются
	if _, err := DraftLeave(context.Background(), s, ids[:3], ""); err != nil {
		t.Fatalf("короткий список: %v", err)
	}
}

// Сбой сети и FLOOD_WAIT при проверке — это не «не найден»: ошибка
// возвращается как есть, черновик не создаётся.
func TestDraftLeaveLookupError(t *testing.T) {
	flood := tgerr.New(420, "FLOOD_WAIT_30")
	s, _ := leaveEnvCard(t, leavePeers, map[int64]error{-1002: flood},
		func(context.Context, *outbox.Draft) (int64, error) { return 501, nil })
	_, err := DraftLeave(context.Background(), s, []int64{-1001, -1002}, "")
	var bad *Bad
	if err == nil || errors.As(err, &bad) || !errors.Is(err, flood) || strings.Contains(err.Error(), "не найден") {
		t.Fatalf("ошибка поиска: %v", err)
	}
	if drafts, _ := outbox.New(s.DataDir()).List(""); len(drafts) != 0 {
		t.Fatalf("создан черновик: %d", len(drafts))
	}
}

// Черновик выхода: снимки без повторов, карточка в боте, только pending —
// автоотправки нет; tg_send_draft до нажатия отказывает.
func TestDraftLeaveNeverAuto(t *testing.T) {
	s, f := leaveEnv(t, leavePeers)
	s.AutoSendDelaySec = 1
	ctx := context.Background()
	out, err := DraftLeave(ctx, s, []int64{-1001, -7, -1001, -1002}, "чистка")
	if err != nil {
		t.Fatal(err)
	}
	id, _ := out.Get("draft_id")
	d, err := outbox.New(s.DataDir()).Get(id.(string))
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != outbox.Pending || d.SendAt != nil || d.BotMessageID == nil || *d.BotMessageID != 501 {
		t.Fatalf("status=%s send_at=%v card=%v", d.Status, d.SendAt, d.BotMessageID)
	}
	if _, _, sched := f.get(); sched != 0 {
		t.Fatal("выход поставлен на автоотправку")
	}
	if d.Leave == nil || len(d.Leave.Chats) != 3 {
		t.Fatalf("снимки: %+v", d.Leave)
	}
	if c := d.Leave.Chats[0]; c.ID != -1001 || c.Hash != 11 || c.Kind != "channel" || c.Title != "Канал" {
		t.Fatalf("снимок: %+v", c)
	}
	var dn *Denied
	if _, err := SendDraft(ctx, s, d.ID, "да, выходи"); !errors.As(err, &dn) {
		t.Fatalf("tg_send_draft до кнопки: %v", err)
	}
	s.SendPolicy = "agent_confirm" // даже если режим сменили — согласие в диалоге не кнопка владельца
	if _, err := SendDraft(ctx, s, d.ID, "да, выходи"); !errors.As(err, &dn) {
		t.Fatalf("agent_confirm: %v", err)
	}
	if cur, _ := outbox.New(s.DataDir()).Get(d.ID); cur.Status != outbox.Pending {
		t.Fatalf("статус после отказа: %s", cur.Status)
	}
	if _, err := DraftLeave(ctx, s, []int64{-1001}, ""); err == nil {
		t.Fatal("без бота подтверждений черновик создан")
	}
}

// Карточка не пришла — подсказка не предлагает tg approve: выход только
// кнопкой.
func TestDraftLeaveNoCardHint(t *testing.T) {
	s, _ := leaveEnvCard(t, leavePeers, nil, func(context.Context, *outbox.Draft) (int64, error) {
		return 0, errors.New("бот недоступен")
	})
	out, err := DraftLeave(context.Background(), s, []int64{-1001}, "")
	if err != nil {
		t.Fatal(err)
	}
	next, _ := out.Get("next_step")
	if n := next.(string); strings.Contains(n, "approve") && !strings.Contains(n, "tg approve его не одобряет") ||
		strings.Contains(n, "--send") || !strings.Contains(n, "ТОЛЬКО кнопкой") {
		t.Fatalf("подсказка: %s", n)
	}
}

func newLeaveDraft(t *testing.T, s *config.Settings) *outbox.Draft {
	t.Helper()
	out, err := DraftLeave(context.Background(), s, []int64{-1001, -7}, "")
	if err != nil {
		t.Fatal(err)
	}
	id, _ := out.Get("draft_id")
	d, err := outbox.New(s.DataDir()).Get(id.(string))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Одобрить выход можно только кнопкой в боте: GUI и правка текстом —
// отказ; одобренный не кнопкой (tg approve старой сборки, ручная правка
// базы) не исполняется, как и после отзыва manage_folders.
func TestLeaveOnlyButton(t *testing.T) {
	s, _ := leaveEnv(t, leavePeers)
	ctx := context.Background()
	box := outbox.New(s.DataDir())
	d := newLeaveDraft(t, s)

	var dn *Denied
	if _, err := ApproveAndSend(ctx, s, d.ID, "gui"); !errors.As(err, &dn) {
		t.Fatalf("GUI: %v", err)
	}
	var bad *Bad
	if err := EditDraft(ctx, s, d.ID, "текст", "gui"); !errors.As(err, &bad) {
		t.Fatalf("правка: %v", err)
	}
	if cur, _ := box.Get(d.ID); cur.Status != outbox.Pending || cur.Text != "" {
		t.Fatalf("после отказов: %s %q", cur.Status, cur.Text)
	}

	// одобрен не кнопкой — не исполняется, остаётся approved с ошибкой
	if _, err := box.Approve(d.ID, "human"); err != nil {
		t.Fatal(err)
	}
	if _, err := DeliverApproved(ctx, s, d.ID, "tg approve --send"); !errors.As(err, &dn) {
		t.Fatalf("одобрен не кнопкой: %v", err)
	}
	if cur, _ := box.Get(d.ID); cur.Status != outbox.Approved || cur.SendError == nil {
		t.Fatalf("после отказа: %s %v", cur.Status, cur.SendError)
	}

	// одобрен кнопкой: права на месте — до выхода пускает; manage_folders
	// отозвали между созданием и выходом — отказ до сети
	d2 := newLeaveDraft(t, s)
	if _, err := box.Approve(d2.ID, "telegram_button:42"); err != nil {
		t.Fatal(err)
	}
	d2, _ = box.Get(d2.ID)
	if !byButton(d2) || leaveReady(s) != nil {
		t.Fatalf("кнопка: by=%q ready=%v", d2.ApprovedBy(), leaveReady(s))
	}
	s.Manage.Folders = false
	if _, err := DeliverApproved(ctx, s, d2.ID, "telegram_button"); !errors.As(err, &dn) {
		t.Fatalf("manage_folders отозван: %v", err)
	}
	s.Manage.Folders = true
	s.SendPolicy = "agent_confirm"
	if _, err := deliverLeave(ctx, s, d2, "owner"); !errors.As(err, &bad) {
		t.Fatalf("бот подтверждений выключен: %v", err)
	}
	if cur, _ := box.Get(d2.ID); cur.Status != outbox.Approved {
		t.Fatalf("статус: %s", cur.Status)
	}
}

// R2 P1: если обработчик кнопки передал устаревший s с Manage.Folders=true,
// но свежие настройки профиля уже отзывают право (или не читаются), deliverLeave
// останавливается до сети и не вызывает LeaveChat.
func TestLeaveRevokedInFreshSettingsStopsBeforeRPC(t *testing.T) {
	ctx := context.Background()
	s, _ := leaveEnv(t, leavePeers)
	box := outbox.New(s.DataDir())
	d := newLeaveDraft(t, s)
	if _, err := box.Approve(d.ID, "telegram_button:42"); err != nil {
		t.Fatal(err)
	}
	d, _ = box.Get(d.ID)

	// Переданный s по-прежнему имеет Manage.Folders=true, а свежая загрузка — false.
	revoked := *s
	revoked.Manage.Folders = false
	loadLeaveSettings = func() (*config.Settings, error) { return &revoked, nil }
	var dn *Denied
	if _, err := deliverLeave(ctx, s, d, "telegram_button:42"); !errors.As(err, &dn) {
		t.Fatalf("отозванное в свежих настройках право должно вернуть Denied до RPC, получили: %v", err)
	}

	// Ошибка чтения свежих настроек тоже останавливает выход до RPC.
	loadErr := errors.New("config read failed")
	loadLeaveSettings = func() (*config.Settings, error) { return nil, loadErr }
	if _, err := deliverLeave(ctx, s, d, "telegram_button:42"); !errors.Is(err, loadErr) {
		t.Fatalf("ошибка загрузки свежих настроек должна пробрасываться до RPC, получили: %v", err)
	}
}

// Итог в карточке при ручном повторе — «Вышел из …», а не «Отправлено (id <nil>)».
func TestLeaveCloseCard(t *testing.T) {
	s, f := leaveEnv(t, leavePeers)
	box := outbox.New(s.DataDir())
	d := newLeaveDraft(t, s)
	if _, err := box.Approve(d.ID, "telegram_button:42"); err != nil {
		t.Fatal(err)
	}
	if _, err := box.Update(d.ID, func(x *outbox.Draft) error { x.Leave.Chats[0].Left = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := box.MarkSent(d.ID, 0, audit.Now()); err != nil {
		t.Fatal(err)
	}
	CloseCard(context.Background(), s, d.ID, omap.New().Set("left", []any{}), "")
	shown, _, _ := f.get()
	if len(shown) != 1 || !strings.Contains(shown[0], "Вышел") || strings.Contains(shown[0], "Отправлено") {
		t.Fatalf("итог в карточке: %q", shown)
	}
}

type fakeLeaver struct {
	calls  [][2]int64
	errs   map[int64]error
	before func(marked int64)
}

func (f *fakeLeaver) LeaveChat(_ context.Context, marked, hash int64) error {
	if f.before != nil {
		f.before(marked)
	}
	f.calls = append(f.calls, [2]int64{marked, hash})
	return f.errs[marked]
}

func leaveChats() []outbox.LeaveChat {
	return []outbox.LeaveChat{
		{ID: -1001, Kind: "channel", Hash: 11, Title: "Канал"},
		{ID: -7, Kind: "group", Title: "Группа"},
		{ID: -1002, Kind: "supergroup", Hash: 22, Title: "Супер"},
		{ID: -1003, Kind: "supergroup", Hash: 33, Title: "Сеть"},
	}
}

// Сбой одного чата не останавливает остальные; итог по каждому — в аудит и
// черновик, причём сразу после своего чата; повтор пропускает уже покинутые;
// потерянный ответ Telegram помечен как неизвестный исход.
func TestRunLeavePartial(t *testing.T) {
	s, _ := leaveEnv(t, leavePeers)
	ctx := context.Background()
	box := outbox.New(s.DataDir())
	d, err := box.Create(outbox.CreateOpts{TTLMin: 60, Leave: &outbox.LeaveSpec{Chats: leaveChats()}})
	if err != nil {
		t.Fatal(err)
	}
	c := &fakeLeaver{errs: map[int64]error{
		-7:    tgerr.New(400, "CHAT_ADMIN_REQUIRED"),
		-1002: tgerr.New(400, "USER_NOT_PARTICIPANT"),
		-1003: errors.New("connection reset"),
	}}
	// перед каждым следующим чатом итог предыдущих уже в базе
	done := 0
	c.before = func(int64) {
		cur, _ := box.Get(d.ID)
		for i := range done {
			if ch := cur.Leave.Chats[i]; !ch.Left && ch.Error == "" {
				t.Errorf("итог чата %d не записан до следующего: %+v", ch.ID, ch)
			}
		}
		done++
	}
	out, err := runLeave(ctx, s, c, d)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.calls) != 4 || c.calls[0] != [2]int64{-1001, 11} || c.calls[2] != [2]int64{-1002, 22} {
		t.Fatalf("вызовы: %v", c.calls)
	}
	left, _ := out.Get("left")
	failed, _ := out.Get("failed")
	if len(left.([]any)) != 2 || len(failed.([]any)) != 2 {
		t.Fatalf("итог: %v / %v", left, failed)
	}
	saved, _ := box.Get(d.ID)
	ch := saved.Leave.Chats
	if !ch[0].Left || ch[1].Left || ch[1].Error == "" || !ch[2].Left || ch[3].Left {
		t.Fatalf("итог в черновике: %+v", ch)
	}
	if strings.Contains(ch[1].Error, leaveUnknown) || !strings.Contains(ch[3].Error, leaveUnknown) {
		t.Fatalf("неизвестный исход: отказ %q, сеть %q", ch[1].Error, ch[3].Error)
	}
	raw, _ := os.ReadFile(s.AuditPath())
	if n := strings.Count(string(raw), `"chat_left"`); n != 2 {
		t.Fatalf("chat_left в аудите: %d\n%s", n, raw)
	}
	if n := strings.Count(string(raw), `"chat_leave_failed"`); n != 2 {
		t.Fatalf("chat_leave_failed в аудите: %d", n)
	}
	if sum := leaveSummary(saved); !strings.Contains(sum, "из 2 из 4") || !strings.Contains(sum, "выход не подтверждён — 2") {
		t.Fatalf("итог в карточке: %s", sum)
	}

	// повтор: только то, что не вышло; снова не вышло — Denied
	c.calls, c.before = nil, nil
	if _, err := runLeave(ctx, s, c, saved); err != nil {
		t.Fatal(err) // вышли раньше из двух — это уже итог
	}
	if len(c.calls) != 2 || c.calls[0][0] != -7 || c.calls[1][0] != -1003 {
		t.Fatalf("повтор: %v", c.calls)
	}
	all, _ := box.Create(outbox.CreateOpts{TTLMin: 60, Leave: &outbox.LeaveSpec{Chats: []outbox.LeaveChat{{ID: -7, Kind: "group"}}}})
	var dn *Denied
	if _, err := runLeave(ctx, s, c, all); !errors.As(err, &dn) {
		t.Fatalf("ни из одного: %v", err)
	}
}

// Итог чата не записался в черновик — дальше не идём и ошибку возвращаем
// (без «вышел» и без отметки sent): остальные чаты остаются нетронутыми.
func TestRunLeaveSaveFailure(t *testing.T) {
	s, _ := leaveEnv(t, leavePeers)
	box := outbox.New(s.DataDir())
	d, err := box.Create(outbox.CreateOpts{TTLMin: 60, Leave: &outbox.LeaveSpec{Chats: leaveChats()}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := box.Approve(d.ID, "telegram_button:42"); err != nil {
		t.Fatal(err)
	}
	old := leaveSave
	saves := 0
	leaveSave = func(s *config.Settings, id string, i int, ch outbox.LeaveChat) error {
		if saves++; saves == 2 {
			return errors.New("disk full")
		}
		return old(s, id, i, ch)
	}
	t.Cleanup(func() { leaveSave = old })
	c := &fakeLeaver{}
	out, err := runLeave(context.Background(), s, c, d)
	if err == nil || out != nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("сбой записи: %v %v", out, err)
	}
	var dn *Denied
	if errors.As(err, &dn) {
		t.Fatalf("сбой записи — не Denied: %v", err)
	}
	if len(c.calls) != 2 {
		t.Fatalf("после сбоя записи продолжил: %v", c.calls)
	}
	saved, _ := box.Get(d.ID)
	if saved.Status != outbox.Approved || !saved.Leave.Chats[0].Left || saved.Leave.Chats[1].Left || saved.Leave.Chats[2].Left {
		t.Fatalf("черновик: %s %+v", saved.Status, saved.Leave.Chats)
	}
	raw, _ := os.ReadFile(s.AuditPath())
	if !strings.Contains(string(raw), `"leave_save_failed"`) {
		t.Fatal("нет leave_save_failed в аудите")
	}
}
