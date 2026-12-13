package mcpserver

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"tgagent/internal/config"
	"tgagent/internal/core"
	"tgagent/internal/inbox"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadAndChatAccountProjectScoping(t *testing.T) {
	root := t.TempDir()
	oldRoot := config.Root
	config.Root = root
	t.Cleanup(func() { config.Root = oldRoot })
	t.Setenv("TG_PROFILE", "")
	t.Setenv("TG_SESSION", filepath.Join(root, "data", "session.json"))

	// Основной аккаунт (main): общий чат + свой закрытый чат.
	writeTestFile(t, filepath.Join(root, ".env"), "TG_API_ID=1\nTG_API_HASH=abc\nTG_SEND_POLICY=disabled\nTG_SESSION="+filepath.ToSlash(filepath.Join(root, "data", "session.json"))+"\n")
	writeTestFile(t, filepath.Join(root, "config", "chats.toml"), `
[[chat]]
alias = "general"
id = 100
read = true

[[chat]]
alias = "main_secret"
id = 200
read = true
projects = ["C:/projects/life"]
`)

	// Второй аккаунт (max): закрытый чат otp.
	maxHome := filepath.Join(root, "profiles", "max")
	writeTestFile(t, filepath.Join(maxHome, ".env"), "TG_NETWORK=max\nTG_SESSION="+filepath.ToSlash(filepath.Join(maxHome, "data", "session.json"))+"\n")
	writeTestFile(t, filepath.Join(maxHome, "config", "chats.toml"), `
[[chat]]
alias = "otp"
id = 299060099
read = true
projects = ["C:/projects/life"]
`)

	// Синтетическая база T3 statev2.sqlite.
	t3Home := t.TempDir()
	t.Setenv("T3CODE_HOME", t3Home)
	if err := os.MkdirAll(filepath.Join(t3Home, "userdata"), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(t3Home, "userdata", "statev2.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE projection_projects (project_id TEXT PRIMARY KEY, workspace_root TEXT NOT NULL, deleted_at TEXT)`,
		`CREATE TABLE orchestration_v2_projection_threads (thread_id TEXT PRIMARY KEY, project_id TEXT NOT NULL, title TEXT, archived_at TEXT, deleted_at TEXT)`,
		`CREATE TABLE orchestration_v2_projection_provider_threads (provider_thread_id TEXT PRIMARY KEY, thread_id TEXT, owner_node_id TEXT, updated_at TEXT NOT NULL, payload_json TEXT NOT NULL)`,
		`INSERT INTO projection_projects VALUES ('p-life', 'C:\projects\life', NULL), ('p-other', 'C:\projects\other', NULL)`,
		`INSERT INTO orchestration_v2_projection_threads VALUES ('th-life', 'p-life', 'Life', NULL, NULL), ('th-other', 'p-other', 'Other', NULL, NULL)`,
		`INSERT INTO orchestration_v2_projection_provider_threads VALUES
			('pt1', 'th-life', NULL, '2026-12-13T10:00:00Z', '{"nativeThreadRef":{"nativeId":"s-life"}}'),
			('pt2', 'th-other', NULL, '2026-12-13T10:00:00Z', '{"nativeThreadRef":{"nativeId":"s-other"}}')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	ctxLife := core.WithAgent(context.Background(), &inbox.Addr{Session: "s-life"})
	ctxOther := core.WithAgent(context.Background(), &inbox.Addr{Session: "s-other"})
	ctxAnon := context.Background()

	// 1. load(ctx) в основном аккаунте.
	sLife, err := load(ctxLife)
	if err != nil {
		t.Fatalf("load(life): %v", err)
	}
	if _, ok := sLife.Chats["main_secret"]; !ok {
		t.Fatal("свой проект должен видеть main_secret через load(ctx)")
	}
	for name, ctx := range map[string]context.Context{"other": ctxOther, "anon": ctxAnon} {
		s, err := load(ctx)
		if err != nil {
			t.Fatalf("load(%s): %v", name, err)
		}
		if _, ok := s.Chats["main_secret"]; ok {
			t.Fatalf("%s не должен видеть main_secret через load(ctx)", name)
		}
		if _, ok := s.HiddenChats["main_secret"]; !ok {
			t.Fatalf("%s: main_secret должен быть в HiddenChats", name)
		}
	}

	// 2. chatAccount(ctx, "otp"): свой проект маршрутизируется в max, чужой/anon — нет (остаётся в main и получает обычный отказ).
	if acct, err := chatAccount(ctxLife, "otp"); err != nil || acct != "max" {
		t.Fatalf("chatAccount(life, otp) = (%q, %v), want max", acct, err)
	}
	for name, ctx := range map[string]context.Context{"other": ctxOther, "anon": ctxAnon} {
		if acct, err := chatAccount(ctx, "otp"); err != nil || acct != "main" {
			t.Fatalf("chatAccount(%s, otp) = (%q, %v), want main (не раскрывать чужой аккаунт)", name, acct, err)
		}
	}
}
