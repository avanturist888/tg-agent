package tgc

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

func TestParseMarkdownCustomEmoji(t *testing.T) {
	text, entities := ParseMarkdown("Привет ![🔥](tg://emoji?id=5368324170671202286) и **мир** `![⭐](tg://emoji?id=123)`")
	wantText := "Привет 🔥 и мир ![⭐](tg://emoji?id=123)"
	if text != wantText {
		t.Fatalf("text = %q, want %q", text, wantText)
	}
	var found *tg.MessageEntityCustomEmoji
	for _, e := range entities {
		if ce, ok := e.(*tg.MessageEntityCustomEmoji); ok {
			if found != nil {
				t.Fatalf("expected only 1 custom emoji entity, got multiple: %+v", entities)
			}
			found = ce
		}
	}
	if found == nil {
		t.Fatalf("custom emoji entity not found in %+v", entities)
	}
	// "Привет " = 7 UTF-16 units; "🔥" = 2 UTF-16 units (surrogate pair)
	if found.Offset != 7 || found.Length != 2 || found.DocumentID != 5368324170671202286 {
		t.Fatalf("got %+v, want Offset=7 Length=2 DocumentID=5368324170671202286", found)
	}

	// Невалидный id остаётся обычным текстом
	badText, badEntities := ParseMarkdown("![🔥](tg://emoji?id=0) ![🔥](tg://emoji?id=abc)")
	if badText != "![🔥](tg://emoji?id=0) ![🔥](tg://emoji?id=abc)" {
		t.Fatalf("badText = %q", badText)
	}
	if len(badEntities) != 0 {
		t.Fatalf("expected no entities for invalid ids, got %+v", badEntities)
	}
}

func TestStubAndUnstubCustomEmoji(t *testing.T) {
	stubbed, n := stubCustomEmoji("Смотри ![🔥](tg://emoji?id=5368324170671202286)!")
	if n != 1 {
		t.Fatalf("n = %d, want 1", n)
	}
	wantStubbed := "Смотри [🔥](" + emojiStub + "5368324170671202286)!"
	if stubbed != wantStubbed {
		t.Fatalf("stubbed = %q, want %q", stubbed, wantStubbed)
	}

	blocks := []tg.PageBlockClass{
		&tg.PageBlockParagraph{
			Text: &tg.TextConcat{
				Texts: []tg.RichTextClass{
					&tg.TextPlain{Text: "Смотри "},
					&tg.TextURL{Text: &tg.TextPlain{Text: "🔥"}, URL: emojiStub + "5368324170671202286"},
					&tg.TextFixed{Text: &tg.TextPlain{Text: "[🔥](" + emojiStub + "99)"}},
				},
			},
		},
	}
	found := map[int64]bool{}
	unstub(reflect.ValueOf(blocks), found)
	concat := blocks[0].(*tg.PageBlockParagraph).Text.(*tg.TextConcat)
	ce, ok := concat.Texts[1].(*tg.TextCustomEmoji)
	if !ok {
		t.Fatalf("Texts[1] = %T, want *tg.TextCustomEmoji", concat.Texts[1])
	}
	if ce.DocumentID != 5368324170671202286 || ce.Alt != "🔥" {
		t.Fatalf("got %+v, want DocumentID=5368324170671202286 Alt=🔥", ce)
	}
	codeText := concat.Texts[2].(*tg.TextFixed).Text.(*tg.TextPlain).Text
	if codeText != "![🔥](tg://emoji?id=99)" {
		t.Fatalf("codeText = %q, want ![🔥](tg://emoji?id=99)", codeText)
	}
}

func TestSetReactionCustomEmoji(t *testing.T) {
	var sent []tg.ReactionClass
	c := &Conn{
		Peers: &PeerCache{data: newPeerData()},
		API: tg.NewClient(historySinceInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
			switch req := in.(type) {
			case *tg.MessagesSendReactionRequest:
				sent = req.Reaction
				out.(*tg.UpdatesBox).Updates = &tg.Updates{}
				return nil
			case *tg.MessagesGetMessagesRequest:
				m := &tg.Message{ID: 10, PeerID: &tg.PeerUser{UserID: 42}}
				m.SetReactions(tg.MessageReactions{
					Results: []tg.ReactionCount{
						{Reaction: &tg.ReactionCustomEmoji{DocumentID: 5368324170671202286}, Count: 1},
					},
				})
				out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{
					Messages: []tg.MessageClass{m},
				}
				return nil
			default:
				return fmt.Errorf("unexpected RPC %T", in)
			}
		})),
	}
	target := Target{Kind: "user", ID: 42, Input: &tg.InputPeerUser{UserID: 42}}
	res, err := c.SetReaction(context.Background(), target, 10, "custom:5368324170671202286")
	if err != nil {
		t.Fatalf("SetReaction failed: %v", err)
	}
	if len(sent) != 1 {
		t.Fatalf("sent = %+v, want 1 reaction", sent)
	}
	ce, ok := sent[0].(*tg.ReactionCustomEmoji)
	if !ok || ce.DocumentID != 5368324170671202286 {
		t.Fatalf("sent[0] = %#v", sent[0])
	}
	if len(res) != 1 {
		t.Fatalf("res = %+v, want 1", res)
	}
	if _, err := c.SetReaction(context.Background(), target, 10, "custom:notanumber"); err == nil {
		t.Fatal("expected error for invalid custom emoji id")
	}
}

