package outbox

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tgagent/internal/store"
)

func approvedDraft(t *testing.T, o *Outbox) *Draft {
	t.Helper()
	d, err := o.Create(CreateOpts{Chat: "c", Text: "hi", TTLMin: 60})
	if err != nil {
		t.Fatal(err)
	}
	if d, err = o.Approve(d.ID, "test"); err != nil {
		t.Fatal(err)
	}
	return d
}

// Захват — ровно у одного из многих одновременных путей.
func TestClaimSendOnce(t *testing.T) {
	o := New(t.TempDir())
	d := approvedDraft(t, o)
	var (
		won  atomic.Int32
		busy atomic.Int32
		wg   sync.WaitGroup
		mu   sync.Mutex
		held []*Claim
	)
	for range 10 {
		wg.Go(func() {
			c, _, err := o.ClaimSend(d.ID)
			switch {
			case errors.Is(err, ErrSending):
				busy.Add(1)
			case err != nil:
				t.Error(err)
			case c != nil:
				won.Add(1)
				mu.Lock()
				held = append(held, c)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if won.Load() != 1 || busy.Load() != 9 {
		t.Fatalf("won %d busy %d", won.Load(), busy.Load())
	}
	held[0].Release()
	c, _, err := o.ClaimSend(d.ID)
	if c == nil || err != nil {
		t.Fatalf("после Release: %v", err)
	}
	c.Release()
}

// Не approved — отправлять нечего: захвата нет, статус — в черновике.
func TestClaimSendNotApproved(t *testing.T) {
	o := New(t.TempDir())
	d, err := o.Create(CreateOpts{Chat: "c", Text: "hi", TTLMin: 60})
	if err != nil {
		t.Fatal(err)
	}
	c, cur, err := o.ClaimSend(d.ID)
	if c != nil || err != nil || cur.Status != Pending {
		t.Fatalf("%v %v %+v", c, err, cur)
	}
	if _, _, err := o.ClaimSend("nope"); err == nil {
		t.Fatal("нет черновика — нет ошибки")
	}
}

func setSender(t *testing.T, o *Outbox, id string, pid int, since float64) {
	t.Helper()
	db, err := store.Open(o.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE drafts SET sender_pid = ?, sender_since = ? WHERE id = ?", pid, since, id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// Отметка живого другого процесса держит; умершего — нет (досылка после
// падения берёт черновик сразу, без ожиданий и возраста).
func TestClaimSendOtherProcess(t *testing.T) {
	o := New(t.TempDir())
	d := approvedDraft(t, o)
	alive := true
	was := pidAlive
	pidAlive = func(pid int, since float64) bool { return pid == 4242 && alive }
	t.Cleanup(func() { pidAlive = was })
	setSender(t, o, d.ID, 4242, float64(time.Now().Unix()))
	if _, _, err := o.ClaimSend(d.ID); !errors.Is(err, ErrSending) {
		t.Fatalf("живой чужой захват: %v", err)
	}
	alive = false
	c, _, err := o.ClaimSend(d.ID)
	if c == nil || err != nil {
		t.Fatalf("захват умершего не снят: %v", err)
	}
	c.Release()
}

// Своя отметка, которую не удалось снять (её нет в claims), не держит.
func TestClaimSendOwnOrphan(t *testing.T) {
	o := New(t.TempDir())
	d := approvedDraft(t, o)
	setSender(t, o, d.ID, os.Getpid(), 1)
	c, _, err := o.ClaimSend(d.ID)
	if c == nil || err != nil {
		t.Fatalf("свой осиротевший захват держит: %v", err)
	}
	c.Release()
}

// Создание не выбрасывает нерешённые черновики, сколько бы ни было решённых.
func TestCreateKeepsUndecided(t *testing.T) {
	o := New(t.TempDir())
	first, err := o.Create(CreateOpts{Chat: "c", Text: "ждёт", TTLMin: 600})
	if err != nil {
		t.Fatal(err)
	}
	for range keep + 5 {
		d, err := o.Create(CreateOpts{Chat: "c", Text: "x", TTLMin: 60})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := o.Cancel(d.ID, "t"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := o.Get(first.ID); err != nil {
		t.Fatalf("нерешённый выброшен: %v", err)
	}
	all, _ := o.List("")
	if len(all) > keep+2 {
		t.Fatalf("решённых не убрано: %d", len(all))
	}
}

// Протухание видно сразу и записывается с ближайшим изменением.
func TestExpiry(t *testing.T) {
	o := New(t.TempDir())
	d, err := o.Create(CreateOpts{Chat: "c", Text: "x", TTLMin: 0})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	if got, _ := o.Get(d.ID); got.Status != Expired {
		t.Fatalf("статус %s", got.Status)
	}
	if _, err := o.Approve(d.ID, "t"); err == nil {
		t.Fatal("протухший одобрен")
	}
}

// Уборка старых решённых не выбрасывает черновики, чей итог ещё не показан в
// карточке: ушедший с CardDue и с ждущим итогом в card_states.
func TestPruneKeepsUnshownCards(t *testing.T) {
	dir := t.TempDir()
	o := New(dir)
	bm := int64(7)
	sent := func() *Draft {
		d := approvedDraft(t, o)
		if _, err := o.Update(d.ID, func(d *Draft) error { d.BotMessageID = &bm; return nil }); err != nil {
			t.Fatal(err)
		}
		d, err := o.MarkSent(d.ID, 1, time.Now().Format(time.RFC3339))
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	due := sent()
	if !due.CardDue {
		t.Fatal("MarkSent не поставил CardDue")
	}
	queued := sent()
	if err := o.CardShownIf(queued.ID, Sent, queued.CardDueAt); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec("INSERT INTO "+store.TCardStates+"(key, body) VALUES(?, ?)", queued.ID, `{"card": 7, "status": "✅ ушло", "ver": 1, "shown": false}`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	gone := sent()
	if err := o.CardShownIf(gone.ID, Sent, gone.CardDueAt); err != nil {
		t.Fatal(err)
	}
	for range keep + 5 {
		d, err := o.Create(CreateOpts{Chat: "c", Text: "x", TTLMin: 60})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := o.Cancel(d.ID, "t"); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{due.ID, queued.ID} {
		if _, err := o.Get(id); err != nil {
			t.Fatalf("черновик с непоказанным итогом выброшен: %v", err)
		}
	}
	if _, err := o.Get(gone.ID); err == nil {
		t.Fatal("показанный итог не убран — проверка ничего не проверяет")
	}
}

// Уборка не выбрасывает черновик с квитанцией ушедшего (sent-unsaved): без
// него служба не допишет отметку отправки.
func TestPruneKeepsUnsavedReceipt(t *testing.T) {
	dir := t.TempDir()
	o := New(dir)
	d, err := o.Create(CreateOpts{Chat: "c", Text: "ушло", TTLMin: 60})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Cancel(d.ID, "t"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, store.UnsavedDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, store.UnsavedDir, d.ID), []byte(`{"message_id": 5}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for range keep + 5 {
		x, err := o.Create(CreateOpts{Chat: "c", Text: "x", TTLMin: 60})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := o.Cancel(x.ID, "t"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := o.Get(d.ID); err != nil {
		t.Fatalf("черновик с квитанцией выброшен: %v", err)
	}
}

// Черновик, который сейчас отправляет живой путь, не отменяется: сообщение
// всё равно уйдёт, а «отменено» было бы неправдой.
func TestCancelRefusedWhileSending(t *testing.T) {
	o := New(t.TempDir())
	d := approvedDraft(t, o)
	c, _, err := o.ClaimSend(d.ID)
	if err != nil || c == nil {
		t.Fatalf("захват: %v", err)
	}
	if _, err := o.Cancel(d.ID, "t"); !errors.Is(err, ErrSending) {
		t.Fatalf("отмена посреди отправки: %v", err)
	}
	c.Release()
	if _, err := o.Cancel(d.ID, "t"); err != nil {
		t.Fatalf("отмена после отпуска: %v", err)
	}
}

// Карточка привязалась, когда черновик уже ушёл (слали её дольше окна
// автоотправки): итог ждёт показа.
func TestAttachCardAfterSent(t *testing.T) {
	o := New(t.TempDir())
	d := approvedDraft(t, o)
	if _, err := o.MarkSent(d.ID, 1, time.Now().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	got, err := o.AttachCard(d.ID, 55)
	if err != nil || !got.CardDue {
		t.Fatalf("итог не ждёт показа: %v %v", err, got != nil && got.CardDue)
	}
}

// Отложенная отправка ушла: черновикам sent с Scheduled=true и id очереди
// ставится реальный id доставленного сообщения, а флаг Scheduled сбрасывается.
// Обычный (не отложенный) черновик с таким же числовым id не трогается.
func TestRelinkScheduled(t *testing.T) {
	o := New(t.TempDir())
	d := approvedDraft(t, o)
	if _, err := o.MarkSent(d.ID, 1000, time.Now().Format(time.RFC3339), SentMeta{PeerID: 77, Scheduled: true}); err != nil {
		t.Fatal(err)
	}
	plainSameID := approvedDraft(t, o)
	if _, err := o.MarkSent(plainSameID.ID, 1000, time.Now().Format(time.RFC3339), SentMeta{PeerID: -1000000000099}); err != nil {
		t.Fatal(err)
	}
	other := approvedDraft(t, o)
	if _, err := o.MarkSent(other.ID, 2000, time.Now().Format(time.RFC3339), SentMeta{PeerID: 77, Scheduled: true}); err != nil {
		t.Fatal(err)
	}
	otherPeer := approvedDraft(t, o)
	if _, err := o.MarkSent(otherPeer.ID, 1000, time.Now().Format(time.RFC3339), SentMeta{PeerID: 88, Scheduled: true}); err != nil {
		t.Fatal(err)
	}
	// Другой peer не должен тронуть черновик peer=77.
	if relinked, err := o.RelinkScheduled(999, [][2]int64{{1000, 3000}}); err != nil || len(relinked) != 0 {
		t.Fatalf("чужой peer перепривязал: %v %v", relinked, err)
	}
	relinked, err := o.RelinkScheduled(77, [][2]int64{{1000, 3000}, {9999, 4444}})
	if err != nil {
		t.Fatal(err)
	}
	if len(relinked) != 1 || relinked[0].ID != d.ID || relinked[0].Queue != 1000 || relinked[0].Real != 3000 {
		t.Fatalf("relinked = %+v", relinked)
	}
	got, err := o.Get(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.MessageID == nil || *got.MessageID != 3000 || got.Scheduled || got.PeerID != 77 {
		t.Fatalf("got = %+v, ждали message_id=3000 Scheduled=false PeerID=77", got)
	}
	if got, _ := o.Get(plainSameID.ID); got.MessageID == nil || *got.MessageID != 1000 || got.Scheduled {
		t.Fatalf("неотложенный черновик с тем же id переписан: %+v", got)
	}
	if got, _ := o.Get(other.ID); got.MessageID == nil || *got.MessageID != 2000 || !got.Scheduled {
		t.Fatalf("чужой черновик переписан: %+v", got)
	}
	if got, _ := o.Get(otherPeer.ID); got.MessageID == nil || *got.MessageID != 1000 || !got.Scheduled {
		t.Fatalf("отложенный черновик другого peer переписан: %+v", got)
	}
	if relinked, err := o.RelinkScheduled(77, [][2]int64{{1000, 3000}}); err != nil || len(relinked) != 0 {
		t.Fatalf("повторное связывание: %v %v", relinked, err)
	}
}

// Отложенное в Telegram не выбрасывается уборкой, пока не опубликовано: иначе
// настоящий id некуда вписать. Опубликованное давно — обычный решённый.
func TestCreateKeepsScheduledUntilPublished(t *testing.T) {
	o := New(t.TempDir())
	queued := func(at time.Time) *Draft {
		d, err := o.Create(CreateOpts{Chat: "c", Text: "пост", TTLMin: 60, ScheduleAt: &at})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := o.Approve(d.ID, "t"); err != nil {
			t.Fatal(err)
		}
		if d, err = o.MarkSent(d.ID, 7, "2026-12-16T10:00:00+00:00", SentMeta{PeerID: 1, Scheduled: true}); err != nil {
			t.Fatal(err)
		}
		return d
	}
	zone := time.FixedZone("", 3*3600)
	future := time.Now().Add(30 * 24 * time.Hour).Truncate(time.Second).In(zone)
	old := queued(time.Now().Add(-48 * time.Hour).In(zone))
	wait := queued(future)
	for range keep + 5 {
		d, err := o.Create(CreateOpts{Chat: "c", Text: "x", TTLMin: 60})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := o.Cancel(d.ID, "t"); err != nil {
			t.Fatal(err)
		}
	}
	got, err := o.Get(wait.ID)
	if err != nil {
		t.Fatalf("ждущий публикации выброшен: %v", err)
	}
	if got.ScheduleAt == nil || !got.ScheduleAt.Equal(future) || got.SendAt != nil {
		t.Fatalf("schedule_at не сохранился: %v, send_at %v", got.ScheduleAt, got.SendAt)
	}
	if _, err := o.Get(old.ID); err == nil {
		t.Fatal("давно опубликованный хранится вечно")
	}
	rel, err := o.RelinkScheduled(1, [][2]int64{{7, 900}})
	if err != nil || len(rel) != 1 || rel[0].Real != 900 {
		t.Fatalf("настоящий id не вписан: %+v, %v", rel, err)
	}
}

// Настоящий id вписан (RelinkScheduled) — черновик ещё сутки после публикации
// виден в tg_list_drafts, даже за пределами keep; потом — обычный решённый.
func TestCreateKeepsRelinkedForDay(t *testing.T) {
	o := New(t.TempDir())
	published := func(queue int64, ago time.Duration) *Draft {
		at := time.Now().Add(-ago)
		d, err := o.Create(CreateOpts{Chat: "c", Text: "пост", TTLMin: 60, ScheduleAt: &at})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := o.Approve(d.ID, "t"); err != nil {
			t.Fatal(err)
		}
		if _, err := o.MarkSent(d.ID, queue, "2026-12-16T10:00:00+00:00", SentMeta{PeerID: 1, Scheduled: true}); err != nil {
			t.Fatal(err)
		}
		if rel, err := o.RelinkScheduled(1, [][2]int64{{queue, queue + 900}}); err != nil || len(rel) != 1 {
			t.Fatalf("перепривязка: %+v, %v", rel, err)
		}
		return d
	}
	fresh, old := published(7, 23*time.Hour), published(8, 25*time.Hour)
	for range keep + 5 {
		d, err := o.Create(CreateOpts{Chat: "c", Text: "x", TTLMin: 60})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := o.Cancel(d.ID, "t"); err != nil {
			t.Fatal(err)
		}
	}
	got, err := o.Get(fresh.ID)
	if err != nil {
		t.Fatalf("опубликованный меньше суток назад выброшен: %v", err)
	}
	if got.Scheduled || got.MessageID == nil || *got.MessageID != 907 {
		t.Fatalf("настоящий id: %+v", got)
	}
	if _, err := o.Get(old.ID); err == nil {
		t.Fatal("опубликованный больше суток назад хранится вечно")
	}
}
