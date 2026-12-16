package wac

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func TestIsPerson(t *testing.T) {
	for jid, want := range map[string]bool{
		"79990000000@s.whatsapp.net": true,
		"123456@lid":                 true,
		"0@s.whatsapp.net":           false, // сам WhatsApp
		"867051314767696@bot":        false, // Meta AI
		"13135550002@s.whatsapp.net": false, // она же под номером
		"120363000000000000@g.us":    false,
		"status@broadcast":           false,
		"120363000000000@newsletter": false,
		"":                           false,
	} {
		if got := IsPerson(jid); got != want {
			t.Errorf("%q: %v", jid, got)
		}
	}
}

func TestOutgoingAndChatIDs(t *testing.T) {
	ctx := context.Background()
	st, err := OpenStore(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a, _ := st.ChatID(ctx, "7@s.whatsapp.net", "user")
	b, _ := st.ChatID(ctx, "9@lid", "user")
	put := func(chat int64, id string, fromMe bool) {
		t.Helper()
		if _, _, err := st.Put(ctx, &Message{Chat: chat, WAID: id, FromMe: fromMe, Time: time.Now(), Text: id}); err != nil {
			t.Fatal(err)
		}
	}
	put(a, "A1", false)
	put(b, "B1", true)
	st.Delete(ctx, b, "B1", time.Now()) // удалил своё — но писал
	for chat, want := range map[int64]bool{a: false, b: true} {
		if got, err := st.Outgoing(ctx, chat); err != nil || (len(got) > 0) != want {
			t.Fatalf("чат %d: %v, %v", chat, got, err)
		}
	}
	for chat, want := range map[int64]bool{a: true, b: false} {
		if got, err := st.HasMessages(ctx, chat); err != nil || got != want {
			t.Fatalf("чат %d: не удалённые %v, %v", chat, got, err)
		}
	}
	if id, got, err := st.ChatIDs(ctx, a); err != nil || id != a || len(got) != 0 {
		t.Fatalf("до слияния: %d, %v, %v", id, got, err)
	}
	if _, err := st.ChatID(ctx, "7@s.whatsapp.net", "user", "9@lid"); err != nil {
		t.Fatal(err)
	}
	for _, chat := range []int64{a, b} { // и по номеру слитого
		if id, got, err := st.ChatIDs(ctx, chat); err != nil || id != a || !slices.Equal(got, []int64{b}) {
			t.Fatalf("после слияния чат %d: %d, %v, %v", chat, id, got, err)
		}
		if got, err := st.Outgoing(ctx, chat); err != nil || len(got) != 1 {
			t.Fatalf("после слияния чат %d: %v, %v", chat, got, err)
		}
	}
}

func TestArchivePatch(t *testing.T) {
	jid := types.NewJID("7", types.DefaultUserServer)
	at := time.Unix(1_790_000_000, 0)
	p := archivePatch(jid, true, []Message{{WAID: "M1", Time: at}})
	act := p.Mutations[0].Value.GetArchiveChatAction()
	if !slices.Equal(p.Mutations[0].Index, []string{"archive", "7@s.whatsapp.net"}) || !act.GetArchived() {
		t.Fatalf("%+v", p.Mutations[0])
	}
	r := act.GetMessageRange()
	if r.GetLastMessageTimestamp() != at.Unix() || len(r.GetMessages()) != 1 ||
		r.GetMessages()[0].GetKey().GetID() != "M1" || r.GetMessages()[0].GetKey().GetFromMe() {
		t.Fatalf("последнее сообщение: %+v", r)
	}
	if r := archivePatch(jid, true, nil).Mutations[0].Value.GetArchiveChatAction().GetMessageRange(); len(r.GetMessages()) != 0 {
		t.Fatalf("пустой чат: %+v", r)
	}
}

func TestInContactsOffline(t *testing.T) {
	if _, err := (&Client{}).InContacts(context.Background(), Chat{JID: "7@s.whatsapp.net"}); err == nil {
		t.Fatal("без связи решать о контакте нельзя")
	}
}

// Пропущенное без связи приходит после подключения: до этого хранилищу
// верить рано.
func TestCaughtUp(t *testing.T) {
	ctx := context.Background()
	c := &Client{}
	want := func(step string, want bool) {
		t.Helper()
		if got := c.CaughtUp(); got != want {
			t.Fatalf("%s: %v", step, got)
		}
	}
	want("клиента нет", false)
	c.wa = &whatsmeow.Client{}
	c.handle(ctx, &events.Connected{})
	want("только подключились", false)
	c.handle(ctx, &events.OfflineSyncCompleted{})
	want("пропущенное пришло", true)
	c.handle(ctx, &events.Disconnected{})
	want("связь пропала", false)
	c.handle(ctx, &events.Connected{})
	want("подключились снова", false)
	c.since = time.Now().Add(-3 * time.Minute)
	want("сервер промолчал, но связь давно", true)
}

// Цитата одним текстом не несёт вложения чужого сообщения.
func TestQuoteTextOnly(t *testing.T) {
	raw, err := proto.Marshal(&waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("смотри"),
		URL: proto.String("https://mmg.whatsapp.net/x"), MediaKey: []byte{1}, JPEGThumbnail: []byte{2}}})
	if err != nil {
		t.Fatal(err)
	}
	m := &Message{WAID: "A1", Sender: "7@s.whatsapp.net", Kind: "photo", Text: "смотри", Raw: raw}
	c := &Client{}
	if c.quote(m).GetQuotedMessage().ImageMessage == nil {
		t.Fatal("обычная цитата потеряла вложение")
	}
	ci := c.quote(m.TextOnly())
	want := &waE2E.Message{Conversation: proto.String("смотри")}
	if ci.GetStanzaID() != "A1" || ci.GetParticipant() != m.Sender || !proto.Equal(ci.GetQuotedMessage(), want) {
		t.Fatalf("цитата: %v", ci)
	}
	if len(m.Raw) == 0 {
		t.Fatal("исходное сообщение изменено")
	}
	if c.quote((*Message)(nil).TextOnly()) != nil {
		t.Fatal("цитата без сообщения")
	}
}
