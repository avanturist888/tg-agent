package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestLoadChatsAndRestrictProject(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "chats.toml")
	src := `
[[chat]]
alias = "general"
id = 100
title = "Общий"
read = true
send = false

[[chat]]
alias = "otp"
id = 299060099
title = "Коды подтверждения"
read = true
send = false
projects = ["C:/Users/vasis/projects_hobby/life"]
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	chats, order, err := LoadChats(path)
	if err != nil {
		t.Fatalf("LoadChats: %v", err)
	}
	s := &Settings{Chats: chats, ChatOrder: order}
	if !s.HasProjectScopedChats() {
		t.Fatal("ожидалось HasProjectScopedChats() == true")
	}

	// Свой проект (с другими слэшами и регистром на Windows) видит оба чата.
	matchPath := `C:\Users\vasis\projects_hobby\life\`
	if runtime.GOOS == "windows" {
		matchPath = `c:\users\vasis\projects_hobby\LIFE\`
	}
	allowed := s.RestrictProject(matchPath)
	if _, ok := allowed.Chats["otp"]; !ok {
		t.Fatalf("свой проект должен видеть otp: %v", allowed.ChatOrder)
	}
	if _, ok := allowed.Chats["general"]; !ok {
		t.Fatalf("свой проект должен видеть general: %v", allowed.ChatOrder)
	}

	// Чужой проект и пустой проект (fail-closed) видят только general,
	// а скрытый otp записан в HiddenChats.
	for _, proj := range []string{"", "C:/Users/vasis/tg-agent", "C:/Users/vasis/projects_hobby/life-other"} {
		other := s.RestrictProject(proj)
		if _, ok := other.Chats["otp"]; ok {
			t.Fatalf("проект %q не должен видеть otp", proj)
		}
		if _, ok := other.HiddenChats["otp"]; !ok {
			t.Fatalf("проект %q: otp должен быть в HiddenChats", proj)
		}
		if _, ok := other.Chats["general"]; !ok {
			t.Fatalf("проект %q должен видеть general", proj)
		}
	}

	// Контейнерный агент из agents.toml не получает projects-чат, даже если алиас указан.
	container := s.Restrict(&Agent{Name: "bot", Chats: []string{"general", "otp"}})
	if _, ok := container.Chats["otp"]; ok {
		t.Fatal("контейнерный агент не должен получать чат с projects")
	}
	if _, ok := container.Chats["general"]; !ok {
		t.Fatal("контейнерный агент должен видеть general")
	}
}

func TestLoadSetsRejectsProjects(t *testing.T) {
	cases := []struct {
		name string
		toml string
	}{
		{"folder", "[[folder]]\nid=2\nread=true\nprojects=[\"C:/life\"]\n"},
		{"public_channels", "[public_channels]\nread=true\nprojects=[\"C:/life\"]\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "chats.toml")
			if err := os.WriteFile(p, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := LoadSets(p); err == nil {
				t.Fatalf("LoadSets должен отклонять projects в %s", tc.name)
			}
		})
	}
}

func TestLoadChatsInvalidProjectsRejected(t *testing.T) {
	cases := []struct {
		name string
		toml string
	}{
		{"empty_list", "[[chat]]\nalias=\"otp\"\nid=1\nprojects=[]\n"},
		{"string_instead_of_list", "[[chat]]\nalias=\"otp\"\nid=1\nprojects=\"C:/life\"\n"},
		{"blank_element", "[[chat]]\nalias=\"otp\"\nid=1\nprojects=[\"   \"]\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "chats.toml")
			if err := os.WriteFile(p, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := LoadChats(p); err == nil {
				t.Fatalf("ожидалась ошибка конфига для %s", tc.name)
			}
		})
	}
}
