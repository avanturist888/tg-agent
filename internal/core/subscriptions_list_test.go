package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"tgagent/internal/config"
	"tgagent/internal/inbox"
	"tgagent/internal/omap"
)

// subsSnapshot — подписки и треды шлюза как они лежат в state.db.
func subsSnapshot(t *testing.T, s *config.Settings) string {
	t.Helper()
	db, err := stateDB(s)
	if err != nil {
		t.Fatal(err)
	}
	subs, err := subsTab.All(context.Background(), db.Q())
	if err != nil {
		t.Fatal(err)
	}
	remote, err := remoteTab.All(context.Background(), db.Q())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal([]any{subs, remote})
	return string(b)
}

type subsList struct {
	Subscriptions []map[string]any `json:"subscriptions"`
	Hint          string           `json:"hint"`
}

func listSubs(t *testing.T, ctx context.Context, s *config.Settings) (subsList, string) {
	t.Helper()
	out, err := ListSubscriptions(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	text := omap.Pretty(out)
	var l subsList
	if err := json.Unmarshal([]byte(text), &l); err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	return l, text
}

func TestListSubscriptionsOwnOnlyAndReadOnly(t *testing.T) {
	s := watchEnv(t)
	rule := s.Chats["test"]
	rule.Send = true // очередь — только в чатах с отправкой
	s.Chats["test"] = rule
	s.Chats["other"] = config.ChatRule{Alias: "other", Peer: int64(-100456), Read: true}
	s.ChatOrder = append(s.ChatOrder, "other")
	appendNewer(s, "test", []int{10})
	appendNewer(s, "other", []int{20})

	a := inbox.Addr{Session: "sess-a", Socket: `\\.\pipe\secret-pipe-a`, Token: "secret-token-a"}
	b := inbox.Addr{Session: "sess-b", Socket: `\\.\pipe\secret-pipe-b`, Token: "secret-token-b"}
	ctxA, ctxB := WithAgent(context.Background(), &a), WithAgent(context.Background(), &b)
	if _, err := Subscribe(ctxB, s, "test", SubOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, err := Subscribe(ctxB, s, "other", SubOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, err := Subscribe(ctxA, s, "test", SubOpts{After: 5, From: []string{"@Ivan"}, Text: []string{"Счёт"}}); err != nil {
		t.Fatal(err)
	}
	// тема — без запроса к Telegram; b не отвечает — список его не оживляет
	if err := editSubs(s, func(subs map[string]*subscription) bool {
		subs[a.Key()].Topics = map[string]int{"test": 7}
		subs[b.Key()].Dead = time.Now().Add(-time.Hour)
		return true
	}); err != nil {
		t.Fatal(err)
	}
	before := subsSnapshot(t, s)

	l, text := listSubs(t, ctxA, s)
	if len(l.Subscriptions) != 1 {
		t.Fatalf("у a одна подписка: %s", text)
	}
	row := l.Subscriptions[0]
	if row["chat"] != "test" || row["topic"] != float64(7) || row["after_id"] != float64(5) ||
		row["queue_position"] != float64(1) || row["queue_size"] != float64(2) || row["since"] == nil {
		t.Fatalf("подписка a: %s", text)
	}
	if from, _ := row["from"].([]any); len(from) != 1 || from[0] != "ivan" {
		t.Fatalf("фильтр from: %s", text)
	}
	if words, _ := row["text"].([]any); len(words) != 1 || words[0] != "счет" {
		t.Fatalf("фильтр text: %s", text)
	}
	for _, leak := range []string{"other", "sess-a", "sess-b", "secret-pipe", "secret-token", "pipe", "session"} {
		if strings.Contains(text, leak) {
			t.Fatalf("в ответе %q:\n%s", leak, text)
		}
	}

	l, text = listSubs(t, ctxB, s)
	if len(l.Subscriptions) != 2 || l.Subscriptions[0]["chat"] != "other" || l.Subscriptions[1]["chat"] != "test" ||
		l.Subscriptions[1]["queue_position"] != float64(2) || l.Subscriptions[1]["filter"] != "весь чат" {
		t.Fatalf("подписки b: %s", text)
	}
	// чат «other» только для чтения — очереди там нет
	if _, ok := l.Subscriptions[0]["queue_position"]; ok {
		t.Fatalf("очередь в чате только для чтения: %s", text)
	}
	if strings.Contains(text, "ivan") || strings.Contains(text, "secret") {
		t.Fatalf("b видит фильтр или адрес a: %s", text)
	}

	if after := subsSnapshot(t, s); after != before {
		t.Fatalf("список изменил state.db:\nдо:    %s\nпосле: %s", before, after)
	}

	// чат убрали из белого списка — его в ответе нет
	delete(s.Chats, "other")
	if l, text = listSubs(t, ctxB, s); len(l.Subscriptions) != 1 || l.Subscriptions[0]["chat"] != "test" {
		t.Fatalf("чат вне списка: %s", text)
	}
	// чтение выключено — тоже
	rule.Read = false
	s.Chats["test"] = rule
	if l, text = listSubs(t, ctxB, s); len(l.Subscriptions) != 0 {
		t.Fatalf("чат без чтения: %s", text)
	}
}

func TestListSubscriptionsEmptyAndNoSession(t *testing.T) {
	s := watchEnv(t)
	c := inbox.Addr{Session: "sess-c", Socket: "pipe-c", Token: "tok-c"}
	l, text := listSubs(t, WithAgent(context.Background(), &c), s)
	if len(l.Subscriptions) != 0 || !strings.Contains(l.Hint, "tg_subscribe") || !strings.Contains(text, `"subscriptions": []`) {
		t.Fatalf("пустой список: %s", text)
	}

	var bad *Bad
	if _, err := ListSubscriptions(WithAgent(context.Background(), nil), s); !errors.As(err, &bad) || err.Error() != noInbox {
		t.Fatalf("без адреса сессии: %v", err)
	}
	ctx := WithNoAgentReason(WithAgent(context.Background(), nil), "codex")
	if _, err := ListSubscriptions(ctx, s); !errors.As(err, &bad) || err.Error() != noInboxCodex {
		t.Fatalf("Codex без треда: %v", err)
	}
}

func TestListSubscriptionsContainerAgent(t *testing.T) {
	s, agent, _ := remoteEnvSetup(t)
	ctx := context.Background()
	if _, err := Subscribe(ctx, agent, "test", SubOpts{After: 3}); err != nil {
		t.Fatal(err)
	}
	// тред шлюза уже заведён; чужой чат того же окружения, другое окружение
	// и выключенная подписка — не его
	if err := editRemote(s, func(subs map[string]*remoteSub) bool {
		subs[remoteKey("box", "test")].Thread = "secret-thread-id"
		subs[remoteKey("box", "other")] = &remoteSub{Env: "box", Chat: "other", On: true, Thread: "thr-other"}
		subs[remoteKey("box2", "test")] = &remoteSub{Env: "box2", Chat: "test", On: true, After: 99}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	// местная подписка сессии на тот же чат агенту из контейнера не видна
	local := inbox.Addr{Session: "local", Socket: "pipe-local", Token: "tok-local"}
	if _, err := Subscribe(WithAgent(ctx, &local), s, "test", SubOpts{After: 42}); err != nil {
		t.Fatal(err)
	}
	before := subsSnapshot(t, s)

	l, text := listSubs(t, WithAgent(ctx, &local), agent)
	if len(l.Subscriptions) != 1 || l.Subscriptions[0]["chat"] != "test" || l.Subscriptions[0]["after_id"] != float64(3) {
		t.Fatalf("подписки агента из контейнера: %s", text)
	}
	for _, leak := range []string{"thread", "secret-thread-id", "other", "box", "by", "local"} {
		if strings.Contains(text, leak) {
			t.Fatalf("в ответе %q:\n%s", leak, text)
		}
	}
	if after := subsSnapshot(t, s); after != before {
		t.Fatalf("список изменил state.db:\nдо:    %s\nпосле: %s", before, after)
	}

	// отписался — пусто
	if _, err := Unsubscribe(ctx, agent, "test"); err != nil {
		t.Fatal(err)
	}
	if l, text = listSubs(t, ctx, agent); len(l.Subscriptions) != 0 {
		t.Fatalf("после отписки: %s", text)
	}

	noEnv := s.Restrict(&config.Agent{Name: "box-agent", Chats: []string{"test"}})
	if _, err := ListSubscriptions(ctx, noEnv); err == nil || !strings.Contains(err.Error(), "env") {
		t.Fatalf("агент без окружения: %v", err)
	}
}

func TestListSubscriptionsExactAliasAndDisabledPolicy(t *testing.T) {
	s := watchEnv(t)
	s.Chats["other"] = config.ChatRule{Alias: "other", Peer: "oldalias", Read: true, Send: true}
	s.ChatOrder = append(s.ChatOrder, "other")
	s.SendPolicy = "disabled"

	a1 := inbox.Addr{Session: "s1", Socket: "pipe1", Token: "tok1"}
	a2 := inbox.Addr{Session: "s2", Socket: "pipe2", Token: "tok2"}
	ctx := WithAgent(context.Background(), &a1)

	// Подписка на "other" у двоих (с send=true, но TG_SEND_POLICY=disabled) + устаревшая подписка
	// на удалённый alias "oldalias", который совпадает с Peer ("oldalias") другого разрешённого чата "other".
	if err := editSubs(s, func(subs map[string]*subscription) bool {
		subs[a1.Key()] = &subscription{Agent: a1, Chats: map[string]int{"other": 10, "oldalias": 5}}
		subs[a2.Key()] = &subscription{Agent: a2, Chats: map[string]int{"other": 10}}
		return true
	}); err != nil {
		t.Fatal(err)
	}

	l, text := listSubs(t, ctx, s)
	if len(l.Subscriptions) != 1 || l.Subscriptions[0]["chat"] != "other" {
		t.Fatalf("удалённый alias совпал с чужим Peer или пропал other: %s", text)
	}
	if _, hasPos := l.Subscriptions[0]["queue_position"]; hasPos {
		t.Fatalf("при TG_SEND_POLICY=disabled очередь не должна показываться: %s", text)
	}
	if _, hasSize := l.Subscriptions[0]["queue_size"]; hasSize {
		t.Fatalf("при TG_SEND_POLICY=disabled queue_size не должен показываться: %s", text)
	}

	// Контейнерная ветка: та же точная проверка alias.
	if err := editRemote(s, func(m map[string]*remoteSub) bool {
		m["box/oldalias"] = &remoteSub{Env: "box", Chat: "oldalias", On: true, After: 5}
		m["box/other"] = &remoteSub{Env: "box", Chat: "other", On: true, After: 10}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	agent := s.Restrict(&config.Agent{Name: "box-agent", Env: "box", Chats: []string{"other"}})
	lr, textR := listSubs(t, ctx, agent)
	if len(lr.Subscriptions) != 1 || lr.Subscriptions[0]["chat"] != "other" {
		t.Fatalf("контейнерная ветка пропустила удалённый alias: %s", textR)
	}
}

func TestListSubscriptionsDecodeErrorHidesOtherKey(t *testing.T) {
	s := watchEnv(t)
	db, err := stateDB(s)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO subscriptions(key, body) VALUES(?, ?)`, "secret-other-session", `{"chats":"bad"}`)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO t3_threads(key, body) VALUES(?, ?)`, "other-env/secret-chat", `{"after":"bad"}`)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	a := inbox.Addr{Session: "mine", Socket: "pipe", Token: "tok"}
	_, err = ListSubscriptions(WithAgent(ctx, &a), s)
	if err == nil || strings.Contains(err.Error(), "secret-other-session") {
		t.Fatalf("ошибка локального списка раскрыла чужой ключ или пропала: %v", err)
	}

	agent := s.Restrict(&config.Agent{Name: "box-agent", Env: "box", Chats: []string{"test"}})
	_, err = ListSubscriptions(ctx, agent)
	if err == nil || strings.Contains(err.Error(), "other-env/secret-chat") {
		t.Fatalf("ошибка контейнерного списка раскрыла чужой ключ или пропала: %v", err)
	}
}
