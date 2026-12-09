package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tgagent/internal/config"
)

func setupFolderAliasEnv(t *testing.T, alias string, peer int64) string {
	t.Helper()
	old := config.Root
	root := t.TempDir()
	t.Setenv("TG_SESSION", filepath.Join(root, "data", "session.json"))
	t.Setenv("TG_PROFILE", "")
	config.Root = root
	t.Cleanup(func() {
		config.Root = old
		_ = config.SetProfile("")
	})
	if err := config.SetProfile(""); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("TG_API_ID=12345\nTG_API_HASH=abc\nTG_BOT_TOKEN=test-bot\nTG_APPROVAL_CHAT_ID=1\nTG_PHONE=+7111\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "config"), 0o700); err != nil {
		t.Fatal(err)
	}
	chatsPath := filepath.Join(root, "config", "chats.toml")
	initial := "[[folder]]\nid = 3\nname = \"Клиенты\"\nread = true\n"
	if err := os.WriteFile(chatsPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	st := config.SetsState{
		Sets: map[string]config.SetState{
			"folder:3": {Members: []config.SetMember{
				{Peer: peer, Title: "Чужой чат из папки"},
			}},
		},
		Aliases: map[string]string{
			"-100111": alias,
		},
	}
	if err := config.SaveSetMembers(st); err != nil {
		t.Fatal(err)
	}
	s, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := s.Chats[alias]; !ok || r.Via == "" {
		t.Fatalf("ожидали чат из папки с Via != '', получили ok=%v rule=%+v", ok, r)
	}
	return chatsPath
}

func runAllowCaptureStderr(t *testing.T, args []string) (int, string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stderr
	os.Stderr = w
	code := cmdAllow(context.Background(), args)
	_ = w.Close()
	os.Stderr = orig
	var buf strings.Builder
	tmp := make([]byte, 1024)
	for {
		n, rerr := r.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
		}
		if rerr != nil {
			break
		}
	}
	_ = r.Close()
	return code, buf.String()
}

func TestAllowFolderAliasConflictRejected(t *testing.T) {
	chatsPath := setupFolderAliasEnv(t, "client", -100111)
	before, err := os.ReadFile(chatsPath)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		args []string
	}{
		{"other_id", []string{"client", "--id", "-100999", "--send", "--auto"}},
		{"empty_id", []string{"client", "--id", "", "--send", "--auto"}},
		{"match", []string{"client", "--match", "Новый", "--send"}},
		{"empty_match", []string{"client", "--match", "", "--send"}},
		{"id_and_match", []string{"client", "--id", "-100111", "--match", "Новый", "--send"}},
		{"username_on_numeric_peer", []string{"client", "--id", "@someone", "--send"}},
	}
	for _, tc := range cases {
		code, stderr := runAllowCaptureStderr(t, tc.args)
		if code != 1 {
			t.Fatalf("%s: код %d, ждали 1 (stderr: %s)", tc.name, code, stderr)
		}
		if !strings.Contains(stderr, "уже занят другим чатом") {
			t.Fatalf("%s: ждали сообщение о конфликте, получили: %s", tc.name, stderr)
		}
	}

	after, err := os.ReadFile(chatsPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("chats.toml изменился при отказе:\n%s", string(after))
	}
}

func TestAllowFolderAliasSameIDOrNoIDUpgrades(t *testing.T) {
	t.Run("same_id", func(t *testing.T) {
		chatsPath := setupFolderAliasEnv(t, "client", -100111)
		if code := cmdAllow(context.Background(), []string{"client", "--id", "-100111", "--send", "--auto"}); code != 0 {
			t.Fatalf("совпадающий --id: код %d, ждали 0", code)
		}
		raw, err := os.ReadFile(chatsPath)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		if !strings.Contains(text, "[[chat]]") || !strings.Contains(text, `alias = "client"`) || !strings.Contains(text, "id = -100111") || !strings.Contains(text, "auto_send = true") {
			t.Fatalf("неожиданный chats.toml:\n%s", text)
		}
	})

	t.Run("no_id", func(t *testing.T) {
		chatsPath := setupFolderAliasEnv(t, "client", -100111)
		if code := cmdAllow(context.Background(), []string{"client", "--send"}); code != 0 {
			t.Fatalf("без --id: код %d, ждали 0", code)
		}
		raw, err := os.ReadFile(chatsPath)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		if !strings.Contains(text, "[[chat]]") || !strings.Contains(text, `alias = "client"`) || !strings.Contains(text, "id = -100111") || !strings.Contains(text, "send = true") {
			t.Fatalf("неожиданный chats.toml:\n%s", text)
		}
	})
}
