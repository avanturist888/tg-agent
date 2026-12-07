package outbox

import (
	"encoding/json"
	"testing"
	"time"

	"tgagent/internal/store"
)

func TestExtraFieldsKeptAndScheduled(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	// черновик с полем, которого эта сборка не знает (записала другая версия)
	if _, err := db.Q().Exec(`INSERT INTO drafts(id, status, expires, body) VALUES('a', 'pending', ?, ?)`,
		unixOf("2099-01-01T00:00:00Z"), `{"future_field": {"x": 1}, "id": "a", "chat": "c", "text": "t", "reply_to": null,
	  "created_at": "2026-01-01T00:00:00+00:00", "expires_at": "2099-01-01T00:00:00+00:00", "status": "pending",
	  "files": [], "history": []}`); err != nil {
		t.Fatal(err)
	}
	o := New(dir)
	if _, err := o.Approve("a", "x"); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := db.Q().QueryRow("SELECT body FROM drafts WHERE id = 'a'").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	json.Unmarshal([]byte(raw), &v)
	if v["future_field"] == nil || v["status"] != "approved" {
		t.Fatalf("потеряно поле или статус: %s", raw)
	}
	at := time.Now().Add(-time.Second)
	d, err := o.Create(CreateOpts{Chat: "c", Text: "hi", TTLMin: 60, SendAt: &at})
	if err != nil || d.Status != Scheduled {
		t.Fatal(err, d.Status)
	}
	due, err := o.ClaimDue(time.Now())
	if err != nil || len(due) != 1 || due[0].ID != d.ID || due[0].ApprovedBy() != "auto_send" {
		t.Fatal("ClaimDue", err, len(due))
	}
	due, _ = o.ClaimDue(time.Now())
	if len(due) != 0 {
		t.Fatal("повторный захват")
	}
}

// «Отправить сейчас» у автоотправки: одобрение до срока, таймер его не трогает.
func TestApproveScheduledBeforeDue(t *testing.T) {
	o := New(t.TempDir())
	at := time.Now().Add(-time.Second)
	d, err := o.Create(CreateOpts{Chat: "c", Text: "hi", TTLMin: 60, SendAt: &at})
	if err != nil {
		t.Fatal(err)
	}
	got, err := o.Approve(d.ID, "telegram_button:1")
	if err != nil || got.Status != Approved || got.ApprovedBy() != "telegram_button:1" {
		t.Fatalf("%v %+v", err, got)
	}
	if due, _ := o.ClaimDue(time.Now()); len(due) != 0 {
		t.Fatal("таймер подхватил уже одобренный черновик")
	}
	if _, err := o.Approve(d.ID, "x"); err == nil {
		t.Fatal("повторное одобрение прошло")
	}
}

