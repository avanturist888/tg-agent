package tgc

import (
	"context"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

func TestDialogRowReadInboxMaxID(t *testing.T) {
	page := &DialogPage{
		Chats: map[int64]tg.ChatClass{
			12345: &tg.Channel{ID: 12345, Title: "Новости", Broadcast: true, Username: "news_ch"},
		},
	}
	d := Dialog{
		Peer:           &tg.PeerChannel{ChannelID: 12345},
		Unread:         4,
		ReadInboxMaxID: 9876,
		Top:            9880,
	}
	row := dialogRow(d, page)
	if row.Unread != 4 || row.ReadInboxMaxID != 9876 || row.Kind != "channel" || row.Username != "news_ch" {
		t.Fatalf("unexpected DialogRow: %+v", row)
	}
}

func TestIterDialogsArchiveAndPartialSlice(t *testing.T) {
	calls := 0
	sawArchive := false
	c := &Conn{Peers: &PeerCache{data: newPeerData()}}
	c.API = tg.NewClient(historySinceInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
		req, ok := in.(*tg.MessagesGetDialogsRequest)
		if !ok {
			t.Fatalf("unexpected RPC %T", in)
		}
		calls++
		folderID, hasFolder := req.GetFolderID()
		if hasFolder && folderID == 1 {
			sawArchive = true
			out.(*tg.MessagesDialogsBox).Dialogs = &tg.MessagesDialogs{
				Dialogs: []tg.DialogClass{
					&tg.Dialog{Peer: &tg.PeerChat{ChatID: 300}, TopMessage: 5},
				},
				Chats: []tg.ChatClass{
					&tg.Chat{ID: 300, Title: "Могилы"},
				},
				Messages: []tg.MessageClass{
					&tg.Message{ID: 5, PeerID: &tg.PeerChat{ChatID: 300}, Date: 100},
				},
			}
			return nil
		}
		// Основной проход: первая страница возвращает Slice с Count=2, но только 1 диалог (< want=100) + DialogFolder.
		if req.OffsetID == 0 {
			out.(*tg.MessagesDialogsBox).Dialogs = &tg.MessagesDialogsSlice{
				Count: 2,
				Dialogs: []tg.DialogClass{
					&tg.DialogFolder{Folder: tg.Folder{ID: 1, Title: "Архив"}},
					&tg.Dialog{Peer: &tg.PeerChat{ChatID: 100}, TopMessage: 20},
				},
				Chats: []tg.ChatClass{
					&tg.Chat{ID: 100, Title: "Чат 1"},
				},
				Messages: []tg.MessageClass{
					&tg.Message{ID: 20, PeerID: &tg.PeerChat{ChatID: 100}, Date: 200},
				},
			}
			return nil
		}
		out.(*tg.MessagesDialogsBox).Dialogs = &tg.MessagesDialogsSlice{
			Count: 2,
			Dialogs: []tg.DialogClass{
				&tg.Dialog{Peer: &tg.PeerChat{ChatID: 200}, TopMessage: 10},
			},
			Chats: []tg.ChatClass{
				&tg.Chat{ID: 200, Title: "Чат 2"},
			},
			Messages: []tg.MessageClass{
				&tg.Message{ID: 10, PeerID: &tg.PeerChat{ChatID: 200}, Date: 150},
			},
		}
		return nil
	}))

	page, err := c.IterDialogs(context.Background(), 0)
	if err != nil {
		t.Fatalf("IterDialogs: %v", err)
	}
	if !sawArchive {
		t.Fatal("IterDialogs(limit=0) должен делать отдельный проход по архиву folder_id=1")
	}
	if len(page.Dialogs) != 3 {
		t.Fatalf("ожидали 3 диалога (2 основных + 1 из архива), получили %d (calls=%d)", len(page.Dialogs), calls)
	}
	if page.Dialogs[2].FolderID != 1 {
		t.Fatalf("диалог из архива должен иметь FolderID=1, получили %d", page.Dialogs[2].FolderID)
	}
}

func TestSearchMyChatsAndMatch(t *testing.T) {
	if !MatchChatQuery("ёжик", "Ежик в тумане", "") || !MatchChatQuery("@news", "Канал", "my_news_bot") {
		t.Fatal("MatchChatQuery должен учитывать ё/е и @username")
	}
	if MatchChatQuery("могилы", "Работа", "work_chat") {
		t.Fatal("ложное совпадение MatchChatQuery")
	}

	dialogsCache.Lock()
	dialogsCache.page = nil
	dialogsCache.Unlock()
	t.Cleanup(func() {
		dialogsCache.Lock()
		dialogsCache.page = nil
		dialogsCache.Unlock()
	})

	c := &Conn{Peers: &PeerCache{data: newPeerData()}}
	c.API = tg.NewClient(historySinceInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
		switch in.(type) {
		case *tg.MessagesGetDialogsRequest:
			out.(*tg.MessagesDialogsBox).Dialogs = &tg.MessagesDialogs{
				Dialogs: []tg.DialogClass{
					&tg.Dialog{Peer: &tg.PeerChat{ChatID: 10}, TopMessage: 1},
				},
				Chats: []tg.ChatClass{
					&tg.Chat{ID: 10, Title: "Работа"},
				},
			}
			return nil
		case *tg.ContactsSearchRequest:
			out.(*tg.ContactsFound).MyResults = []tg.PeerClass{
				&tg.PeerChat{ChatID: 777},
			}
			out.(*tg.ContactsFound).Results = []tg.PeerClass{
				&tg.PeerChannel{ChannelID: 888}, // чужой глобальный канал — не должен попасть в выдачу
			}
			out.(*tg.ContactsFound).Chats = []tg.ChatClass{
				&tg.Chat{ID: 777, Title: "Могилы старые"},
				&tg.Channel{ID: 888, Title: "Чужой канал Могилы", Broadcast: true},
			}
			return nil
		default:
			t.Fatalf("unexpected RPC %T", in)
			return nil
		}
	}))

	rows, err := c.SearchMyChats(context.Background(), "могилы", 10)
	if err != nil {
		t.Fatalf("SearchMyChats: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != -777 || rows[0].Title != "Могилы старые" {
		t.Fatalf("ожидали только собственный чат -777 (без глобального 888), получили %+v", rows)
	}
}
