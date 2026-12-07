package outbox

import (
	"encoding/json"
	"strings"
	"testing"
)

// Черновик выхода из чатов переживает базу целиком (снимки и итоги), а
// обычный черновик поля leave не получает.
func TestLeaveDraftRoundTrip(t *testing.T) {
	o := New(t.TempDir())
	spec := &LeaveSpec{Chats: []LeaveChat{
		{ID: -1001234567890, Kind: "channel", Hash: 77, Title: "Новости", Username: "news"},
		{ID: -4567, Kind: "group", Title: "Дача"},
	}}
	d, err := o.Create(CreateOpts{TTLMin: 60, Leave: spec})
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != Pending || d.SendAt != nil || d.Chat != "" {
		t.Fatalf("черновик выхода: status=%s send_at=%v chat=%q", d.Status, d.SendAt, d.Chat)
	}
	if _, err := o.Update(d.ID, func(x *Draft) error {
		x.Leave.Chats[0].Left = true
		x.Leave.Chats[1].Error = "CHAT_ADMIN_REQUIRED"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got, err := o.Get(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Leave == nil || len(got.Leave.Chats) != 2 {
		t.Fatalf("снимки потеряны: %+v", got.Leave)
	}
	c := got.Leave.Chats[0]
	if c.ID != -1001234567890 || c.Hash != 77 || c.Kind != "channel" || c.Title != "Новости" || c.Username != "news" || !c.Left {
		t.Fatalf("снимок канала: %+v", c)
	}
	if g := got.Leave.Chats[1]; g.Left || g.Error != "CHAT_ADMIN_REQUIRED" || g.Hash != 0 {
		t.Fatalf("снимок группы: %+v", g)
	}

	// JSON туда и обратно — без потерь
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var back Draft
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Leave == nil || back.Leave.Chats[0] != got.Leave.Chats[0] || back.Leave.Chats[1] != got.Leave.Chats[1] {
		t.Fatalf("после JSON: %+v", back.Leave)
	}
	// поле leave знакомое — в extra не задваивается
	again, _ := json.Marshal(&back)
	if strings.Count(string(again), `"leave"`) != 1 {
		t.Fatalf("leave задвоилось: %s", again)
	}

	// обычный черновик — без лишнего поля; старый JSON без leave читается
	plain, err := o.Create(CreateOpts{Chat: "c", Text: "hi", TTLMin: 60})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(plain)
	if strings.Contains(string(raw), `"leave"`) {
		t.Fatalf("у обычного черновика поле leave: %s", raw)
	}
	var old Draft
	if err := json.Unmarshal([]byte(`{"id":"x","chat":"c","text":"t","status":"pending"}`), &old); err != nil || old.Leave != nil {
		t.Fatalf("старый черновик: %v %+v", err, old.Leave)
	}
}
