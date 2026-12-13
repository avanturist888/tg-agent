package t3

// Протокол оркестрации 2 (T3 Code с 16.10.2026). HTTP API в нём только
// читает; команды идут по WebSocket /ws как RPC Effect: каждое сообщение —
// JSON {"_tag":"Request","id","tag","payload","headers"}, ответ —
// {"_tag":"Exit","requestId","exit":{"_tag":"Success"|"Failure",…}}.
// Подключение: одноразовый тикет POST /api/auth/websocket-ticket (тем же
// токеном) → /ws?orchestrationProtocol=2&wsTicket=….
//
// Сообщение в тред — команда message.dispatch:
//   - если у треда нет открытых ask_question/approval (по statev2.sqlite) —
//     шлём deliveryIntent "auto": при простое начинает ход, в идущий ход
//     доставляет сразу (steer_active);
//   - если открыт ask_question/approval (или statev2.sqlite недоступна) —
//     шлём dispatchMode "queue_after_active" без deliveryIntent, чтобы не
//     сбивать вопрос и не вешать Antigravity.
//
// База десктопа — statev2.sqlite. Сессия Claude у треда —
// orchestration_v2_projection_provider_threads.payload_json
// $.nativeThreadRef.nativeId; сессии до переезда на v2 остались в
// provider_session_runtime (тред у них тот же).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coder/websocket"
)

const protocolV2 = 2

// ThreadOf — тред T3, в котором живёт сессия Claude Code (по базе десктопа,
// без запросов к серверу). NoThread — сессия не из T3, тред удалён или в архиве.
func ThreadOf(ctx context.Context, session string) (string, error) {
	h := home()
	if p := filepath.Join(h, "userdata", "statev2.sqlite"); exists(p) {
		return threadV2(ctx, p, session)
	}
	if p := filepath.Join(h, "userdata", "state.sqlite"); exists(p) {
		return threadV1(ctx, p, session)
	}
	return "", Unavailable
}

