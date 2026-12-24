// Package inbox — уведомление в сессию Claude Code через её входящий канал.
//
// У каждой сессии Claude Code (и у той, что запускает T3 Code через Agent
// SDK) есть входящий канал для сообщений от других сессий: named pipe на
// Windows, unix-сокет на остальных системах. Адрес и токен сессия отдаёт
// своим дочерним процессам в CLAUDE_CODE_MESSAGING_SOCKET и
// CLAUDE_CODE_MESSAGING_TOKEN. Сообщение с этим токеном Claude Code считает
// пришедшим от своего же потомка и доставляет всегда; если сессия простаивает,
// оно начинает новый ход. См.
// https://code.claude.com/docs/en/cross-session-messaging («The session's inbox socket»).
//
// Протокол: строки JSON. Первая — {"type":"auth","token":...} (на Windows
// обязательна), дальше — сообщения. Строку надо прислать в течение 30 с после
// подключения, поэтому соединение открываем, когда текст уже готов.
package inbox

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"
	"time"

	"tgagent/internal/dpapi"
)

// ErrNoSocket — у сессии нет входящего канала (тред Codex).
var ErrNoSocket = errors.New("inbox: у сессии нет входящего канала")

// Addr — входящий канал сессии Claude Code.
type Addr struct {
	Session string `json:"session,omitempty"` // CLAUDE_CODE_SESSION_ID: не меняется при возобновлении
	Socket  string `json:"socket"`
	Token   string `json:"token"`
	// Kind — "codex": тред Codex в T3. Входящего канала у него нет (Codex —
	// один общий процесс на все треды, переменных сессии у его MCP нет), а
	// Session — номер его треда из _meta вызова; будят его только через T3.
	Kind string `json:"kind,omitempty"`
}

// addrJSON — Addr на диске и в трубе службы.
type addrJSON struct {
	Session string `json:"session,omitempty"`
	Socket  string `json:"socket"`
	Token   string `json:"token"`
	Kind    string `json:"kind,omitempty"`
}

// MarshalJSON — токен канала (им можно писать в живую сессию) только
// зашифрованным DPAPI: подписки и запросы доступа лежат в data/state.db, а
// в ней секретов нет. Не зашифровался — без токена: разбудить такую сессию
// можно будет только через T3, а не через её канал.
func (a Addr) MarshalJSON() ([]byte, error) {
	tok, err := dpapi.Seal(a.Token)
	if err != nil {
		tok = ""
	}
	return json.Marshal(addrJSON{Session: a.Session, Socket: a.Socket, Token: tok, Kind: a.Kind})
}

// UnmarshalJSON принимает и зашифрованный токен, и открытый (запись до
// шифрования, прослойка старой сборки).
func (a *Addr) UnmarshalJSON(b []byte) error {
	var j addrJSON
	if err := json.Unmarshal(b, &j); err != nil {
		return err
	}
	tok, err := dpapi.Open(j.Token)
	if err != nil {
		tok = "" // зашифровано не нами (другой пользователь или компьютер)
	}
	*a = Addr{Session: j.Session, Socket: j.Socket, Token: tok, Kind: j.Kind}
	return nil
}

// Codex — тред Codex: будить только через T3 Code.
func (a Addr) Codex() bool { return a.Kind == KindCodex }

const KindCodex = "codex"

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// FromMeta — кандидаты треда из _meta вызова инструмента, в порядке
// приоритета: Codex кладёт threadId (thread_id, в том числе внутри JSON-строки
// x-codex-turn-metadata), Antigravity — antigravity.google/conversation_id
// (это nativeId треда T3), у подагента запасной antigravity.google/
// root_conversation_id. Пусто — ни того, ни другого.
func FromMeta(meta map[string]any) []*Addr {
	if len(meta) == 0 {
		return nil
	}
	var found []string
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for _, k := range []string{
				"threadId",
				"thread_id",
				"antigravity.google/conversation_id",
				"antigravity.google/root_conversation_id",
			} {
				if s, ok := x[k].(string); ok && uuidRe.MatchString(s) {
					found = append(found, s)
				}
			}
			for _, val := range x {
				walk(val)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		case string:
			if t := strings.TrimSpace(x); strings.HasPrefix(t, "{") {
				var m any
				if json.Unmarshal([]byte(t), &m) == nil {
					walk(m)
				}
			}
		}
	}
	walk(meta)
	var out []*Addr
	seen := map[string]bool{}
	for _, s := range found {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, &Addr{Session: s, Kind: KindCodex})
	}
	return out
}

// Antigravity — в _meta есть ключ беседы Antigravity (для подсказки ошибки,
// когда тред не признан).
func Antigravity(meta map[string]any) bool {
	for _, k := range []string{"antigravity.google/conversation_id", "antigravity.google/root_conversation_id"} {
		if s, ok := meta[k].(string); ok && s != "" {
			return true
		}
	}
	return false
}

// FromEnv — канал сессии, потомком которой запущен этот процесс (nil — нет).
func FromEnv() *Addr {
	a := &Addr{
		Session: os.Getenv("CLAUDE_CODE_SESSION_ID"),
		Socket:  os.Getenv("CLAUDE_CODE_MESSAGING_SOCKET"),
		Token:   os.Getenv("CLAUDE_CODE_MESSAGING_TOKEN"),
	}
	if a.Socket == "" || a.Token == "" {
		return nil
	}
	return a
}

// MetaFromEnv — _meta с id треда из окружения провайдера (Antigravity, Codex)
// для CLI-вызовов (tg tool-call), когда у процесса нет канала Claude Code.
// Сами значения служба всё равно проверяет по базе T3 (core.AgentFromMeta).
func MetaFromEnv() map[string]any {
	meta := map[string]any{}
	if v := strings.TrimSpace(os.Getenv("ANTIGRAVITY_CONVERSATION_ID")); v != "" {
		meta["antigravity.google/conversation_id"] = v
	}
	if v := strings.TrimSpace(os.Getenv("ANTIGRAVITY_ROOT_CONVERSATION_ID")); v != "" {
		meta["antigravity.google/root_conversation_id"] = v
	}
	if v := strings.TrimSpace(os.Getenv("CODEX_THREAD_ID")); v != "" {
		meta["thread_id"] = v
	}
	if len(meta) == 0 {
		return nil
	}
	return meta
}

// Key — чья это сессия: id сессии, а у старых Claude Code без него — сам канал.
func (a Addr) Key() string {
	if a.Session != "" {
		return a.Session
	}
	return "socket:" + a.Socket
}

// Send — доставить сообщение в сессию. from — подпись отправителя.
func Send(ctx context.Context, a Addr, from, text string) error {
	if a.Socket == "" {
		return ErrNoSocket
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := dial(ctx, a.Socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	var buf []byte
	for _, v := range []any{
		map[string]string{"type": "auth", "token": a.Token},
		map[string]any{"type": "user", "from": from, "priority": "next",
			"message": map[string]string{"role": "user", "content": text}},
	} {
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		buf = append(append(buf, raw...), '\n')
	}
	_, err = conn.Write(buf)
	return err
}
