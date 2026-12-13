package t3

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestProjectOfV2(t *testing.T) {
	home := t.TempDir()
	t.Setenv("T3CODE_HOME", home)
	if err := os.MkdirAll(filepath.Join(home, "userdata"), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(home, "userdata", "statev2.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE projection_projects (project_id TEXT PRIMARY KEY, workspace_root TEXT NOT NULL, deleted_at TEXT)`,
		`CREATE TABLE orchestration_v2_projection_threads (thread_id TEXT PRIMARY KEY, project_id TEXT NOT NULL, title TEXT, archived_at TEXT, deleted_at TEXT)`,
		`CREATE TABLE orchestration_v2_projection_provider_threads (provider_thread_id TEXT PRIMARY KEY, thread_id TEXT, owner_node_id TEXT, updated_at TEXT NOT NULL, payload_json TEXT NOT NULL)`,
		`INSERT INTO projection_projects VALUES
			('proj-life', 'C:\Users\vasis\projects_hobby\life', NULL),
			('proj-del', 'C:\Users\vasis\deleted', '2026-12-01T00:00:00Z')`,
		`INSERT INTO orchestration_v2_projection_threads VALUES
			('th-life', 'proj-life', 'Life', NULL, NULL),
			('th-arch', 'proj-life', 'Archived', '2026-12-01T00:00:00Z', NULL),
			('th-delproj', 'proj-del', 'DelProj', NULL, NULL)`,
		`INSERT INTO orchestration_v2_projection_provider_threads VALUES
			('p1', 'th-life', NULL, '2026-12-13T10:00:00Z', '{"nativeThreadRef":{"nativeId":"sess-life"}}'),
			('p2', 'th-arch', NULL, '2026-12-13T10:00:00Z', '{"nativeThreadRef":{"nativeId":"sess-arch"}}'),
			('p3', 'th-delproj', NULL, '2026-12-13T10:00:00Z', '{"nativeThreadRef":{"nativeId":"sess-delproj"}}')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	ctx := context.Background()
	got, err := ProjectOf(ctx, "sess-life")
	if err != nil || got != `C:\Users\vasis\projects_hobby\life` {
		t.Fatalf("ProjectOf(sess-life) = (%q, %v)", got, err)
	}
	if _, err := ProjectOf(ctx, "sess-arch"); !errors.Is(err, NoThread) {
		t.Fatalf("архивный тред должен возвращать NoThread, получено %v", err)
	}
	if proj, err := ProjectOf(ctx, "sess-delproj"); err != nil || proj != "" {
		t.Fatalf("удалённый проект должен возвращать пустой путь, получено (%q, %v)", proj, err)
	}
	if _, err := ProjectOf(ctx, "sess-unknown"); !errors.Is(err, NoThread) {
		t.Fatalf("неизвестная сессия должна возвращать NoThread, получено %v", err)
	}
}
