// Package service — служба tg-agent и её операции.
//
// Служба (`tg serve`, в Планировщике — `tgw.exe serve`) держит постоянное
// соединение с Telegram, пишет ленты по событиям, разбирает кнопки бота и
// досылает автоотправку. Остальные процессы — MCP-прослойки агентов, CLI,
// окно управления — вызывают её операции через Do. Если служба не запущена,
// Do выполняет ту же операцию на месте, с прямым подключением к Telegram.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"tgagent/internal/accounts"
	"tgagent/internal/audit"
	"tgagent/internal/bot"
	"tgagent/internal/config"
	"tgagent/internal/core"
	"tgagent/internal/inbox"
	"tgagent/internal/lock"
	"tgagent/internal/mcpserver"
	"tgagent/internal/svc"
	"tgagent/internal/tgc"
)

// ── аргументы и результаты операций ─────────────────────────────────────

type ToolArgs struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
	// Agent — входящий канал сессии Claude Code, от которой вызов (для tg_subscribe)
	Agent *inbox.Addr `json:"agent,omitempty"`
	// Meta — _meta вызова: у Codex и Antigravity там номер треда (Agent тогда нет)
	Meta map[string]any `json:"meta,omitempty"`
	// PiSession — путь файла сессии pi, от которой вызов (треды T3 под
	// драйвером pi: ни канала Claude, ни _meta у них нет). Служба признаёт
	// его только по базе T3 (core.AgentFromPi), для прослойки это подсказка
	PiSession string `json:"pi_session,omitempty"`
	// Local — вызов передала служба другого аккаунта: выполнить у себя, не
	// маршрутизируя дальше (mcpserver/route.go)
	Local bool `json:"local,omitempty"`
}

type BotTokenArgs struct {
	Chat  string `json:"chat"`
	Limit int    `json:"limit"`
}

type BotToken struct {
	Token     string `json:"token"`
	MessageID int    `json:"message_id"`
}

type MaxInspectArgs struct {
	ChatID int64 `json:"chat_id"`
	Limit  int   `json:"limit"`
}

type LimitArgs struct {
	Limit int `json:"limit"`
}

type DraftArgs struct {
	ID string `json:"id"`
	By string `json:"by"`
}

type UpstreamAckArgs struct {
	Source string `json:"source"` // id источника или "all"
	Note   string `json:"note"`   // вывод агента — дописывается в карточку
}

type ValueArgs struct {
	Value string `json:"value"`
}

// WALoginArgs — tg wa login: номер (вход кодом вместо QR) и «связать заново».
type WALoginArgs struct {
	Phone string `json:"phone,omitempty"`
	Force bool   `json:"force,omitempty"`
}

