package mcpserver

// Несколько аккаунтов (профилей) за одним MCP-сервером.
//
// Профиль — глобальное состояние процесса, и у каждого аккаунта своя служба
// со своим соединением с Telegram. Поэтому сервер любого аккаунта сам
// выполняет только вызовы к своим чатам, а остальные передаёт службе нужного
// аккаунта (accounts.Call) с пометкой Local — там их уже не маршрутизируют:
//
//   - инструменты с chat — по ссылке «<аккаунт>/<alias>», а alias без
//     аккаунта ищется сначала у себя, потом у остальных (если он только у
//     одного из них);
//   - инструменты с account (папки, запросы доступа) — по нему;
//   - черновики и запросы доступа по id — сначала у себя, при not_found — у
//     остальных: id уникальны и так;
//   - tg_list_chats, tg_list_drafts, tg_list_subscriptions и tg_unsubscribe
//     без чата — у всех, ответ по аккаунтам.
//
// Пока аккаунт один, маршрутизации нет вовсе. Агентам из контейнеров (HTTP)
// она не положена: у них свой урезанный список одного аккаунта.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"tgagent/internal/accounts"
	"tgagent/internal/config"
	"tgagent/internal/core"
	"tgagent/internal/inbox"
	"tgagent/internal/omap"
	"tgagent/internal/svc"
)

type noRouteKey struct{}

// WithoutRouting — вызов уже передан из службы другого аккаунта: выполнять у себя.
func WithoutRouting(ctx context.Context) context.Context {
	return context.WithValue(ctx, noRouteKey{}, true)
}

func routable(ctx context.Context) bool {
	return ctx.Value(noRouteKey{}) == nil && agentOf(ctx) == nil
}

// forwardArgs — то же, что service.ToolArgs (service импортирует этот пакет).
type forwardArgs struct {
	Name  string          `json:"name"`
	Args  json.RawMessage `json:"args,omitempty"`
	Agent *inbox.Addr     `json:"agent,omitempty"`
	Local bool            `json:"local,omitempty"`
}

var (
	chatTools = set("tg_read_chat", "tg_view_media", "tg_download_file", "tg_transcribe", "tg_search_chat",
		"tg_list_topics", "tg_draft_message", "tg_edit_message", "tg_delete_message", "tg_react", "tg_subscribe", "tg_unsubscribe",
		"tg_draft_poll", "tg_poll_votes", "tg_vote", "tg_pass", "tg_mark_read", "tg_request_spoiler")
	accountTools = set("tg_list_folders", "tg_folder_chats", "tg_find_chat", "tg_request_access", "tg_unfiled_chats",
		"tg_move_chat", "tg_archive_chat", "tg_create_folder", "tg_edit_folder", "tg_delete_folder", "tg_search_public", "tg_stickers",
		"tg_leave_chats")
	idTools    = set("tg_wait_approval", "tg_send_draft", "tg_cancel_draft", "tg_wait_access")
	everyTools = set("tg_list_chats", "tg_list_drafts", "tg_list_subscriptions")
)

func set(names ...string) map[string]bool {
	m := map[string]bool{}
	for _, n := range names {
		m[n] = true
	}
	return m
}

