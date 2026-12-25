package tgc

import (
	"context"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

func TestSendAndEditMessageNoRich(t *testing.T) {
	var sentReq *tg.MessagesSendMessageRequest
	var editReq *tg.MessagesEditMessageRequest
	c := &Conn{Peers: &PeerCache{data: newPeerData()}}
	c.API = tg.NewClient(historySinceInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
		switch req := in.(type) {
		case *tg.MessagesSendMessageRequest:
			sentReq = req
			out.(*tg.UpdatesBox).Updates = &tg.Updates{Updates: []tg.UpdateClass{
				&tg.UpdateMessageID{RandomID: req.RandomID, ID: 42},
			}}
			return nil
		case *tg.MessagesEditMessageRequest:
			editReq = req
			out.(*tg.UpdatesBox).Updates = &tg.Updates{}
			return nil
		default:
			t.Fatalf("unexpected RPC %T", in)
			return nil
		}
	}))

	res, err := c.SendMessage(context.Background(), Target{NoRich: true}, "Привет **Юрий**", nil, "markdown")
	if err != nil {
		t.Fatalf("SendMessage(NoRich): %v", err)
	}
	if sentReq == nil {
		t.Fatal("MessagesSendMessageRequest не вызван")
	}
	if _, hasRich := sentReq.GetRichMessage(); hasRich {
		t.Fatal("при NoRich=true не должен отправляться InputRichMessage")
	}
	if sentReq.Message != "Привет Юрий" || len(sentReq.Entities) != 1 {
		t.Fatalf("ожидали Message='Привет Юрий' + 1 entity, получили %q (%d)", sentReq.Message, len(sentReq.Entities))
	}
	if got, _ := res.Get("format"); got != "markdown" {
		t.Fatalf("format = %v, ждали markdown", got)
	}
	if _, hasFallback := res.Get("fallback_reason"); hasFallback {
		t.Fatalf("при NoRich=true не должно быть fallback_reason: %v", res)
	}

	eres, err := c.EditMessage(context.Background(), Target{NoRich: true}, 42, "Обновлено **Юрий**", "markdown")
	if err != nil {
		t.Fatalf("EditMessage(NoRich): %v", err)
	}
	if editReq == nil {
		t.Fatal("MessagesEditMessageRequest не вызван")
	}
	if _, hasRich := editReq.GetRichMessage(); hasRich {
		t.Fatal("EditMessage при NoRich=true не должен отправлять InputRichMessage")
	}
	if msg, _ := editReq.GetMessage(); msg != "Обновлено Юрий" {
		t.Fatalf("EditMessage text = %q, ждали 'Обновлено Юрий'", msg)
	}
	if got, _ := eres.Get("format"); got != "markdown" {
		t.Fatalf("EditMessage format = %v, ждали markdown", got)
	}
	if _, hasFallback := eres.Get("fallback_reason"); hasFallback {
		t.Fatalf("EditMessage при NoRich=true не должно быть fallback_reason: %v", eres)
	}
}
