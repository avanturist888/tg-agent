package bot

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"tgagent/internal/config"
	"tgagent/internal/outbox"
	"tgagent/internal/store"
)

func seedPeerDB(t *testing.T) {
	t.Helper()
	t.Setenv("TG_PROFILE", "")
	oldRoot := config.Root
	config.Root = t.TempDir()
	t.Cleanup(func() { config.Root = oldRoot })
	dir := config.DataPath()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	err = db.Write(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO peer_usernames(name, ref) VALUES('leysan_tg', 'user:111')`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO peer_usernames(name, ref) VALUES('old_renamed', 'user:333')`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO peer_usernames(name, ref) VALUES('new_renamed', 'user:333')`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO peer_usernames(name, ref) VALUES('my_self', 'user:42')`); err != nil {
			return err
		}
		return store.PutKV(context.Background(), tx, store.KeyPeersSelf, int64(42))
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestChatURL(t *testing.T) {
	seedPeerDB(t)
	s := &config.Settings{
		Chats: map[string]config.ChatRule{
			"leysan":     {Alias: "leysan", Peer: int64(111), Title: "Лейсан"},
			"no_uname":   {Alias: "no_uname", Peer: int64(222), Title: "Без логина"},
			"renamed":    {Alias: "renamed", Peer: int64(333), Title: "Переименован"},
			"pub_rule":   {Alias: "pub_rule", Peer: "@team_chat", Title: "Команда"},
			"bare_uname": {Alias: "bare_uname", Peer: "bare_chat", Title: "Без собаки"},
			"str_id":     {Alias: "str_id", Peer: "-1000111222333", Title: "Строковый ID"},
			"self_alias": {Alias: "self_alias", Peer: "self", Title: "Себе"},
			"sets_uname": {Alias: "sets_uname", Peer: int64(-1000123456), Username: "news_chan", Title: "Новости"},
			"priv_chan":  {Alias: "priv_chan", Peer: int64(-1000987654321), Title: "Закрытая группа"},
			"legacy_grp": {Alias: "legacy_grp", Peer: int64(-55555), Title: "Старая группа"},
			"saved":      {Alias: "saved", Peer: "me", Title: "Избранное"},
			"bad_uname":  {Alias: "bad_uname", Peer: "@bad)link", Title: "Странный"},
		},
	}

	replyID := int64(77)
	sentID := int64(88)
	queueID := int64(999)

	for _, tc := range []struct {
		name string
		s    *config.Settings
		d    *outbox.Draft
		want string
	}{
		{
			name: "user username from peer_usernames",
			s:    s,
			d:    &outbox.Draft{Chat: "leysan"},
			want: "https://t.me/leysan_tg",
		},
		{
			name: "ambiguous renamed user falls back to tg://user",
			s:    s,
			d:    &outbox.Draft{Chat: "renamed"},
			want: "tg://user?id=333",
		},
		{
			name: "user without username falls back to tg://user",
			s:    s,
			d:    &outbox.Draft{Chat: "no_uname"},
			want: "tg://user?id=222",
		},
		{
			name: "peer @username",
			s:    s,
			d:    &outbox.Draft{Chat: "pub_rule"},
			want: "https://t.me/team_chat",
		},
		{
			name: "peer bare username",
			s:    s,
			d:    &outbox.Draft{Chat: "bare_uname"},
			want: "https://t.me/bare_chat",
		},
		{
			name: "peer quoted numeric channel id",
			s:    s,
			d:    &outbox.Draft{Chat: "str_id"},
			want: "https://t.me/c/111222333/1",
		},
		{
			name: "peer self resolves self username",
			s:    s,
			d:    &outbox.Draft{Chat: "self_alias"},
			want: "https://t.me/my_self",
		},
		{
			name: "edit uses pinned EditPeer over changed alias",
			s:    s,
			d:    &outbox.Draft{Chat: "pub_rule", EditOf: 55, EditPeer: -1000777888999},
			want: "https://t.me/c/777888999/55",
		},
		{
			name: "delete after Sent does not anchor to deleted message",
			s:    s,
			d:    &outbox.Draft{Chat: "priv_chan", DeleteOf: 55, DeletePeer: -1000987654321, Status: outbox.Sent},
			want: "https://t.me/c/987654321/1",
		},
		{
			name: "rule.Username with forum topic",
			s:    s,
			d:    &outbox.Draft{Chat: "sets_uname", Topic: 15},
			want: "https://t.me/news_chan/15",
		},
		{
			name: "private supergroup default anchor",
			s:    s,
			d:    &outbox.Draft{Chat: "priv_chan"},
			want: "https://t.me/c/987654321/1",
		},
		{
			name: "private supergroup with topic",
			s:    s,
			d:    &outbox.Draft{Chat: "priv_chan", Topic: 42},
			want: "https://t.me/c/987654321/42",
		},
		{
			name: "private supergroup with reply_to",
			s:    s,
			d:    &outbox.Draft{Chat: "priv_chan", ReplyTo: &replyID},
			want: "https://t.me/c/987654321/77",
		},
		{
			name: "private supergroup with edit_of",
			s:    s,
			d:    &outbox.Draft{Chat: "priv_chan", EditOf: 55},
			want: "https://t.me/c/987654321/55",
		},
		{
			name: "private supergroup with sent message_id",
			s:    s,
			d:    &outbox.Draft{Chat: "priv_chan", MessageID: &sentID},
			want: "https://t.me/c/987654321/88",
		},
		{
			name: "private supergroup ignores pending scheduled queue id",
			s:    s,
			d:    &outbox.Draft{Chat: "priv_chan", MessageID: &queueID, Scheduled: true},
			want: "https://t.me/c/987654321/1",
		},
		{
			name: "legacy basic group has no link",
			s:    s,
			d:    &outbox.Draft{Chat: "legacy_grp"},
			want: "",
		},
		{
			name: "saved messages resolves self username",
			s:    s,
			d:    &outbox.Draft{Chat: "saved"},
			want: "https://t.me/my_self",
		},
		{
			name: "invalid username rejected",
			s:    s,
			d:    &outbox.Draft{Chat: "bad_uname"},
			want: "",
		},
		{
			name: "leave draft has no single chat link",
			s:    s,
			d:    &outbox.Draft{Chat: "leysan", Leave: &outbox.LeaveSpec{}},
			want: "",
		},
		{
			name: "MAX profile has no Telegram link",
			s:    &config.Settings{Network: config.NetMAX, Chats: s.Chats},
			d:    &outbox.Draft{Chat: "pub_rule"},
			want: "",
		},
		{
			name: "WhatsApp profile has no Telegram link",
			s:    &config.Settings{Network: config.NetWA, Chats: s.Chats},
			d:    &outbox.Draft{Chat: "pub_rule"},
			want: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ChatURL(tc.s, tc.d); got != tc.want {
				t.Fatalf("ChatURL = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCardClickableChatTitle(t *testing.T) {
	d := &outbox.Draft{ID: "d1", Chat: "leysan", Text: "Привет"}
	md := CardMarkdown(d, "Лейсан [VIP] · аккаунт main", "", "", "https://t.me/leysan_tg")
	wantMD := `Чат: **[Лейсан \[VIP\] · аккаунт main](https://t.me/leysan_tg)** (` + "`leysan`" + `)`
	if !strings.Contains(md, wantMD) {
		t.Fatalf("CardMarkdown missing clickable title %q:\n%s", wantMD, md)
	}
	h := CardHTML(d, "Лейсан <VIP>", "", "", "https://t.me/leysan_tg")
	wantHTML := `Чат: <b><a href="https://t.me/leysan_tg">Лейсан &lt;VIP&gt;</a></b> (<code>leysan</code>)`
	if !strings.Contains(h, wantHTML) {
		t.Fatalf("CardHTML missing clickable title %q:\n%s", wantHTML, h)
	}
}