// route — промежуточный слой MCP: вызов к чужому аккаунту уходит в его службу.
func route(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		call, ok := req.(*mcp.CallToolRequest)
		if method != "tools/call" || !ok || call.Params == nil || !routable(ctx) || !config.Multi() {
			return next(ctx, method, req)
		}
		name, raw := call.Params.Name, call.Params.Arguments
		var args map[string]any
		_ = json.Unmarshal(raw, &args)
		arg := func(key string) string {
			v, _ := args[key].(string)
			return strings.TrimSpace(v)
		}
		local := func() (mcp.Result, error) { return next(ctx, method, req) }

		switch {
		case chatTools[name] && !(name == "tg_unsubscribe" && arg("chat") == ""):
			acct, err := chatAccount(ctx, arg("chat"))
			if err != nil {
				return Failed(err), nil
			}
			if config.IsOwnAccount(acct) {
				return local()
			}
			return forward(ctx, acct, name, raw), nil

		case accountTools[name]:
			if config.IsOwnAccount(arg("account")) {
				return local()
			}
			acct, err := knownAccount(arg("account"))
			if err != nil {
				return Failed(err), nil
			}
			return forward(ctx, acct, name, raw), nil

		case idTools[name]:
			res, err := local()
			if err != nil || !notFound(res) {
				return res, err
			}
			for _, acct := range others() {
				if r := forward(ctx, acct, name, raw); !notFound(r) {
					return r, nil
				}
			}
			return res, nil

		case everyTools[name] || name == "tg_unsubscribe":
			res, err := local()
			if err != nil {
				return nil, err
			}
			parts := []*omap.Map{part(config.AccountName(), res)}
			for _, acct := range others() {
				parts = append(parts, part(acct, forward(ctx, acct, name, raw)))
			}
			hint := "Результаты сгруппированы по аккаунтам."
			switch name {
			case "tg_list_chats":
				hint = "Аккаунтов несколько. К чату не основного аккаунта обращайся «<аккаунт>/<alias>» " +
					"(alias в списке уже так и записан); alias, который есть только у одного аккаунта, работает и без него."
			case "tg_list_drafts":
				hint = "Черновики сгруппированы по аккаунтам. Фильтр status действует для каждого аккаунта; аргумента chat нет."
			case "tg_list_subscriptions":
				hint = "Подписки этой сессии сгруппированы по аккаунтам."
			}
			failed, okCount := false, 0
			for _, p := range parts {
				if _, ok := p.Get("error"); ok {
					failed = true
				} else {
					okCount++
				}
			}
			if failed {
				hint += " Есть ошибки: проверь error/message нужного аккаунта."
			}
			out := text(omap.Pretty(omap.New().Set("accounts", parts).Set("hint", hint)))
			if name == "tg_list_subscriptions" {
				out.IsError = okCount == 0
			} else {
				out.IsError = failed
			}
			return out, nil
		}
		return local()
	}
}

// chatAccount — чей чат: «work/team» — work; alias без аккаунта — свой, если
// он есть в своём списке, иначе тот единственный аккаунт, у кого он есть.
func chatAccount(ctx context.Context, chat string) (string, error) {
	if acct, _, ok := config.SplitRef(chat); ok {
		return acct, nil
	}
	own := config.AccountName()
	var callerProj string
	var projResolved bool
	visible := func(rules map[string]config.ChatRule, order []string) (map[string]config.ChatRule, []string) {
		hasScoped := false
		for _, a := range order {
			if len(rules[a].Projects) > 0 {
				hasScoped = true
				break
			}
		}
		if !hasScoped {
			return rules, order
		}
		if !projResolved {
			callerProj = core.CallerProject(ctx)
			projResolved = true
		}
		outRules := make(map[string]config.ChatRule, len(rules))
		outOrder := make([]string, 0, len(order))
		for _, a := range order {
			if rules[a].AllowsProject(callerProj) {
				outRules[a] = rules[a]
				outOrder = append(outOrder, a)
			}
		}
		return outRules, outOrder
	}
	if rules, order, err := config.LoadChats(config.ChatsFile()); err == nil {
		rules, order = visible(rules, order)
		if _, ok := config.FindChat(rules, order, chat); ok {
			return own, nil
		}
	}
	var found []string
	for _, acct := range others() {
		rules, order, err := config.LoadChats(config.ChatsFileOf(acct))
		if err != nil {
			continue
		}
		rules, order = visible(rules, order)
		if _, ok := config.FindChat(rules, order, chat); ok {
			found = append(found, acct)
		}
	}
	switch len(found) {
	case 0:
		return own, nil // пусть свой список и откажет — с перечнем алиасов
	case 1:
		return found[0], nil
	}
	refs := make([]string, len(found))
	for i, a := range found {
		refs[i] = a + "/" + chat
	}
	return "", &core.Bad{Msg: fmt.Sprintf("Чат '%s' есть у нескольких аккаунтов: %s — укажи нужный.",
		chat, strings.Join(refs, ", "))}
}

