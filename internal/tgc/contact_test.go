package tgc

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/gotd/td/tg"

	"tgagent/internal/omap"
)

func TestSerializeContact(t *testing.T) {
	c := &Conn{Peers: &PeerCache{data: newPeerData()}}
	b := &Batch{
		Users: map[int64]*tg.User{
			777: {ID: 777, FirstName: "Иван", LastName: "Петров", Username: "ivan_p"},
		},
	}
	msg := &tg.Message{
		ID:     3634546,
		PeerID: &tg.PeerUser{UserID: 10},
		Media: &tg.MessageMediaContact{
			UserID:      777,
			FirstName:   "Иван",
			LastName:    "Петров",
			PhoneNumber: "+79991234567",
			Vcard:       "BEGIN:VCARD\nFN:Иван Петров\nEND:VCARD",
		},
	}
	out := c.SerializeWithSpoilers(msg, b, nil)
	rawBytes, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	raw := string(rawBytes)
	for _, want := range []string{
		`"media":"contact"`,
		`"user_id":777`,
		`"name":"Иван Петров"`,
		`"first_name":"Иван"`,
		`"last_name":"Петров"`,
		`"username":"@ivan_p"`,
		`"phone_number":"+79991234567"`,
		`"vcard":"BEGIN:VCARD`,
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("contact missing %s in %s", want, raw)
		}
	}

	// Контакт без user_id и с длинным vcard — не падает и обрезает vcard.
	longMsg := &tg.Message{
		ID:     3634547,
		PeerID: &tg.PeerUser{UserID: 10},
		Media: &tg.MessageMediaContact{
			FirstName:   "Анна",
			PhoneNumber: "+79990001122",
			Vcard:       strings.Repeat("x", maxVcardRunes+100),
		},
	}
	out2 := c.SerializeWithSpoilers(longMsg, &Batch{}, nil)
	c2, ok := out2.Get("contact")
	if !ok {
		t.Fatalf("нет поля contact: %v", out2)
	}
	vc, _ := c2.(*omap.Map).Get("vcard")
	if rs := []rune(vc.(string)); len(rs) != maxVcardRunes+1 || rs[len(rs)-1] != '…' {
		t.Fatalf("ожидали обрезку vcard до %d+1 рун, получили %d", maxVcardRunes, len(rs))
	}

	// nil Batch не падает.
	nilBatch := contactInfo(&tg.MessageMediaContact{UserID: 777, FirstName: "Иван"}, nil)
	if uid, _ := nilBatch.Get("user_id"); uid != int64(777) {
		t.Fatalf("contactInfo с nil Batch: %v", nilBatch)
	}
}