// CurrentSession — сессия Claude, в которой тред работает сейчас (последняя
// из его сессий). "" — не известна.
func CurrentSession(ctx context.Context, thread string) string {
	p := filepath.Join(home(), "userdata", "statev2.sqlite")
	if !exists(p) {
		return ""
	}
	db, err := openRO(p)
	if err != nil {
		return ""
	}
	defer db.Close()
	var native sql.NullString
	_ = db.QueryRowContext(ctx, `SELECT json_extract(payload_json, '$.nativeThreadRef.nativeId')
		FROM orchestration_v2_projection_provider_threads
		WHERE thread_id = ? AND owner_node_id IS NULL ORDER BY updated_at DESC LIMIT 1`, thread).Scan(&native)
	return native.String
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func openRO(path string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro&_pragma=busy_timeout(3000)")
}

func threadV1(ctx context.Context, path, session string) (string, error) {
	db, err := openRO(path)
	if err != nil {
		return "", err
	}
	defer db.Close()
	var thread string
	err = db.QueryRowContext(ctx, `SELECT thread_id FROM provider_session_runtime
		WHERE json_extract(resume_cursor_json, '$.resume') = ? ORDER BY last_seen_at DESC LIMIT 1`, session).Scan(&thread)
	if errors.Is(err, sql.ErrNoRows) {
		return "", NoThread
	}
	if err != nil {
		return "", fmt.Errorf("база T3: %w", err)
	}
	return thread, nil
}

func threadV2(ctx context.Context, path, session string) (string, error) {
	info, err := infoV2(ctx, path, session)
	if err != nil {
		return "", err
	}
	if info.Closed {
		return "", NoThread // владелец тред закрыл — не тревожим
	}
	return info.ID, nil
}

// SessionThread — тред T3 сессии: id, заголовок, путь проекта, закрыт ли (архив, удалён).
type SessionThread struct {
	ID, Title, Project string
	Closed             bool
}

// ProjectOf — путь проекта (workspace_root) открытого треда T3 для сессии.
// NoThread — сессия не из T3, тред удалён или в архиве.
func ProjectOf(ctx context.Context, session string) (string, error) {
	info, err := ThreadInfo(ctx, session)
	if err != nil {
		return "", err
	}
	if info.Closed {
		return "", NoThread
	}
	return info.Project, nil
}

// ThreadInfo — тред сессии вместе с закрытыми (ThreadOf их не отдаёт).
// NoThread — сессия не из T3. Заголовок есть только на протоколе 2.
func ThreadInfo(ctx context.Context, session string) (SessionThread, error) {
	h := home()
	if p := filepath.Join(h, "userdata", "statev2.sqlite"); exists(p) {
		return infoV2(ctx, p, session)
	}
	if p := filepath.Join(h, "userdata", "state.sqlite"); exists(p) {
		id, err := threadV1(ctx, p, session)
		return SessionThread{ID: id}, err
	}
	return SessionThread{}, Unavailable
}

func infoV2(ctx context.Context, path, session string) (SessionThread, error) {
	db, err := openRO(path)
	if err != nil {
		return SessionThread{}, err
	}
	defer db.Close()
	var thread string
	err = db.QueryRowContext(ctx, `SELECT thread_id FROM orchestration_v2_projection_provider_threads
		WHERE json_extract(payload_json, '$.nativeThreadRef.nativeId') = ? AND thread_id IS NOT NULL
		ORDER BY updated_at DESC LIMIT 1`, session).Scan(&thread)
	if errors.Is(err, sql.ErrNoRows) {
		// сессия старше переезда на v2
		err = db.QueryRowContext(ctx, `SELECT thread_id FROM provider_session_runtime
			WHERE json_extract(resume_cursor_json, '$.resume') = ? ORDER BY last_seen_at DESC LIMIT 1`, session).Scan(&thread)
		if err != nil && strings.Contains(err.Error(), "no such table") {
			err = sql.ErrNoRows
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return SessionThread{}, NoThread
	}
	if err != nil {
		return SessionThread{}, fmt.Errorf("база T3: %w", err)
	}
	var title, archived, deleted, project sql.NullString
	err = db.QueryRowContext(ctx, `SELECT t.title, t.archived_at, t.deleted_at, p.workspace_root
		FROM orchestration_v2_projection_threads t
		LEFT JOIN projection_projects p ON p.project_id = t.project_id AND p.deleted_at IS NULL
		WHERE t.thread_id = ?`, thread).Scan(&title, &archived, &deleted, &project)
	if err != nil && (strings.Contains(err.Error(), "no such table") || strings.Contains(err.Error(), "no such column")) {
		err = db.QueryRowContext(ctx, `SELECT title, archived_at, deleted_at FROM orchestration_v2_projection_threads
			WHERE thread_id = ?`, thread).Scan(&title, &archived, &deleted)
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return SessionThread{}, NoThread
	case err != nil:
		return SessionThread{}, fmt.Errorf("база T3: %w", err)
	}
	return SessionThread{ID: thread, Title: title.String, Project: project.String, Closed: archived.Valid || deleted.Valid}, nil
}

// threadDispatchStateV2 — проверка, что тред есть в базе v2 и не в архиве/удалён,
// и ждёт ли он прямо сейчас ответа владельца (ask_question / approval).
// Обычный message.dispatch в T3 может принять команду для архивного треда,
// а deliveryIntent "auto" при открытом ask_question/approval вешает Antigravity.
func threadDispatchStateV2(ctx context.Context, path, thread string) (pendingInput bool, err error) {
	db, err := openRO(path)
	if err != nil {
		return true, err
	}
	defer db.Close()
	var archived, deleted sql.NullString
	err = db.QueryRowContext(ctx, `SELECT archived_at, deleted_at FROM orchestration_v2_projection_threads
		WHERE thread_id = ?`, thread).Scan(&archived, &deleted)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, NoThread
	case err != nil:
		return true, fmt.Errorf("база T3: %w", err)
	case archived.Valid || deleted.Valid:
		return false, NoThread
	}

	var one int
	err = db.QueryRowContext(ctx, `SELECT 1 FROM orchestration_v2_projection_runtime_requests
		WHERE thread_id = ? AND status = 'pending' AND resolved_at IS NULL LIMIT 1`, thread).Scan(&one)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, sql.ErrNoRows):
		// Таблица v2 есть и актуальна: открытых runtime_requests нет — не
		// смотрим на устаревшие счётчики старой таблицы projection_threads.
		return false, nil
	case !strings.Contains(err.Error(), "no such table"):
		return true, nil // не смогли проверить — безопасно ставим в очередь
	}

	// Запасной путь только если таблицы v2 ещё нет: проверяем projection_threads.
	var approvals, inputs int
	err = db.QueryRowContext(ctx, `SELECT pending_approval_count, pending_user_input_count
		FROM projection_threads WHERE thread_id = ?`, thread).Scan(&approvals, &inputs)
	switch {
	case err == nil:
		return approvals > 0 || inputs > 0, nil
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	default:
		// Обе таблицы отсутствуют или не читаются: отсутствие pending не подтверждено —
		// безопасно ставим в очередь.
		return true, nil
	}
}

