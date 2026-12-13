package mcpserver

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"tgagent/internal/config"
	"tgagent/internal/core"
	"tgagent/internal/inbox"
	"tgagent/internal/store"
	"tgagent/internal/svc"
)

// fakeAccount — служба аккаунта work: на «tool» отвечает тем, что получила.
type fakeAccount struct {
	mu    sync.Mutex
	calls []forwardArgs
}

func (f *fakeAccount) got() []forwardArgs {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]forwardArgs(nil), f.calls...)
}

// routeEnv — установка с аккаунтами main и work; служба work — подделка на
// её настоящем канале.
func routeEnv(t *testing.T) *fakeAccount {
	t.Helper()
	old := config.Root
	config.Root = t.TempDir()
	t.Cleanup(func() { config.Root = old; _ = config.SetProfile("") })
	write := func(rel, body string) {
		path := filepath.Join(config.Root, rel)
		os.MkdirAll(filepath.Dir(path), 0o700)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(".env", "TG_API_ID=1\nTG_API_HASH=x\nTG_SEND_POLICY=human_approval\nTG_BOT_ENV_FILE=nope\n")
	write("config/chats.toml", "[[chat]]\nalias = \"team\"\nid = -100123\nsend = true\n")
	db, err := store.Open(filepath.Join(config.Root, "data"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutKV(context.Background(), db.Q(), store.KeyAccount, map[string]string{"first_name": "Основной"}); err != nil {
		t.Fatal(err)
	}
	write("profiles/work/.env", "TG_API_ID=1\nTG_API_HASH=x\nTG_SEND_POLICY=human_approval\n")
	write("profiles/work/config/chats.toml",
		"[[chat]]\nalias = \"team\"\nid = -100555\n\n[[chat]]\nalias = \"client\"\nid = -100777\n")

	f := &fakeAccount{}
	tool := func(ctx context.Context, raw json.RawMessage) (any, error) {
		var a forwardArgs
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		f.mu.Lock()
		f.calls = append(f.calls, a)
		f.mu.Unlock()
		body := `{"account":"work","from":"work","tool":"` + a.Name + `"}`
		if a.Name == "tg_wait_approval" {
			body = `{"draft_id":"x","status":"waiting"}`
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: body}}}, nil
	}
	if err := config.SetProfile("work"); err != nil {
		t.Fatal(err)
	}
	srv, err := svc.Listen(map[string]svc.Handler{"tool": tool}, ErrorKind)
	_ = config.SetProfile("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go srv.Serve(ctx)
	t.Cleanup(cancel)
	return f
}

func callText(t *testing.T, ctx context.Context, name, args string) string {
	t.Helper()
	res, err := CallTool(ctx, name, json.RawMessage(args))
	if err != nil {
		t.Fatal(err)
	}
	return res.Content[0].(*mcp.TextContent).Text
}

func TestRouteToOtherAccount(t *testing.T) {
	f := routeEnv(t)
	agent := &inbox.Addr{Session: "s1", Socket: "pipe", Token: "tok"}
	ctx := core.WithAgent(context.Background(), agent)

	// ссылка с аккаунтом — в его службу, с адресом сессии и пометкой Local
	if out := callText(t, ctx, "tg_read_chat", `{"chat":"work/team","limit":5}`); !strings.Contains(out, `"from":"work"`) {
		t.Fatalf("work/team: %s", out)
	}
	// alias, который есть только у work, — тоже туда
	callText(t, ctx, "tg_subscribe", `{"chat":"client"}`)
	if out := callText(t, ctx, "tg_delete_message", `{"chat":"work/team","message_id":42}`); !strings.Contains(out, `"from":"work"`) {
		t.Fatalf("tg_delete_message work/team: %s", out)
	}
	calls := f.got()
	if len(calls) != 3 || calls[0].Name != "tg_read_chat" || !calls[0].Local || calls[0].Agent == nil ||
		calls[0].Agent.Session != "s1" || !strings.Contains(string(calls[0].Args), "work/team") ||
		calls[1].Name != "tg_subscribe" || calls[2].Name != "tg_delete_message" {
		t.Fatalf("передача: %+v", calls)
	}
	// alias, который есть у обоих, — свой
	if acct, err := chatAccount(context.Background(), "team"); err != nil || acct != "main" {
		t.Fatalf("team: %s %v", acct, err)
	}
	if acct, err := chatAccount(context.Background(), "-100555"); err != nil || acct != "work" {
		t.Fatalf("по id: %s %v", acct, err)
	}

	// папки чужого аккаунта — по account; неизвестный аккаунт — ошибка
	callText(t, ctx, "tg_list_folders", `{"account":"work"}`)
	if out := callText(t, ctx, "tg_list_folders", `{"account":"nobody"}`); !strings.Contains(out, "Аккаунта 'nobody' нет") {
		t.Fatalf("неизвестный аккаунт: %s", out)
	}

	// черновик не наш — спрашиваем остальных
	if out := callText(t, ctx, "tg_wait_approval", `{"draft_id":"0101-0000-abcd","timeout_sec":1}`); !strings.Contains(out, `"waiting"`) {
		t.Fatalf("черновик другого аккаунта: %s", out)
	}

	// список чатов — по аккаунтам
	out := callText(t, ctx, "tg_list_chats", `{}`)
	var list struct {
		Accounts []map[string]any `json:"accounts"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list.Accounts) != 2 ||
		list.Accounts[0]["account"] != "main" || list.Accounts[0]["user"] != "Основной" ||
		list.Accounts[1]["account"] != "work" || list.Accounts[1]["tool"] != "tg_list_chats" {
		t.Fatalf("tg_list_chats по аккаунтам: %s", out)
	}

	// вызов, уже переданный из другой службы, дальше не идёт
	before := len(f.got())
	callText(t, WithoutRouting(ctx), "tg_list_folders", `{"account":"work"}`)
	// агент из контейнера — только свой аккаунт
	callText(t, WithAgent(context.Background(), &config.Agent{Name: "box", Chats: []string{"team"}}),
		"tg_read_chat", `{"chat":"work/team"}`)
	if len(f.got()) != before {
		t.Fatalf("лишняя передача: %+v", f.got()[before:])
	}
}

func TestDraftListValidationRemainsAnErrorAcrossAccounts(t *testing.T) {
	f := routeEnv(t)
	res, err := CallTool(context.Background(), "tg_list_drafts", json.RawMessage(`{"chat":"team"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatal("aggregated validation failure was reported as success")
	}
	var body struct {
		Accounts []map[string]any `json:"accounts"`
		Hint     string           `json:"hint"`
	}
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Accounts) != 2 || body.Accounts[0]["error"] == nil || body.Accounts[0]["message"] == nil {
		t.Fatalf("local validation error lost: %+v", body.Accounts)
	}
	// The other account may be an older server: keep its partial response,
	// but never turn its response into proof of a successful aggregate.
	if body.Accounts[1]["tool"] != "tg_list_drafts" || !strings.Contains(body.Hint, "Черновики") || strings.Contains(body.Hint, "alias в списке") {
		t.Fatalf("wrong tool or hint: %+v", body)
	}
	for _, call := range f.got() {
		if call.Name != "tg_list_drafts" {
			t.Fatalf("called another tool: %s", call.Name)
		}
	}
}

func TestListSubscriptionsAcrossAccounts(t *testing.T) {
	f := routeEnv(t)
	agent := &inbox.Addr{Session: "s1", Socket: "pipe", Token: "tok"}
	res, err := CallTool(core.WithAgent(context.Background(), agent), "tg_list_subscriptions", json.RawMessage(`{}`))
	if err != nil || res.IsError {
		t.Fatalf("список подписок: %v, %+v", err, res)
	}
	var body struct {
		Accounts []map[string]any `json:"accounts"`
		Hint     string           `json:"hint"`
	}
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Accounts) != 2 || body.Accounts[0]["account"] != "main" || body.Accounts[0]["subscriptions"] == nil ||
		body.Accounts[1]["tool"] != "tg_list_subscriptions" || !strings.Contains(body.Hint, "Подписки этой сессии") {
		t.Fatalf("по аккаунтам: %+v", body)
	}
	// службе work — та же сессия: она покажет только её подписки
	calls := f.got()
	if len(calls) != 1 || calls[0].Agent == nil || calls[0].Agent.Session != "s1" || !calls[0].Local {
		t.Fatalf("передача: %+v", calls)
	}
}

func TestDraftListSuccessHasDraftHint(t *testing.T) {
	routeEnv(t)
	res, err := CallTool(context.Background(), "tg_list_drafts", json.RawMessage(`{}`))
	if err != nil || res.IsError {
		t.Fatalf("valid list failed: %v, %+v", err, res)
	}
	if !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "Черновики сгруппированы") {
		t.Fatal("draft list has no draft-specific hint")
	}
}

