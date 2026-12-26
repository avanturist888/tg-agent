package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tgagent/internal/config"
	"tgagent/internal/inbox"
)

func TestSlug(t *testing.T) {
	cases := map[[2]string]string{
		{"Классный праздник ИИ", "group"}: "klassnyy-prazdnik-ii-chat",
		{"Мария Шора", "user"}:            "mariya-shora",
		{"News & Updates!", "channel"}:    "news-updates-channel",
		{"🔥🔥", "user"}:                    "chat",
	}
	for in, want := range cases {
		if got := slug(in[0], in[1]); got != want {
			t.Errorf("slug(%q) = %q, ждали %q", in[0], got, want)
		}
	}
	s := &config.Settings{Chats: map[string]config.ChatRule{"mariya-shora": {}, "Mariya-Shora-2": {}}}
	if got := uniqueAlias(s, "mariya-shora"); got != "mariya-shora-3" {
		t.Errorf("uniqueAlias: %q", got)
	}
}

func TestGrantAccess(t *testing.T) {
	old := config.Root
	config.Root = t.TempDir()
	t.Cleanup(func() { config.Root = old })
	os.MkdirAll(filepath.Join(config.Root, "config"), 0o700)
	os.WriteFile(config.ChatsFile(), []byte("[[chat]]\nalias = \"saved\"\nid = \"me\"\ntitle = \"Избранное\"\nread = true\nsend = true\n"), 0o600)
	load := func() *config.Settings {
		rules, order, err := config.LoadChats(config.ChatsFile())
		if err != nil {
			t.Fatal(err)
		}
		return &config.Settings{Chats: rules, ChatOrder: order}
	}

	r := &accessRequest{ID: "x", Peer: -100777, Title: "Мария Шора", Kind: "group", Reason: "задача по отчётам"}
	alias, err := grantAccess(load(), r, true, false, false)
	if err != nil {
		t.Fatal(err)
	}
	s := load()
	rule, ok := s.Chats[alias]
	if alias != "mariya-shora-chat" || !ok || !rule.Read || rule.Send || rulePeerID(rule) != -100777 || rule.Note == "" {
		t.Fatalf("новый чат: alias %q, %+v", alias, rule)
	}

	// повторный запрос — на отправку: права расширяются у того же alias
	again, err := grantAccess(s, r, true, true, false)
	if err != nil || again != alias {
		t.Fatalf("расширение прав: %q %v", again, err)
	}
	if rule := load().Chats[alias]; !rule.Read || !rule.Send || rule.AutoSend() {
		t.Fatalf("права после расширения: %+v", rule)
	}
	// «⚡ без подтверждения» — автоотправка решена при допуске: и у нового чата, и у известного
	again, err = grantAccess(load(), r, true, true, true)
	if rule := load().Chats[alias]; err != nil || again != alias || !rule.AutoSend() {
		t.Fatalf("автоотправка у известного: %+v %v", rule, err)
	}
	r2 := &accessRequest{ID: "y", Peer: 555, Title: "Пётр", Kind: "user", Send: true, Read: true}
	a2, err := grantAccess(load(), r2, true, true, true)
	if rule := load().Chats[a2]; err != nil || !rule.AutoSend() {
		t.Fatalf("автоотправка у нового: %+v %v", rule, err)
	}
	kb := accessKeyboard(&config.Settings{}, r2)["inline_keyboard"].([][]map[string]string)
	if len(kb) != 4 || kb[0][0]["callback_data"] != "a:y:rwa" || kb[1][0]["callback_data"] != "a:y:rw" ||
		kb[2][0]["callback_data"] != "a:y:r" || kb[3][0]["callback_data"] != "a:y:no" {
		t.Fatalf("кнопки: %v", kb)
	}
}

func TestFoldersClosedForRemoteAgents(t *testing.T) {
	s := &config.Settings{Agent: &config.Agent{Name: "bala"}}
	ctx := context.Background()
	var d *Denied
	if _, err := ListFolders(ctx, s); !errors.As(err, &d) {
		t.Errorf("tg_list_folders: %v", err)
	}
	if _, err := FolderChats(ctx, s, "Работа"); !errors.As(err, &d) {
		t.Errorf("tg_folder_chats: %v", err)
	}
	if _, err := FindChats(ctx, s, "Работа", 10); !errors.As(err, &d) {
		t.Errorf("tg_find_chat: %v", err)
	}
	if _, err := RequestAccess(ctx, s, 1, true, false, "нужно", false); !errors.As(err, &d) {
		t.Errorf("tg_request_access: %v", err)
	}
	if _, err := WaitAccess(ctx, s, "x", 1); !errors.As(err, &d) {
		t.Errorf("tg_wait_access: %v", err)
	}
}

func TestAccessCardsPreserveLineBreaks(t *testing.T) {
	chatReq := &accessRequest{
		Title:    "Кирилл",
		Kind:     "user",
		Username: "sargos",
		Read:     true,
		Send:     true,
		Reason:   "строка 1\nстрока 2",
	}
	chatCard := accessCardMarkdown(chatReq, &config.ChatRule{Alias: "kirill", Read: true}, "")
	for _, want := range []string{
		"@sargos  \n**Просит:**",
		"чтение и отправка  \n**Сейчас:**",
		"(`kirill`)  \n**Зачем:**",
		"строка 1  \nстрока 2",
	} {
		if !strings.Contains(chatCard, want) {
			t.Fatalf("accessCardMarkdown missing %q:\n%q", want, chatCard)
		}
	}

	pubReq := &accessRequest{
		Scope:  scopePublic,
		Count:  3,
		Sample: []string{"@a", "@b"},
		Reason: "нужны каналы",
	}
	pubCard := accessCardMarkdown(pubReq, nil, "")
	for _, want := range []string{
		"…  \n**Просит:**",
		"откроются сами  \n**Зачем:**",
	} {
		if !strings.Contains(pubCard, want) {
			t.Fatalf("setCardMarkdown(public) missing %q:\n%q", want, pubCard)
		}
	}
}

