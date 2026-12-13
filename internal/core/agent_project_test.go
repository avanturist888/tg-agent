package core

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"tgagent/internal/config"
	"tgagent/internal/inbox"
	"tgagent/internal/outbox"
	"tgagent/internal/t3"
)

func TestCallerProject(t *testing.T) {
	old := projectOfSession
	t.Cleanup(func() { projectOfSession = old })

	projectOfSession = func(_ context.Context, session string) (string, error) {
		switch session {
		case "sess-life":
			return `C:\Users\vasis\projects_hobby\life`, nil
		case "sess-err":
			return "", errors.New("no thread")
		default:
			return "", nil
		}
	}

	// Без сессии — fail-closed "".
	if got := CallerProject(context.Background()); got != "" {
		t.Fatalf("без сессии ожидалось пусто, получено %q", got)
	}
	// Подтверждённая сессия — путь проекта.
	ctx := WithAgent(context.Background(), &inbox.Addr{Session: "sess-life"})
	if got := CallerProject(ctx); got != `C:\Users\vasis\projects_hobby\life` {
		t.Fatalf("ожидался путь life, получено %q", got)
	}
	// Ошибка базы T3 — fail-closed "".
	ctxErr := WithAgent(context.Background(), &inbox.Addr{Session: "sess-err"})
	if got := CallerProject(ctxErr); got != "" {
		t.Fatalf("при ошибке ожидалось пусто, получено %q", got)
	}
}

func TestProjectScopedDraftsAccessAndSubs(t *testing.T) {
	s := watchEnv(t)
	s.Chats = map[string]config.ChatRule{
		"general": {Alias: "general", Peer: int64(100), Read: true, Send: true},
		"otp":     {Alias: "otp", Peer: int64(299060099), Read: true, Send: true, Projects: []string{"C:/life"}},
		"secret":  {Alias: "secret", Peer: "@secret_bot", Read: true, Projects: []string{"C:/life"}},
	}
	s.ChatOrder = []string{"general", "otp", "secret"}

	// 1. Черновик в закрытом чате скрыт от чужого проекта и не отменяется им.
	d, err := outbox.New(s.DataDir()).Create(outbox.CreateOpts{Chat: "otp", Text: "код", TTLMin: 60})
	if err != nil {
		t.Fatal(err)
	}
	other := s.RestrictProject("C:/other")
	if err := visibleDraft(other, d); err == nil {
		t.Fatal("чужой проект не должен видеть черновик закрытого чата")
	}
	if _, err := CancelDraft(context.Background(), other, d.ID, "agent"); err == nil {
		t.Fatal("чужой проект не должен отменять черновик закрытого чата")
	}
	own := s.RestrictProject("C:/life")
	if err := visibleDraft(own, d); err != nil {
		t.Fatalf("свой проект должен видеть черновик: %v", err)
	}

	// 2. grantAccess не трогает и не дублирует чат с projects (ни по id, ни по @username).
	if _, err := grantAccess(s, &accessRequest{Peer: 299060099, Title: "OTP"}, true, true, false); err == nil {
		t.Fatal("grantAccess должен отказывать для чата с projects по id")
	}
	if _, err := grantAccess(s, &accessRequest{Peer: 555, Username: "secret_bot", Title: "Secret"}, true, false, false); err == nil {
		t.Fatal("grantAccess должен отказывать для чата с projects по username")
	}

	// 3. pruneProjectSubs:
	// - временная ошибка T3 (t3.Unavailable) скрывает чат только в памяти, не удаляя из state.db;
	// - при восстановлении базы законная подписка снова активна;
	// - чужой проект и t3.NoThread снимаются из state.db с записью agent_subscription_dropped.
	old := projectOfSession
	t.Cleanup(func() { projectOfSession = old })
	transient := true
	projectOfSession = func(_ context.Context, session string) (string, error) {
		switch session {
		case "s-life":
			if transient {
				return "", t3.Unavailable
			}
			return "C:/life", nil
		case "s-other":
			return "C:/other", nil
		case "s-gone":
			return "", t3.NoThread
		default:
			return "", nil
		}
	}
	if err := editSubs(s, func(m map[string]*subscription) bool {
		m["s-life"] = &subscription{Chats: map[string]int{"otp": 1, "general": 1}}
		m["s-other"] = &subscription{Chats: map[string]int{"otp": 1, "general": 1}}
		m["s-gone"] = &subscription{Chats: map[string]int{"otp": 1}}
		return true
	}); err != nil {
		t.Fatal(err)
	}

	// Первый проход с временным сбоем T3: s-life скрыт в памяти, но не удалён из state.db.
	subs := loadSubs(s)
	pruneProjectSubs(context.Background(), s, subs)
	if _, ok := subs["s-life"].Chats["otp"]; ok {
		t.Fatal("при временном сбое T3 чат otp должен быть скрыт в памяти (fail-closed)")
	}
	if _, ok := subs["s-other"].Chats["otp"]; ok {
		t.Fatal("подписка чужого проекта на otp должна быть снята в памяти")
	}
	if _, ok := subs["s-other"].Chats["general"]; !ok {
		t.Fatal("подписка чужого проекта на general должна остаться")
	}
	if _, ok := subs["s-gone"]; ok {
		t.Fatal("подписка закрытого треда (NoThread) должна быть снята целиком")
	}

	// Второй проход после восстановления базы T3: подписка s-life на otp сохранилась и активна.
	transient = false
	reloaded := loadSubs(s)
	if _, ok := reloaded["s-life"].Chats["otp"]; !ok {
		t.Fatal("временный сбой T3 не должен был удалить подписку s-life из state.db")
	}
	if _, ok := reloaded["s-other"].Chats["otp"]; ok {
		t.Fatal("подписка чужого проекта на otp должна быть снята в state.db")
	}
	if _, ok := reloaded["s-gone"]; ok {
		t.Fatal("подписка s-gone (NoThread) должна быть снята в state.db")
	}
	pruneProjectSubs(context.Background(), s, reloaded)
	if _, ok := reloaded["s-life"].Chats["otp"]; !ok {
		t.Fatal("после восстановления T3 подписка s-life на otp должна остаться активной")
	}

	auditBytes, err := os.ReadFile(s.AuditPath())
	if err != nil {
		t.Fatalf("не удалось прочитать аудит: %v", err)
	}
	if got := strings.Count(string(auditBytes), `"action":"agent_subscription_dropped"`); got != 2 {
		t.Fatalf("ожидалось 2 записи agent_subscription_dropped (s-other и s-gone), получено %d:\n%s", got, auditBytes)
	}
}