func TestListSubscriptionsPartialSuccessAndStoppedAccount(t *testing.T) {
	// Создаём root с профилем work, но БЕЗ запущенной службы work.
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
	workDir := filepath.Join(root, "profiles", "work")
	if err := os.MkdirAll(filepath.Join(workDir, "config"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".env"), []byte("TG_API_ID=1\nTG_API_HASH=h\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	agent := &inbox.Addr{Session: "s1", Socket: "pipe", Token: "tok"}
	res, err := CallTool(core.WithAgent(context.Background(), agent), "tg_list_subscriptions", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("при ответе main частичный успех должен иметь IsError=false: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(workDir, "data", "state.db")); !os.IsNotExist(err) {
		t.Fatalf("остановленный профиль work не должен открывать/создавать state.db, stat err=%v", err)
	}
	var body struct {
		Accounts []map[string]any `json:"accounts"`
		Hint     string           `json:"hint"`
	}
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Accounts) != 2 || body.Accounts[0]["subscriptions"] == nil || body.Accounts[1]["error"] == nil {
		t.Fatalf("ожидали main ok + work error: %+v", body)
	}
	if msg, _ := body.Accounts[1]["message"].(string); !strings.Contains(msg, "подписки этого аккаунта сейчас недоступны") {
		t.Fatalf("ожидали сообщение о незапущенной службе work (accounts.Service), получили: %q", msg)
	}
}