func TestGrantAccessProjectOnly(t *testing.T) {
	oldRoot := config.Root
	config.Root = t.TempDir()
	t.Cleanup(func() { config.Root = oldRoot })
	os.MkdirAll(filepath.Join(config.Root, "config"), 0o700)
	os.WriteFile(config.ChatsFile(), []byte("[[chat]]\nalias = \"saved\"\nid = \"me\"\ntitle = \"Избранное\"\nread = true\nsend = true\n"), 0o600)
	load := func() *config.Settings {
		rules, order, err := config.LoadChats(config.ChatsFile())
		if err != nil {
			t.Fatal(err)
		}
		return &config.Settings{Chats: rules, ChatOrder: order}
	}

	const projA = "C:/Users/vasis/projects_hobby/anastasia-assistant"
	const projB = "C:/Users/vasis/projects_hobby/other"

	// 1. Новый чат с project_only записывается в chats.toml сразу с projects = [projA].
	r := &accessRequest{ID: "p1", Peer: -100888, Title: "Личный чат", Kind: "user", Read: true, Project: projA, Reason: "только для ассистента"}
	card := accessCardMarkdown(r, nil, "")
	if !strings.Contains(card, "**Доступ:** только проекту `"+projA+"`") {
		t.Fatalf("карточка не показывает ограничение проектом:\n%s", card)
	}
	alias, err := grantAccess(load(), r, true, false, false)
	if err != nil {
		t.Fatalf("grantAccess project_only: %v", err)
	}
	s := load()
	rule, ok := s.Chats[alias]
	if !ok || !rule.Read || rule.Send || len(rule.Projects) != 1 || !config.SameProject(rule.Projects[0], projA) {
		t.Fatalf("ожидали чат с projects=[%s], получили %+v", projA, rule)
	}
	if _, ok := s.RestrictProject(projA).Chats[alias]; !ok {
		t.Fatal("свой проект должен видеть выданный чат")
	}
	if _, ok := s.RestrictProject(projB).Chats[alias]; ok {
		t.Fatal("чужой проект не должен видеть выданный чат")
	}
	if _, ok := s.RestrictProject("").Chats[alias]; ok {
		t.Fatal("сессия без проекта не должна видеть выданный чат")
	}

	// 2. Повтор (ретрай или расширение send) для того же проекта сохраняет projects.
	again, err := grantAccess(load(), r, true, true, false)
	if err != nil || again != alias {
		t.Fatalf("расширение прав для того же проекта: %q %v", again, err)
	}
	rule = load().Chats[alias]
	if !rule.Send || len(rule.Projects) != 1 || !config.SameProject(rule.Projects[0], projA) {
		t.Fatalf("projects потерялись при обновлении: %+v", rule)
	}

	// 3. Другой проект и глобальный запрос получают отказ.
	if _, err := grantAccess(load(), &accessRequest{Peer: -100888, Title: "Личный чат", Project: projB}, true, false, false); err == nil {
		t.Fatal("чужой проект не должен менять project_only чат")
	}
	if _, err := grantAccess(load(), &accessRequest{Peer: -100888, Title: "Личный чат"}, true, false, false); err == nil {
		t.Fatal("глобальный запрос не должен менять project_only чат")
	}

	// 4. project_only поверх уже открытого глобального чата — отказ.
	if _, err := grantAccess(load(), &accessRequest{Peer: 777, Title: "Общий"}, true, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := grantAccess(load(), &accessRequest{Peer: 777, Title: "Общий", Project: projA}, true, true, false); err == nil {
		t.Fatal("project_only поверх глобального чата должен отказывать")
	}

	// 5. RequestAccess(project_only=true) без известного проекта T3 — fail-closed.
	oldProj := projectOfSession
	t.Cleanup(func() { projectOfSession = oldProj })
	projectOfSession = func(_ context.Context, session string) (string, error) {
		if session == "sess-a" {
			return projA, nil
		}
		if session == "sess-b" {
			return projB, nil
		}
		return "", nil
	}
	var bad *Bad
	if _, err := RequestAccess(context.Background(), load(), 12345, true, false, "нужно", true); !errors.As(err, &bad) {
		t.Fatalf("project_only без сессии должен вернуть Bad, получили %v", err)
	}

	// 6. WaitAccess скрывает чужой project_only запрос.
	ws := watchEnv(t)
	if err := editAccess(ws, func(m map[string]*accessRequest) bool {
		m["req-a"] = &accessRequest{ID: "req-a", Peer: 123, Title: "Личный", Status: accessGranted, Alias: "lichnyy", CanRead: true, Project: projA}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	var nf *NotFound
	if _, err := WaitAccess(WithAgent(context.Background(), &inbox.Addr{Session: "sess-b"}), ws, "req-a", 1); !errors.As(err, &nf) {
		t.Fatalf("чужой проект не должен видеть WaitAccess: %v", err)
	}
	res, err := WaitAccess(WithAgent(context.Background(), &inbox.Addr{Session: "sess-a"}), ws, "req-a", 1)
	if err != nil {
		t.Fatalf("свой проект WaitAccess: %v", err)
	}
	if v, _ := res.Get("project_only"); v != true {
		t.Fatalf("ожидали project_only=true в WaitAccess, получили %v", res)
	}
}