// Self — владелец аккаунта.
type Self struct {
	ID        int64  `json:"id"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
}

// Status — состояние службы.
type Status struct {
	Build      string    `json:"build"`
	PID        int       `json:"pid"`
	Started    time.Time `json:"started"`
	Connected  bool      `json:"connected"`
	Authorized bool      `json:"authorized"`
	Buttons    bool      `json:"buttons"`            // слушает кнопки бота
	MCPHTTP    string    `json:"mcp_http,omitempty"` // адрес MCP по HTTP для агентов из контейнеров
}

// Check — живая проверка для doctor и окна.
type Check struct {
	Session      string  `json:"session"` // ok / not_logged_in / error
	SessionError string  `json:"session_error,omitempty"`
	User         *Self   `json:"user,omitempty"`
	Bot          string  `json:"bot,omitempty"`
	BotError     string  `json:"bot_error,omitempty"`
	ClockOffset  float64 `json:"clock_offset_sec"`
}

// ── операции ─────────────────────────────────────────────────────────────

type op struct {
	fn func(ctx context.Context, args json.RawMessage) (any, error)
	// local — можно выполнить на месте, если службы нет
	local bool
}

var started = time.Now()

func decode[T any](raw json.RawMessage) (T, error) {
	var v T
	if len(raw) > 0 && string(raw) != "null" {
		err := json.Unmarshal(raw, &v)
		return v, err
	}
	return v, nil
}

func withSettings[T any](fn func(ctx context.Context, s *config.Settings, a T) (any, error)) func(context.Context, json.RawMessage) (any, error) {
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		a, err := decode[T](raw)
		if err != nil {
			return nil, &core.Bad{Msg: "аргументы: " + err.Error()}
		}
		s, err := config.Load()
		if err != nil {
			return nil, err
		}
		return fn(ctx, s, a)
	}
}

var ops map[string]op

func init() {
	ops = map[string]op{
		"tools": {local: true, fn: func(ctx context.Context, _ json.RawMessage) (any, error) {
			return mcpserver.Tools(ctx)
		}},
		"tool": {local: true, fn: func(ctx context.Context, raw json.RawMessage) (any, error) {
			a, err := decode[ToolArgs](raw)
			if err != nil {
				return nil, &core.Bad{Msg: "аргументы: " + err.Error()}
			}
			readOnly := a.Name == "tg_list_subscriptions"
			if a.Agent == nil && len(a.Meta) > 0 {
				var s *config.Settings
				if !readOnly {
					s, _ = config.Load()
				}
				a.Agent = core.AgentFromMeta(ctx, s, a.Meta)
				if a.Agent == nil {
					reason := "codex"
					if inbox.Antigravity(a.Meta) {
						reason = "antigravity"
					}
					ctx = core.WithNoAgentReason(ctx, reason)
				}
			} else if a.Agent == nil && a.PiSession != "" {
				var s *config.Settings
				if !readOnly {
					s, _ = config.Load()
				}
				a.Agent = core.AgentFromPi(ctx, s, a.PiSession)
				if a.Agent == nil {
					ctx = core.WithNoAgentReason(ctx, "pi")
				}
			} else if a.Agent != nil && a.Agent.Codex() && !readOnly {
				// вызов передала служба другого аккаунта: тред жив и здесь
				if s, err := config.Load(); err == nil {
					_ = core.Hello(s, *a.Agent)
				}
			}
			ctx = core.WithAgent(ctx, a.Agent)
			if a.Local {
				ctx = mcpserver.WithoutRouting(ctx)
			}
			return mcpserver.CallTool(ctx, a.Name, a.Args)
		}},
		"hello": {fn: withSettings(func(ctx context.Context, s *config.Settings, a inbox.Addr) (any, error) {
			helloOthers(a) // подписки на чаты других аккаунтов живут в их службах
			return map[string]bool{"ok": true}, core.Hello(s, a)
		})},
		"hello_peer": {fn: withSettings(func(ctx context.Context, s *config.Settings, a inbox.Addr) (any, error) {
			return map[string]bool{"ok": true}, core.Hello(s, a)
		})},
		"cleanup_saved_file": {fn: withSettings(func(ctx context.Context, s *config.Settings, a DraftArgs) (any, error) {
			return core.CleanupSavedFile(ctx, s, a.ID)
		})},
		// нажатие кнопки общего бота: основная служба передаёт его аккаунту
		"callback": {local: true, fn: withSettings(func(ctx context.Context, s *config.Settings, q bot.CallbackQuery) (any, error) {
			// сбой (решение не принято) — ошибкой: основная служба повторит
			if err := core.HandleCallback(ctx, s, &q); err != nil {
				return nil, err
			}
			return map[string]bool{"ok": true}, nil
		})},
		"self": {local: true, fn: withSettings(func(ctx context.Context, s *config.Settings, _ struct{}) (any, error) {
			var me Self
			err := tgc.Run(ctx, s, tgc.Opts{}, func(ctx context.Context, c *tgc.Conn) error {
				u, err := c.Self(ctx)
				if err != nil {
					return err
				}
				c.Peers.Save()
				me = Self{ID: u.ID, FirstName: u.FirstName, LastName: u.LastName, Username: u.Username}
				return nil
			})
			return me, err
		})},
		"upstream_cards": {local: true, fn: withSettings(func(ctx context.Context, s *config.Settings, _ struct{}) (any, error) {
			return core.PinnedUpstream(s)
		})},
		"upstream_ack": {local: true, fn: withSettings(func(ctx context.Context, s *config.Settings, a UpstreamAckArgs) (any, error) {
			return core.AckUpstream(ctx, s, a.Source, a.Note)
		})},
		"upstream_escalate": {local: true, fn: withSettings(func(ctx context.Context, s *config.Settings, a UpstreamAckArgs) (any, error) {
			return core.EscalateUpstream(ctx, s, a.Source, a.Note)
		})},
		// сбой у источника, замеченный службой профиля (WhatsApp отверг клиент)
		"upstream_incident": {local: true, fn: withSettings(core.ReportIncident)},
		"max_status": {local: true, fn: func(ctx context.Context, _ json.RawMessage) (any, error) {
			return core.MaxState(ctx)
		}},
		"max_inspect": {local: true, fn: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var a MaxInspectArgs
			if err := json.Unmarshal(raw, &a); err != nil {
				return nil, err
			}
			return core.MaxInspect(ctx, a.ChatID, a.Limit)
		}},
		"wa_status": {local: true, fn: func(ctx context.Context, _ json.RawMessage) (any, error) {
			return core.WAState(ctx)
		}},
		// вход в WhatsApp — в самой службе (tg wa login показывает QR или код)
		"wa_login": {local: true, fn: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var a WALoginArgs
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &a); err != nil {
					return nil, err
				}
			}
			return core.WALoginStart(ctx, a.Phone, a.Force)
		}},
		"wa_login_state": {local: true, fn: func(ctx context.Context, _ json.RawMessage) (any, error) {
			return core.WALoginState(), nil
		}},
		// токен бота из ответа BotFather — только трубой в настройки (tg bot-token)
		"bot_token": {local: true, fn: withSettings(func(ctx context.Context, s *config.Settings, a BotTokenArgs) (any, error) {
			tok, id, err := core.LastBotToken(ctx, s, a.Chat, a.Limit)
			return BotToken{Token: tok, MessageID: id}, err
		})},
		"dialogs": {local: true, fn: withSettings(func(ctx context.Context, s *config.Settings, a LimitArgs) (any, error) {
			if rows, ok, err := core.NetworkDialogs(ctx, s); ok {
				return rows, err
			}
			var rows []tgc.DialogRow
			err := tgc.Run(ctx, s, tgc.Opts{}, func(ctx context.Context, c *tgc.Conn) error {
				var err error
				rows, err = c.ListDialogs(ctx, a.Limit)
				return err
			})
			return rows, err
		})},
		"approve_send": {local: true, fn: withSettings(func(ctx context.Context, s *config.Settings, a DraftArgs) (any, error) {
			summary, err := core.ApproveAndSend(ctx, s, a.ID, a.By)
			return map[string]string{"summary": summary}, err
		})},
		"poll": {local: true, fn: withSettings(func(ctx context.Context, s *config.Settings, _ struct{}) (any, error) {
			return core.PollOnce(ctx, s)
		})},
		"check": {local: true, fn: withSettings(func(ctx context.Context, s *config.Settings, _ struct{}) (any, error) {
			return check(ctx, s), nil
		})},
		"status": {fn: func(ctx context.Context, _ json.RawMessage) (any, error) {
			connected, authorized := tgc.ServiceAuthorized()
			return Status{Build: config.Build, PID: os.Getpid(), Started: started, Connected: connected,
				Authorized: authorized, Buttons: buttonsActive.Load(), MCPHTTP: HTTPAddr()}, nil
		}},
		"login_begin": {fn: withSettings(func(ctx context.Context, s *config.Settings, a ValueArgs) (any, error) {
			phone := a.Value
			if phone == "" {
				phone = s.Phone
			}
			if phone == "" {
				return nil, &core.Bad{Msg: "нужен номер телефона"}
			}
			return tgc.ServiceLoginBegin(ctx, phone)
		})},
		"login_answer": {fn: withSettings(func(ctx context.Context, s *config.Settings, a ValueArgs) (any, error) {
			step, err := tgc.ServiceLoginAnswer(ctx, a.Value)
			if err == nil && step.Stage == "done" {
				_ = audit.Log(s.AuditPath(), "login", "user", step.User)
			}
			return step, err
		})},
		"logout": {fn: withSettings(func(ctx context.Context, s *config.Settings, _ struct{}) (any, error) {
			if err := tgc.ServiceLogout(ctx); err != nil {
				return nil, err
			}
			_ = audit.Log(s.AuditPath(), "logout")
			return map[string]bool{"ok": true}, nil
		})},
	}
}

// helloOthers — передать адрес сессии службам остальных аккаунтов (без
// запуска процессов: нет службы — нет и её подписок в работе).
func helloOthers(a inbox.Addr) {
	if !config.Multi() {
		return
	}
	for _, acct := range config.Accounts() {
		if config.IsOwnAccount(acct) {
			continue
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = accounts.Service(ctx, acct, "hello_peer", a, nil)
		}()
	}
}

func check(ctx context.Context, s *config.Settings) Check {
	var out Check
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if !s.IsTelegram() { // MAX, WhatsApp: вход — у клиента своей сети в службе
		name, err := core.NetworkAccount(ctx, s)
		var bad *core.Bad
		switch {
		case err == nil:
			out.Session, out.User = "ok", &Self{FirstName: name}
		case errors.As(err, &bad):
			out.Session = "not_logged_in"
		default:
			out.Session, out.SessionError = "error", err.Error()
		}
		if s.BotReady() {
			if name, err := bot.Me(ctx, s); err == nil {
				out.Bot = "@" + name
			} else {
				out.BotError = err.Error()
			}
		}
		return out
	}
	err := tgc.Run(ctx, s, tgc.Opts{Wait: 20 * time.Second}, func(ctx context.Context, c *tgc.Conn) error {
		u, err := c.Self(ctx)
		if err != nil {
			return err
		}
		c.Peers.Save()
		out.User = &Self{ID: u.ID, FirstName: u.FirstName, LastName: u.LastName, Username: u.Username}
		return nil
	})
	var nl *tgc.NotLoggedIn
	switch {
	case err == nil:
		out.Session = "ok"
	case errors.As(err, &nl):
		out.Session = "not_logged_in"
	default:
		out.Session, out.SessionError = "error", err.Error()
	}
	if s.BotReady() {
		if name, err := bot.Me(ctx, s); err == nil {
			out.Bot = "@" + name
		} else {
			out.BotError = err.Error()
		}
	}
	out.ClockOffset = tgc.ClockOffset(s).Seconds()
	return out
}

func handlers() map[string]svc.Handler {
	out := map[string]svc.Handler{}
	for name, o := range ops {
		out[name] = o.fn
	}
	return out
}

// ── вызов ────────────────────────────────────────────────────────────────

// Do — выполнить операцию в службе, а если её нет — на месте (если операция
// это позволяет). Ошибки возвращаются тех же типов, что и на месте.
func Do(ctx context.Context, name string, args, out any) error {
	_, err := DoBuild(ctx, name, args, out)
	return err
}

// DoBuild — то же, плюс сборка службы ("" — выполнено на месте).
func DoBuild(ctx context.Context, name string, args, out any) (string, error) {
	build, err := svc.Call(ctx, name, args, out)
	if !errors.Is(err, svc.Unavailable) {
		return build, typed(err)
	}
	o, ok := ops[name]
	if !ok || !o.local {
		return "", svc.Unavailable
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return "", err
	}
	if name == "tool" {
		if ta, derr := decode[ToolArgs](raw); derr == nil && ta.Name == "tg_list_subscriptions" {
			// Строго read-only: при остановленной службе не открывать и не мигрировать state.db локально.
			return "", &core.Bad{Msg: "Служба tg-agent не запущена — подписки сейчас недоступны."}
		}
	}
	res, err := o.fn(ctx, raw)
	if err != nil {
		return "", err
	}
	if out != nil {
		// через JSON — те же типы, что и из службы
		b, err := json.Marshal(res)
		if err != nil {
			return "", err
		}
		return "", json.Unmarshal(b, out)
	}
	return "", nil
}

// Up — запущена ли служба.
func Up(ctx context.Context) bool { return svc.Up(ctx) }

// typed — ошибка из службы в тех же типах, что и на месте.
func typed(err error) error {
	var e *svc.Error
	if !errors.As(err, &e) {
		return err
	}
	switch e.Kind {
	case "not_logged_in":
		return &tgc.NotLoggedIn{Msg: e.Message}
	case "denied":
		return &core.Denied{Msg: e.Message}
	case "bad_request", "not_found":
		return &core.Bad{Msg: e.Message}
	case "SessionBusy":
		return &lock.Busy{Msg: e.Message}
	case "config":
		return &config.Error{Msg: e.Message}
	}
	return err
}

// ToolResult — результат инструмента, как его отдаёт служба.
type ToolResult = mcp.CallToolResult