// knownAccount — аккаунт по имени из аргумента account.
func knownAccount(name string) (string, error) {
	if acct := config.FindAccount(name); acct != "" {
		return acct, nil
	}
	return "", &core.Bad{Msg: fmt.Sprintf("Аккаунта '%s' нет. Аккаунты: %s.", name,
		strings.Join(config.Accounts(), ", "))}
}

// checkAccount — инструмент с account выполняется только у своего аккаунта
// (к чужому вызов передаёт route).
func checkAccount(name string) error {
	if config.IsOwnAccount(name) {
		return nil
	}
	if _, err := knownAccount(name); err != nil {
		return err
	}
	return &core.Bad{Msg: fmt.Sprintf("Аккаунт '%s' обслуживает своя служба, а вызов к нему сюда пришёл "+
		"без передачи — повтори через основной MCP-сервер telegram.", name)}
}

func others() []string {
	var out []string
	for _, a := range config.Accounts() {
		if !config.IsOwnAccount(a) {
			out = append(out, a)
		}
	}
	return out
}

// forward — вызвать инструмент в службе аккаунта acct.
func forward(ctx context.Context, acct, name string, raw json.RawMessage) *mcp.CallToolResult {
	var res mcp.CallToolResult
	args := forwardArgs{Name: name, Args: raw, Agent: core.AgentOf(ctx), Local: true}
	var err error
	if name == "tg_list_subscriptions" {
		// Строго read-only: не запускать холодный `tg op`, который открыл бы и мигрировал state.db.
		err = accounts.Service(ctx, acct, "tool", args, &res)
		if errors.Is(err, svc.Unavailable) {
			return Failed(fmt.Errorf("аккаунт %s: служба не запущена — подписки этого аккаунта сейчас недоступны", acct))
		}
	} else {
		err = accounts.Call(ctx, acct, "tool", args, &res)
	}
	if err != nil {
		return Failed(fmt.Errorf("аккаунт %s: %w", acct, err))
	}
	return &res
}

// resultMap — ответ инструмента как объект (текст первого блока).
func resultMap(res mcp.Result) *omap.Map {
	r, ok := res.(*mcp.CallToolResult)
	if !ok || r == nil || len(r.Content) == 0 {
		return nil
	}
	t, ok := r.Content[0].(*mcp.TextContent)
	if !ok {
		return nil
	}
	m, err := omap.Decode([]byte(t.Text))
	if err != nil {
		return omap.New().Set("message", t.Text)
	}
	return m
}

func notFound(res mcp.Result) bool {
	m := resultMap(res)
	if m == nil {
		return false
	}
	for _, key := range []string{"error", "status"} {
		if v, ok := m.Get(key); ok {
			var s string
			if raw, ok := v.(json.RawMessage); ok && json.Unmarshal(raw, &s) == nil && s == "not_found" {
				return true
			}
		}
	}
	return false
}

// part — ответ одного аккаунта с его именем первым полем.
func part(acct string, res mcp.Result) *omap.Map {
	out := omap.New().Set("account", acct)
	m := resultMap(res)
	if m == nil {
		return out.Set("error", "error").Set("message", "пустой ответ")
	}
	m.Delete("account")
	m.Delete("hint")
	if r, ok := res.(*mcp.CallToolResult); ok && r.IsError {
		if _, exists := m.Get("error"); !exists {
			m.Set("error", "tool_error")
		}
	}
	return out.Merge(m)
}

// maxOnlyTelegram — инструменты, которых у аккаунтов MAX и WhatsApp пока нет.
var maxOnlyTelegram = set("tg_list_topics")

// maxGuard — в процессе профиля MAX или WhatsApp такие вызовы получают понятный отказ, а
// не ошибку Telegram.
func maxGuard(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if call, ok := req.(*mcp.CallToolRequest); ok && method == "tools/call" && call.Params != nil &&
			maxOnlyTelegram[call.Params.Name] && config.Network() != config.NetTelegram {
			return Failed(&core.Bad{Msg: fmt.Sprintf("%s: в %s нет тем форумов — читай и пиши без topic.",
				call.Params.Name, core.NetName(config.Network()))}), nil
		}
		return next(ctx, method, req)
	}
}