// sendV2 — сообщение text в тред: при queueOnly=false шлёт deliveryIntent "auto"
// (доставляет сразу в текущий ход или начинает новый), при queueOnly=true —
// queue_after_active без deliveryIntent (не прерывает открытый ask_question/approval).
func (e *Env) sendV2(ctx context.Context, thread, text string, queueOnly bool) error {
	cmd := map[string]any{
		"type":           "message.dispatch",
		"createdBy":      "user", // сервер всё равно ставит user
		"creationSource": "server",
		"commandId":      randomID(),
		"threadId":       thread,
		"messageId":      randomID(),
		"text":           text,
		"attachments":    []any{},
	}
	if queueOnly {
		cmd["dispatchMode"] = map[string]string{"type": "queue_after_active"}
	} else {
		cmd["deliveryIntent"] = "auto"
		cmd["dispatchMode"] = map[string]string{"type": "start_immediately"}
	}
	return e.dispatchV2(ctx, cmd)
}

// dispatchV2 — команда оркестрации по WebSocket. ThreadGone — треда нет.
func (e *Env) dispatchV2(ctx context.Context, cmd map[string]any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var tk struct {
		Ticket string `json:"ticket"`
	}
	if err := e.api(ctx, http.MethodPost, "/api/auth/websocket-ticket", nil, &tk); err != nil {
		return fmt.Errorf("тикет WebSocket T3: %w", err)
	}
	if tk.Ticket == "" {
		return errors.New("T3 не выдал тикет WebSocket")
	}
	u, err := url.Parse(strings.TrimRight(e.Origin, "/") + "/ws")
	if err != nil {
		return err
	}
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.RawQuery = url.Values{"orchestrationProtocol": {fmt.Sprint(protocolV2)}, "wsTicket": {tk.Ticket}}.Encode()
	conn, _, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{HTTPClient: client})
	if err != nil {
		return fmt.Errorf("WebSocket T3: %w", err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(16 << 20)
	req, err := json.Marshal(map[string]any{"_tag": "Request", "id": "1",
		"tag": "orchestration.dispatchCommand", "payload": cmd, "headers": []any{}})
	if err != nil {
		return err
	}
	if err := conn.Write(ctx, websocket.MessageText, req); err != nil {
		return fmt.Errorf("WebSocket T3: %w", err)
	}
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			return fmt.Errorf("WebSocket T3: %w", err)
		}
		for _, m := range rpcMessages(raw) {
			switch {
			case m.Tag == "Exit" && m.RequestID == "1":
				conn.Close(websocket.StatusNormalClosure, "")
				return exitError(m.Exit)
			case m.Tag == "Defect":
				return fmt.Errorf("T3: сбой RPC: %s", tail(string(m.Defect), 300))
			case m.Tag == "Ping":
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"_tag":"Pong"}`))
			}
		}
	}
}

type rpcMessage struct {
	Tag       string          `json:"_tag"`
	RequestID string          `json:"requestId"`
	Exit      json.RawMessage `json:"exit"`
	Defect    json.RawMessage `json:"defect"`
}

// rpcMessages — кадр RPC: одно сообщение или массив.
func rpcMessages(raw []byte) []rpcMessage {
	var many []rpcMessage
	if json.Unmarshal(raw, &many) == nil {
		return many
	}
	var one rpcMessage
	if json.Unmarshal(raw, &one) == nil {
		return []rpcMessage{one}
	}
	return nil
}

// exitError — nil для Success, иначе текст отказа (ThreadGone — нет треда).
func exitError(raw json.RawMessage) error {
	var exit struct {
		Tag   string `json:"_tag"`
		Cause []struct {
			Tag    string          `json:"_tag"`
			Error  json.RawMessage `json:"error"`
			Defect json.RawMessage `json:"defect"`
		} `json:"cause"`
	}
	if err := json.Unmarshal(raw, &exit); err != nil {
		return fmt.Errorf("T3: непонятный ответ RPC: %s", tail(string(raw), 300))
	}
	if exit.Tag == "Success" {
		return nil
	}
	if strings.Contains(string(raw), "ProjectionStoreThreadNotFoundError") {
		return ThreadGone
	}
	for _, c := range exit.Cause {
		var e struct {
			Message string `json:"message"`
		}
		if c.Tag == "Fail" && json.Unmarshal(c.Error, &e) == nil && e.Message != "" {
			return fmt.Errorf("T3 отклонил команду: %s", e.Message)
		}
		if c.Tag == "Die" && len(c.Defect) > 0 {
			return fmt.Errorf("T3 отклонил команду: %s", tail(string(c.Defect), 300))
		}
	}
	return fmt.Errorf("T3 отклонил команду: %s", tail(string(raw), 300))
}
