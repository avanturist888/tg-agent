package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadChatsRichFlag(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "chats.toml")
	src := `
[[chat]]
alias = "default_chat"
id = 100
read = true
send = true

[[chat]]
alias = "no_rich_chat"
id = 200
read = true
send = true
rich = false

[[chat]]
alias = "explicit_rich"
id = 300
read = true
send = true
rich = true
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	rules, _, err := LoadChats(path)
	if err != nil {
		t.Fatalf("LoadChats: %v", err)
	}
	if !rules["default_chat"].RichEnabled() {
		t.Fatal("default_chat: ожидали RichEnabled() == true")
	}
	if rules["no_rich_chat"].RichEnabled() {
		t.Fatal("no_rich_chat: ожидали RichEnabled() == false")
	}
	if !rules["explicit_rich"].RichEnabled() {
		t.Fatal("explicit_rich: ожидали RichEnabled() == true")
	}

	// Некорректный тип поля rich — ошибка конфига.
	badPath := filepath.Join(dir, "bad.toml")
	badSrc := `
[[chat]]
alias = "bad"
id = 400
rich = "no"
`
	if err := os.WriteFile(badPath, []byte(badSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadChats(badPath); err == nil {
		t.Fatal("ожидали ошибку при rich = \"no\"")
	}
}
