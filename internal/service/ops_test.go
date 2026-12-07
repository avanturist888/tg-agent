package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"tgagent/internal/config"
	"tgagent/internal/inbox"
	"tgagent/internal/store"
)

func isolatedEnv(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	oldRoot := config.Root
	config.Root = root
	t.Cleanup(func() { config.Root = oldRoot; _ = config.SetProfile("") })
	if err := config.SetProfile(""); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "config"), 0o700); err != nil {
		t.Fatal(err)
	}
	botEnv := filepath.Join(root, "no-bot.env")
	env := "TG_API_ID=1\nTG_API_HASH=h\nTG_SEND_POLICY=human_approval\nTG_BOT_ENV_FILE=" + botEnv + "\n"
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "config", "chats.toml"), []byte("[[chat]]\nalias = \"test\"\nid = 1\nread = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

// TestToolListSubscriptionsDoesNotCallHello проверяет, что вызов
// tg_list_subscriptions через операцию службы "tool" (с пересланным Codex-адресом)
// возвращает подписку, не вызывает core.Hello и не снимает флаг Dead в state.db.
func TestToolListSubscriptionsDoesNotCallHello(t *testing.T) {
	isolatedEnv(t)
	s, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(s.DataDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	agent := inbox.Addr{Session: "sess-1", Kind: inbox.KindCodex}
	subKey := agent.Key()
	rawSub := `{"agent":{"session":"sess-1","kind":"codex"},"chats":{"test":42},"dead":"2026-12-06T00:00:00Z"}`
	if err := db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO subscriptions(key, body) VALUES(?, ?)`, subKey, rawSub)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	args, _ := json.Marshal(ToolArgs{
		Name:  "tg_list_subscriptions",
		Args:  json.RawMessage(`{}`),
		Agent: &agent,
		Local: true,
	})
	res, err := ops["tool"].fn(ctx, args)
	if err != nil {
		t.Fatalf("ops[tool] tg_list_subscriptions: %v", err)
	}
	ctr, ok := res.(*mcp.CallToolResult)
	if !ok || ctr.IsError || len(ctr.Content) == 0 {
		t.Fatalf("неожиданный ответ: %#v", res)
	}
	txt := ctr.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(txt, `"chat": "test"`) || !strings.Contains(txt, `"after_id": 42`) {
		t.Fatalf("ответ не содержит ожидаемую подписку test/42:\n%s", txt)
	}

	var after string
	if err := db.Q().QueryRowContext(ctx, `SELECT body FROM subscriptions WHERE key = ?`, subKey).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != rawSub {
		t.Fatalf("tg_list_subscriptions изменил запись подписки (вызвал Hello?):\nдо:    %s\nпосле: %s", rawSub, after)
	}
}

// TestDoBuildListSubscriptionsRequiresRunningService проверяет, что при
// остановленной службе DoBuild (используемый tg tool-call и tg op tool)
// не запускает локальный обработчик tg_list_subscriptions и не создаёт state.db.
func TestDoBuildListSubscriptionsRequiresRunningService(t *testing.T) {
	root := isolatedEnv(t)
	var out mcp.CallToolResult
	_, err := DoBuild(context.Background(), "tool", ToolArgs{
		Name:  "tg_list_subscriptions",
		Args:  json.RawMessage(`{}`),
		Agent: &inbox.Addr{Session: "sess-1", Kind: inbox.KindCodex},
	}, &out)
	if err == nil || !strings.Contains(err.Error(), "не запущена") {
		t.Fatalf("ждали отказ из-за остановленной службы, получили: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "data", "state.db")); !os.IsNotExist(err) {
		t.Fatalf("DoBuild создал state.db при остановленной службе, stat err=%v", err)
	}
}
