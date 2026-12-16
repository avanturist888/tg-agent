package core

// Вызовы агентов из контейнеров (MCP по HTTP, mcpserver/http.go): у них
// s.Agent != nil, а белый список в s уже урезан до чатов агента
// (config.Settings.Restrict) — остальных чатов для них не существует.
// Файловая система шлюза агенту не видна, поэтому вложения с диска и
// скачивание на диск шлюза ему не даются.

import (
	"context"
	"strings"

	"tgagent/internal/audit"
	"tgagent/internal/config"
	"tgagent/internal/outbox"
	"tgagent/internal/t3"
)

var projectOfSession = t3.ProjectOf

// CallerProject — путь проекта (workspace_root) подтверждённого треда T3,
// от которого пришёл вызов. "" — сессия не опознана, не из T3 или тред закрыт
// (fail-closed для чатов с ограничением projects).
func CallerProject(ctx context.Context) string {
	a := AgentOf(ctx)
	if a == nil || a.Session == "" {
		return ""
	}
	proj, err := projectOfSession(ctx, a.Session)
	if err != nil {
		return ""
	}
	return proj
}

// logEvent — запись в аудит; у агента из контейнера — с его именем.
func logEvent(s *config.Settings, action string, kv ...any) {
	if name := s.AgentName(); name != "" {
		kv = append(kv, "agent", name)
	}
	_ = audit.Log(s.AuditPath(), action, kv...)
}

// visibleDraft — черновик чужого чата агенту из контейнера или чужому проекту не виден вовсе.
func visibleDraft(s *config.Settings, d *outbox.Draft) error {
	// ответы агента разбора незнакомым — не дело остальных агентов: текст
	// написан под влиянием чужих сообщений. Решает автор, а не имя чата:
	// «triage-<id>» может оказаться и alias белого списка
	if strings.HasPrefix(d.Origin, triageOrigin) {
		return &outbox.NotFound{ID: d.ID}
	}
	if s.Agent != nil {
		if _, ok := s.Chats[d.Chat]; ok {
			return nil
		}
		return &outbox.NotFound{ID: d.ID}
	}
	if _, hidden := s.HiddenChats[d.Chat]; hidden {
		return &outbox.NotFound{ID: d.ID}
	}
	return nil
}

// draftOrigin — кто создал черновик: на карточке видно имя агента из контейнера.
func draftOrigin(s *config.Settings) string {
	if s.Agent.IsTriage() {
		return triageOrigin + s.AgentName()
	}
	if name := s.AgentName(); name != "" {
		return "agent:" + name
	}
	return ""
}

const (
	remoteNoFiles = "files недоступны агенту из контейнера: пути указывают на диск шлюза, " +
		"а не на твой. Отправь текст без файлов или попроси владельца приложить файл самому."
	remoteNoDownload = "tg_download_file недоступен агенту из контейнера: файл лёг бы на диск шлюза, " +
		"а не к тебе. Картинки смотри через tg_view_media, голосовые — через tg_transcribe."
)