func TestStickerPacksAndSendSticker(t *testing.T) {
	const (
		emojiDocID   int64 = 5368324170671202286
		stickerDocID int64 = 6111222333444555666
	)
	var sentMedia tg.InputMediaClass
	c := &Conn{
		Peers: &PeerCache{data: newPeerData()},
		API: tg.NewClient(historySinceInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
			switch req := in.(type) {
			case *tg.MessagesGetEmojiStickersRequest:
				out.(*tg.MessagesAllStickersBox).AllStickers = &tg.MessagesAllStickers{
					Sets: []tg.StickerSet{
						{ID: 1, ShortName: "MyEmojis", Title: "Мои эмодзи", Count: 10, Emojis: true},
						{ID: 2, ShortName: "OtherPack", Title: "Другое", Count: 5, Emojis: true},
					},
				}
				return nil
			case *tg.MessagesGetStickerSetRequest:
				sn, ok := req.Stickerset.(*tg.InputStickerSetShortName)
				if !ok {
					return fmt.Errorf("unexpected stickerset %T", req.Stickerset)
				}
				if sn.ShortName == "MyEmojis" {
					out.(*tg.MessagesStickerSetBox).StickerSet = &tg.MessagesStickerSet{
						Set: tg.StickerSet{ID: 1, ShortName: "MyEmojis", Title: "Мои эмодзи", Count: 1, Emojis: true},
						Documents: []tg.DocumentClass{
							&tg.Document{
								ID: emojiDocID, AccessHash: 11, FileReference: []byte{1}, MimeType: "image/webp",
								Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeCustomEmoji{Alt: "🔥"}},
							},
						},
					}
					return nil
				}
				out.(*tg.MessagesStickerSetBox).StickerSet = &tg.MessagesStickerSet{
					Set: tg.StickerSet{ID: 3, ShortName: "CatsPack", Title: "Котики", Count: 1, Emojis: false},
					Documents: []tg.DocumentClass{
						&tg.Document{
							ID: stickerDocID, AccessHash: 22, FileReference: []byte{2}, MimeType: "image/webp",
							Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeSticker{Alt: "😺"}},
						},
					},
				}
				return nil
			case *tg.MessagesSendMediaRequest:
				sentMedia = req.Media
				out.(*tg.UpdatesBox).Updates = &tg.Updates{
					Updates: []tg.UpdateClass{&tg.UpdateMessageID{ID: 555, RandomID: req.RandomID}},
				}
				return nil
			default:
				return fmt.Errorf("unexpected RPC %T", in)
			}
		})),
	}

	packs, err := c.ListStickerPacks(context.Background(), true, "мои", 50)
	if err != nil {
		t.Fatalf("ListStickerPacks failed: %v", err)
	}
	if v, _ := packs.Get("count"); v != 1 {
		t.Fatalf("packs count = %v, want 1", v)
	}

	packOut, err := c.GetStickerPack(context.Background(), "MyEmojis", "🔥", 50)
	if err != nil {
		t.Fatalf("GetStickerPack failed: %v", err)
	}
	if v, _ := packOut.Get("count"); v != 1 {
		t.Fatalf("pack items count = %v, want 1", v)
	}

	target := Target{Kind: "user", ID: 42, Input: &tg.InputPeerUser{UserID: 42}}
	// Попытка отправить эмодзи-пак как стикер должна отклоняться до отправки
	if _, err := c.SendSticker(context.Background(), target, "MyEmojis", emojiDocID, nil); err == nil || !BeforeSend(err) {
		t.Fatalf("expected PreSend error for emoji pack, got %v", err)
	}

	sentRes, err := c.SendSticker(context.Background(), target, "CatsPack", stickerDocID, nil)
	if err != nil {
		t.Fatalf("SendSticker failed: %v", err)
	}
	if v, _ := sentRes.Get("message_id"); v != 555 {
		t.Fatalf("message_id = %v, want 555", v)
	}
	docMedia, ok := sentMedia.(*tg.InputMediaDocument)
	if !ok {
		t.Fatalf("sentMedia = %T, want *tg.InputMediaDocument", sentMedia)
	}
	inDoc, ok := docMedia.ID.(*tg.InputDocument)
	if !ok || inDoc.ID != stickerDocID || inDoc.AccessHash != 22 {
		t.Fatalf("inDoc = %#v", docMedia.ID)
	}
}

func TestCustomEmojisExtraction(t *testing.T) {
	msg := &tg.Message{
		ID:      1,
		Message: "Hi 🔥 and 🚀",
		Entities: []tg.MessageEntityClass{
			&tg.MessageEntityCustomEmoji{Offset: 3, Length: 2, DocumentID: 5368324170671202286},
			&tg.MessageEntityCustomEmoji{Offset: 3, Length: 2, DocumentID: 5368324170671202286}, // дубль
		},
	}
	got := customEmojis(msg)
	if len(got) != 1 {
		t.Fatalf("got %d custom emojis, want 1", len(got))
	}
	if id, _ := got[0].Get("id"); id != "5368324170671202286" {
		t.Fatalf("id = %v", id)
	}
	if em, _ := got[0].Get("emoji"); em != "🔥" {
		t.Fatalf("emoji = %v, want 🔥", em)
	}
}
