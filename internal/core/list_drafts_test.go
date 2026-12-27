package core

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"tgagent/internal/config"
	"tgagent/internal/omap"
	"tgagent/internal/outbox"
)

func TestListDraftsLimitPreservesActiveAndScheduledSent(t *testing.T) {
	watchEnv(t)
	s := &config.Settings{
		SendPolicy: "confirm",
		Chats: map[string]config.ChatRule{
			"c": {Alias: "c", Peer: int64(100), Read: true, Send: true},
		},
		ChatOrder: []string{"c"},
	}
	box := outbox.New(s.DataDir())

	// Активные черновики, созданные раньше завершённых, не должны выпадать при обрезке.
	p1, err := box.Create(outbox.CreateOpts{Chat: "c", Text: "pending-1", TTLMin: 60})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := box.Create(outbox.CreateOpts{Chat: "c", Text: "pending-2", TTLMin: 60})
	if err != nil {
		t.Fatal(err)
	}
	sendAt := time.Now().Add(time.Hour)
	autoSched, err := box.Create(outbox.CreateOpts{Chat: "c", Text: "auto-sched", TTLMin: 60, SendAt: &sendAt})
	if err != nil {
		t.Fatal(err)
	}

	// Нативное отложенное (status=sent, но schedule_at в будущем / Scheduled=true)
	// также не должно прятаться под лимит, даже если за ним 25 обычных sent.
	futurePub := time.Now().Add(48 * time.Hour)
	nativeSched, err := box.Create(outbox.CreateOpts{Chat: "c", Text: "native-sched", TTLMin: 60, ScheduleAt: &futurePub})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := box.Approve(nativeSched.ID, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := box.MarkSent(nativeSched.ID, 9001, "", outbox.SentMeta{Scheduled: true}); err != nil {
		t.Fatal(err)
	}

	// 25 обычных завершённых (sent + cancelled).
	var termIDs []string
	for i := range 25 {
		d, err := box.Create(outbox.CreateOpts{Chat: "c", Text: fmt.Sprintf("msg-%02d", i), TTLMin: 60})
		if err != nil {
			t.Fatal(err)
		}
		if i%5 == 0 {
			if _, err := box.Cancel(d.ID, "test"); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := box.Approve(d.ID, "test"); err != nil {
				t.Fatal(err)
			}
			if _, err := box.MarkSent(d.ID, int64(i+1), ""); err != nil {
				t.Fatal(err)
			}
		}
		termIDs = append(termIDs, d.ID)
	}

	// По умолчанию: 3 активных + 1 отложенное sent + последние 20 завершённых = 24, omitted = 5.
	out, err := ListDrafts(s, "")
	if err != nil {
		t.Fatalf("ListDrafts: %v", err)
	}
	rowsVal, _ := out.Get("drafts")
	rows := rowsVal.([]*omap.Map)
	if len(rows) != 24 {
		t.Fatalf("want 24 rows (3 active + 1 native scheduled + 20 terminal), got %d", len(rows))
	}
	if omitted, ok := out.Get("omitted"); !ok || omitted != 5 {
		t.Fatalf("want omitted=5, got %v (ok=%v)", omitted, ok)
	}
	wantFirst := []string{p1.ID, p2.ID, autoSched.ID, nativeSched.ID, termIDs[5]}
	for i, wantID := range wantFirst {
		gotID, _ := rows[i].Get("id")
		if gotID != wantID {
			t.Fatalf("row[%d].id = %v, want %s", i, gotID, wantID)
		}
	}
	lastID, _ := rows[len(rows)-1].Get("id")
	if lastID != termIDs[24] {
		t.Fatalf("last row id = %v, want %s", lastID, termIDs[24])
	}

	// Фильтр по активному статусу не обрезается и не ставит omitted.
	pendOut, err := ListDraftsLimit(s, outbox.Pending, 1)
	if err != nil {
		t.Fatalf("ListDraftsLimit(pending): %v", err)
	}
	pendRowsVal, _ := pendOut.Get("drafts")
	if len(pendRowsVal.([]*omap.Map)) != 2 {
		t.Fatalf("pending drafts = %d, want 2", len(pendRowsVal.([]*omap.Map)))
	}
	if _, hasOmitted := pendOut.Get("omitted"); hasOmitted {
		t.Fatal("pending list should not set omitted")
	}

	// Явный limit=3 для sent: 1 отложенное (не обрезается) + 3 последних обычных sent = 4, omitted = 17.
	sentOut, err := ListDraftsLimit(s, outbox.Sent, 3)
	if err != nil {
		t.Fatalf("ListDraftsLimit(sent, 3): %v", err)
	}
	sentRowsVal, _ := sentOut.Get("drafts")
	sentRows := sentRowsVal.([]*omap.Map)
	if len(sentRows) != 4 {
		t.Fatalf("sent rows = %d, want 4 (1 scheduled + 3 recent)", len(sentRows))
	}
	if gotID, _ := sentRows[0].Get("id"); gotID != nativeSched.ID {
		t.Fatalf("sentRows[0].id = %v, want %s", gotID, nativeSched.ID)
	}
	if omitted, ok := sentOut.Get("omitted"); !ok || omitted != 17 {
		t.Fatalf("sent omitted = %v (ok=%v), want 17", omitted, ok)
	}

	// Отрицательный limit отклоняется.
	var bad *Bad
	if _, err := ListDraftsLimit(s, "", -1); !errors.As(err, &bad) {
		t.Fatalf("limit=-1: got %v, want *Bad", err)
	}
}

func TestListDraftsLimitFiltersVisibilityBeforeCapping(t *testing.T) {
	watchEnv(t)
	s := &config.Settings{
		SendPolicy: "confirm",
		HiddenChats: map[string]config.ChatRule{
			"secret": {Alias: "secret", Peer: int64(200), Read: true, Send: true},
		},
		Chats: map[string]config.ChatRule{
			"pub": {Alias: "pub", Peer: int64(100), Read: true, Send: true},
		},
		ChatOrder: []string{"pub"},
	}
	box := outbox.New(s.DataDir())

	// 2 старых видимых черновика в pub.
	var pubIDs []string
	for i := range 2 {
		d, err := box.Create(outbox.CreateOpts{Chat: "pub", Text: fmt.Sprintf("pub-%d", i), TTLMin: 60})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := box.Cancel(d.ID, "test"); err != nil {
			t.Fatal(err)
		}
		pubIDs = append(pubIDs, d.ID)
	}
	// 5 более новых черновиков в скрытом чате secret — не должны вытеснять pub.
	for i := range 5 {
		d, err := box.Create(outbox.CreateOpts{Chat: "secret", Text: fmt.Sprintf("sec-%d", i), TTLMin: 60})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := box.Cancel(d.ID, "test"); err != nil {
			t.Fatal(err)
		}
	}

	out, err := ListDraftsLimit(s, "", 2)
	if err != nil {
		t.Fatalf("ListDraftsLimit: %v", err)
	}
	rowsVal, _ := out.Get("drafts")
	rows := rowsVal.([]*omap.Map)
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2 pub drafts", len(rows))
	}
	for i, wantID := range pubIDs {
		gotID, _ := rows[i].Get("id")
		if gotID != wantID {
			t.Fatalf("row[%d].id = %v, want %s", i, gotID, wantID)
		}
	}
	if _, hasOmitted := out.Get("omitted"); hasOmitted {
		t.Fatal("hidden drafts must not count toward omitted")
	}
}