func TestDeleteDraftJSONRoundTrip(t *testing.T) {
	o := New(t.TempDir())
	d, err := o.Create(CreateOpts{Chat: "c", TTLMin: 60, DeleteOf: 4321, DeleteOld: "старый текст", DeletePeer: -1000000000077})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["delete_of"] != float64(4321) || m["delete_old"] != "старый текст" || m["delete_peer"] != float64(-1000000000077) {
		t.Fatalf("json fields missing: %s", string(raw))
	}
	got, err := o.Get(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.DeleteOf != 4321 || got.DeleteOld != "старый текст" || got.DeletePeer != -1000000000077 {
		t.Fatalf("round-trip failed: %+v", got)
	}

	// MarkSent с SentMeta (PeerID, Scheduled) и SetRepairedMessageID сохраняются в JSON и SQLite.
	sentD, err := o.Create(CreateOpts{Chat: "saved", Text: "привет", TTLMin: 60})
	if err != nil {
		t.Fatal(err)
	}
	sentD, err = o.MarkSent(sentD.ID, 94, time.Now().UTC().Format(time.RFC3339), SentMeta{PeerID: 12345, Scheduled: true})
	if err != nil {
		t.Fatal(err)
	}
	if sentD.PeerID != 12345 || !sentD.Scheduled {
		t.Fatalf("MarkSent meta lost: %+v", sentD)
	}
	gotSent, err := o.Get(sentD.ID)
	if err != nil || gotSent.PeerID != 12345 || !gotSent.Scheduled || gotSent.Repaired {
		t.Fatalf("Get after MarkSent meta: %+v err=%v", gotSent, err)
	}

	repD, err := o.Create(CreateOpts{Chat: "c", Text: "без id", TTLMin: 60})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.MarkSent(repD.ID, 0, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if _, err := o.SetRepairedMessageID(repD.ID, 555, true); err != nil {
		t.Fatal(err)
	}
	gotRep, err := o.Get(repD.ID)
	if err != nil || gotRep.MessageID == nil || *gotRep.MessageID != 555 || !gotRep.Repaired {
		t.Fatalf("Get after SetRepairedMessageID: %+v err=%v", gotRep, err)
	}

	// Обычный черновик не содержит delete_of / delete_old / delete_peer / peer_id / scheduled / repaired в JSON.
	plain, err := o.Create(CreateOpts{Chat: "c", Text: "привет", TTLMin: 60})
	if err != nil {
		t.Fatal(err)
	}
	plainRaw, err := json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	var pm map[string]any
	if err := json.Unmarshal(plainRaw, &pm); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"edit_peer", "delete_of", "delete_old", "delete_peer", "peer_id", "scheduled", "main_scheduled", "file_scheduled", "file_message_ids", "repaired"} {
		if _, ok := pm[k]; ok {
			t.Fatalf("unexpected %s in plain draft: %s", k, string(plainRaw))
		}
	}
}

func TestFileMessageIDsAndSplitRelinkScheduled(t *testing.T) {
	o := New(t.TempDir())
	d, err := o.Create(CreateOpts{Chat: "saved", Text: "отчёт", TTLMin: 60})
	if err != nil {
		t.Fatal(err)
	}
	sent, err := o.MarkSent(d.ID, 100, time.Now().UTC().Format(time.RFC3339), SentMeta{
		PeerID:         1,
		Scheduled:      true,
		FileMessageIDs: []int64{101, 101, 0, -5, 102},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sent.FileMessageIDs) != 2 || sent.FileMessageIDs[0] != 101 || sent.FileMessageIDs[1] != 102 {
		t.Fatalf("unexpected FileMessageIDs: %+v", sent.FileMessageIDs)
	}
	if !sent.HasMessageID(100) || !sent.HasMessageID(101) || !sent.HasMessageID(102) || sent.HasMessageID(103) || sent.HasMessageID(0) {
		t.Fatalf("HasMessageID mismatch: %+v", sent)
	}

	// Частичная перепривязка: сначала ушёл текст (100 → 5000), файлы (101, 102) ещё в очереди.
	rel1, err := o.RelinkScheduled(1, [][2]int64{{100, 5000}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rel1) != 1 || rel1[0].Queue != 100 || rel1[0].Real != 5000 || !rel1[0].StillScheduled {
		t.Fatalf("rel1: %+v", rel1)
	}
	got1, err := o.Get(d.ID)
	if err != nil || !got1.Scheduled || !got1.HasScheduledPending() || *got1.MessageID != 5000 || got1.MainScheduled || len(got1.FileScheduled) != 2 {
		t.Fatalf("after rel1: got=%+v err=%v", got1, err)
	}

	// Вторая волна: ушли оба файла (101 → 5001, 102 → 5002).
	rel2, err := o.RelinkScheduled(1, [][2]int64{{101, 5001}, {102, 5002}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rel2) != 1 || rel2[0].StillScheduled || len(rel2[0].FilePairs) != 2 {
		t.Fatalf("rel2: %+v", rel2)
	}
	got2, err := o.Get(d.ID)
	if err != nil || got2.Scheduled || got2.HasScheduledPending() || *got2.MessageID != 5000 ||
		len(got2.FileMessageIDs) != 2 || got2.FileMessageIDs[0] != 5001 || got2.FileMessageIDs[1] != 5002 ||
		len(got2.FileScheduled) != 0 {
		t.Fatalf("after rel2: got=%+v err=%v", got2, err)
	}
	if !got2.HasMessageID(5000) || !got2.HasMessageID(5001) || !got2.HasMessageID(5002) || got2.HasMessageID(101) {
		t.Fatalf("HasMessageID after rel2: %+v", got2)
	}
}

func TestRelinkScheduledOverlappingIDsTwoWaves(t *testing.T) {
	o := New(t.TempDir())

	// Сценарий 1: текст (queue 10) + файл (queue 11). Волна 1: 10→11, волна 2: 11→80.
	// Во второй волне уже доставленный основной ID 11 не должен перезаписаться на 80.
	d1, err := o.Create(CreateOpts{Chat: "saved", Text: "текст", TTLMin: 60})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.MarkSent(d1.ID, 10, time.Now().UTC().Format(time.RFC3339), SentMeta{
		PeerID: 1, Scheduled: true, FileMessageIDs: []int64{11},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := o.RelinkScheduled(1, [][2]int64{{10, 11}}); err != nil {
		t.Fatal(err)
	}
	if _, err := o.RelinkScheduled(1, [][2]int64{{11, 80}}); err != nil {
		t.Fatal(err)
	}
	got1, err := o.Get(d1.ID)
	if err != nil || got1.HasScheduledPending() || *got1.MessageID != 11 ||
		len(got1.FileMessageIDs) != 1 || got1.FileMessageIDs[0] != 80 {
		t.Fatalf("text+file overlap: got=%+v err=%v", got1, err)
	}

	// Сценарий 2: только 2 файла (MessageID=20, FileMessageIDs=[20, 21]). Волна 1: 20→21, волна 2: 21→90.
	d2, err := o.Create(CreateOpts{Chat: "saved", TTLMin: 60})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.MarkSent(d2.ID, 20, time.Now().UTC().Format(time.RFC3339), SentMeta{
		PeerID: 1, Scheduled: true, FileMessageIDs: []int64{20, 21},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := o.RelinkScheduled(1, [][2]int64{{20, 21}}); err != nil {
		t.Fatal(err)
	}
	if _, err := o.RelinkScheduled(1, [][2]int64{{21, 90}}); err != nil {
		t.Fatal(err)
	}
	got2, err := o.Get(d2.ID)
	if err != nil || got2.HasScheduledPending() || *got2.MessageID != 21 ||
		len(got2.FileMessageIDs) != 2 || got2.FileMessageIDs[0] != 21 || got2.FileMessageIDs[1] != 90 {
		t.Fatalf("files-only overlap: got=%+v err=%v", got2, err)
	}
}

func TestRelinkScheduledAfterRollbackNewOldNew(t *testing.T) {
	o := New(t.TempDir())
	d, err := o.Create(CreateOpts{Chat: "saved", Text: "с файлом", TTLMin: 60})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.MarkSent(d.ID, 94, time.Now().UTC().Format(time.RFC3339), SentMeta{
		PeerID: 1, Scheduled: true, FileMessageIDs: []int64{95},
	}); err != nil {
		t.Fatal(err)
	}
	// Имитация отката на старую сборку: старая сборка перепривязала MessageID (94 → 3614944)
	// и сбросила Scheduled=false, но сохранила незнакомые поля file_message_ids/main_scheduled/file_scheduled.
	if _, err := o.Update(d.ID, func(d *Draft) error {
		realMain := int64(3614944)
		d.MessageID = &realMain
		d.Scheduled = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	gotMid, err := o.Get(d.ID)
	if err != nil || !gotMid.HasScheduledPending() {
		t.Fatalf("после отката HasScheduledPending должен оставаться true: got=%+v err=%v", gotMid, err)
	}
	// Новая сборка перепривязывает оставшийся файл (95 → 3614945), не трогая уже доставленный 3614944.
	rel, err := o.RelinkScheduled(1, [][2]int64{{95, 3614945}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rel) != 1 || rel[0].StillScheduled || len(rel[0].FilePairs) != 1 || rel[0].FilePairs[0] != [2]int64{95, 3614945} {
		t.Fatalf("relink after rollback: %+v", rel)
	}
	gotEnd, err := o.Get(d.ID)
	if err != nil || gotEnd.HasScheduledPending() || *gotEnd.MessageID != 3614944 ||
		len(gotEnd.FileMessageIDs) != 1 || gotEnd.FileMessageIDs[0] != 3614945 {
		t.Fatalf("after rollback relink: got=%+v err=%v", gotEnd, err)
	}
}

func TestRelinkScheduledFileBeforeText(t *testing.T) {
	o := New(t.TempDir())
	d, err := o.Create(CreateOpts{Chat: "saved", Text: "текст", TTLMin: 60})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.MarkSent(d.ID, 10, time.Now().UTC().Format(time.RFC3339), SentMeta{
		PeerID: 1, Scheduled: true, FileMessageIDs: []int64{11},
	}); err != nil {
		t.Fatal(err)
	}
	// Волна 1: сначала доставлен файл (11 → 80), текст (10) ещё в очереди.
	rel1, err := o.RelinkScheduled(1, [][2]int64{{11, 80}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rel1) != 1 || !rel1[0].StillScheduled {
		t.Fatalf("rel1: %+v", rel1)
	}
	// Волна 2: доставлен текст (10 → 70) → оба слота закрыты, файл 80 не считается ожидающим.
	rel2, err := o.RelinkScheduled(1, [][2]int64{{10, 70}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rel2) != 1 || rel2[0].StillScheduled {
		t.Fatalf("rel2: %+v", rel2)
	}
	got, err := o.Get(d.ID)
	if err != nil || got.HasScheduledPending() || *got.MessageID != 70 ||
		len(got.FileMessageIDs) != 1 || got.FileMessageIDs[0] != 80 {
		t.Fatalf("file-before-text: got=%+v err=%v", got, err)
	}
}

func TestRelinkScheduledLegacy8fb39b8Format(t *testing.T) {
	// Сериализованная запись формата 8fb39b8 после частичной доставки текста (70) и ожидающего файла (11).
	raw := `{"id":"1206-2000-abcdef","chat":"saved","text":"отчёт","created_at":"2026-12-06T20:00:00Z","expires_at":"2026-12-06T21:00:00Z","status":"sent","origin":"agent","sent_at":"2026-12-06T20:00:05Z","message_id":70,"file_message_ids":[11],"fmt":"markdown","files":[],"note":"","history":[],"peer_id":1,"scheduled":true,"scheduled_queue_ids":[11]}`
	var d Draft
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		t.Fatalf("unmarshal 8fb39b8: %v", err)
	}
	if d.MainScheduled || len(d.FileScheduled) != 1 || !d.FileScheduled[0] || !d.HasScheduledPending() {
		t.Fatalf("unexpected decoded slots: MainScheduled=%v FileScheduled=%v", d.MainScheduled, d.FileScheduled)
	}
	o := New(t.TempDir())
	created, err := o.Create(CreateOpts{Chat: "saved", Text: "отчёт", TTLMin: 60})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Update(created.ID, func(dst *Draft) error {
		d.ID = dst.ID
		*dst = d
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rel, err := o.RelinkScheduled(1, [][2]int64{{11, 80}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rel) != 1 || rel[0].StillScheduled {
		t.Fatalf("relink 8fb39b8: %+v", rel)
	}
	got, err := o.Get(created.ID)
	if err != nil || got.HasScheduledPending() || *got.MessageID != 70 ||
		len(got.FileMessageIDs) != 1 || got.FileMessageIDs[0] != 80 {
		t.Fatalf("after relink 8fb39b8: got=%+v err=%v", got, err)
	}
}
