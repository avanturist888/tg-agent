package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"tgagent/internal/config"
	"tgagent/internal/store"
)

const triageToken = "test-triage-token-0123456789abcdef"

// triageHTTP — установка httpEnv с агентом разбора: в базе диалог в разборе
// (5), ждущий (6) и чат белого списка, записанный в разбор (-100123).
func triageHTTP(t *testing.T, enabled bool) (*httptest.Server, *mcp.ClientSession) {
	t.Helper()
	srv := httpEnv(t)
	add := func(rel, body string) {
		path := filepath.Join(config.Root, rel)
		old, _ := os.ReadFile(path)
		if err := os.WriteFile(path, append(old, body...), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	add(".env", "TG_AGENT_CERBERUS_TOKEN="+triageToken+"\n")
	add("config/agents.toml", "\n[[agent]]\nname = \"cerberus\"\ntoken_env = \"TG_AGENT_CERBERUS_TOKEN\"\nrole = \"triage\"\n")
	if enabled {
		add("config/chats.toml", "\n[incoming_triage]\nenabled = true\n")
	}
	db, err := store.Open(config.DataPath())
	if err != nil {
		t.Fatal(err)
	}
	tab := store.NewTable[json.RawMessage](store.TTriageChats)
	for key, body := range map[string]string{
		"5":       `{"peer_id":5,"alias":"triage-5","title":"Иван","username":"ivan","status":"active","first_msg_id":100,"last_msg_id":102,"agent_replies":1}`,
		"6":       `{"peer_id":6,"alias":"triage-6","title":"Ждущий","status":"waiting"}`,
		"-100123": `{"peer_id":-100123,"alias":"triage-n100123","title":"Тест","status":"active"}`,
	} {
		if err := tab.Put(context.Background(), db.Q(), key, json.RawMessage(body)); err != nil {
			t.Fatal(err)
		}
	}
	cs, err := connect(t, srv.URL, triageToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return srv, cs
}

func TestTriageHTTPOnlyFourTools(t *testing.T) {
	srv, cs := triageHTTP(t, true)
	ctx := context.Background()
	names := func(cs *mcp.ClientSession) []string {
		res, err := cs.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, tool := range res.Tools {
			out = append(out, tool.Name)
		}
		slices.Sort(out)
		return out
	}
	want := []string{"tg_draft_message", "tg_list_chats", "tg_read_chat", "tg_triage_verdict"}
	if got := names(cs); !slices.Equal(got, want) {
		t.Fatalf("инструменты агента разбора: %v", got)
	}
	box, err := connect(t, srv.URL, agentToken)
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	regular := names(box)
	if slices.Contains(regular, "tg_triage_verdict") {
		t.Fatal("tg_triage_verdict попал к обычному агенту")
	}
	for _, name := range append(regular, "tg_download_file", "tg_search_public") {
		if slices.Contains(want, name) {
			continue
		}
		if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: map[string]any{}}); err == nil {
			t.Errorf("агент разбора вызвал %s", name)
		}
	}
}

func triageCall(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (text string, failed bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return err.Error(), true
	}
	return resultText(res), res.IsError || isErrorText(res.Content[0])
}

func TestTriageHTTPSeesOnlyActive(t *testing.T) {
	_, cs := triageHTTP(t, true)
	text, failed := triageCall(t, cs, "tg_list_chats", map[string]any{})
	var list struct {
		Count int              `json:"count"`
		Chats []map[string]any `json:"chats"`
	}
	if err := json.Unmarshal([]byte(text), &list); err != nil || failed {
		t.Fatalf("%v:\n%s", err, text)
	}
	if list.Count != 1 || len(list.Chats) != 1 {
		t.Fatalf("список:\n%s", text)
	}
	for key, want := range map[string]any{"alias": "triage-5", "title": "Иван", "username": "@ivan", "replies_used": 1.0,
		"replies_left": 3.0, "first_msg_id": 100.0, "last_msg_id": 102.0} {
		if list.Chats[0][key] != want {
			t.Errorf("%s: %v, ждали %v", key, list.Chats[0][key], want)
		}
	}
	// чаты белого списка и ждущие не находятся ни под каким именем
	for _, chat := range []string{"test", "other", "-100123", "triage-n100123", "triage-6"} {
		for tool, args := range map[string]map[string]any{
			"tg_read_chat":      {"chat": chat},
			"tg_draft_message":  {"chat": chat, "text": "привет"},
			"tg_triage_verdict": {"chat": chat, "verdict": "spam", "summary": "x"},
		} {
			if text, failed := triageCall(t, cs, tool, args); !failed || !strings.Contains(text, `"denied"`) || strings.Contains(text, "Чужой") {
				t.Errorf("%s(%s):\n%s", tool, chat, text)
			}
		}
	}
	// файлов и отложенной отправки в схеме нет
	for _, extra := range []string{"files", "schedule_at", "sticker", "topic"} {
		text, failed := triageCall(t, cs, "tg_draft_message", map[string]any{"chat": "triage-5", "text": "привет", extra: "x"})
		if !failed || !strings.Contains(text, extra) {
			t.Errorf("%s принят:\n%s", extra, text)
		}
	}
	raw, _ := os.ReadFile(filepath.Join(config.Root, "data", "audit.jsonl"))
	if !strings.Contains(string(raw), `"agent":"cerberus"`) {
		t.Fatal("вызовы агента разбора не в аудите")
	}
}

func TestTriageHTTPDisabled(t *testing.T) {
	_, cs := triageHTTP(t, false)
	if text, failed := triageCall(t, cs, "tg_list_chats", map[string]any{}); failed || !strings.Contains(text, `"count": 0`) || strings.Contains(text, "Иван") {
		t.Fatalf("разбор выключен, а список:\n%s", text)
	}
	if text, failed := triageCall(t, cs, "tg_triage_verdict", map[string]any{"chat": "triage-5", "verdict": "spam", "summary": "x"}); !failed {
		t.Fatalf("решение при выключенном разборе:\n%s", text)
	}
}

// Один токен у агента разбора и обычного: ничьих прав он не даёт, в каком бы
// порядке они ни стояли.
func TestHTTPSharedTokenRejected(t *testing.T) {
	const (
		box    = "[[agent]]\nname = \"box\"\ntoken_env = \"TG_AGENT_BOX_TOKEN\"\nchats = [\"test\"]\n"
		triage = "[[agent]]\nname = \"cerberus\"\ntoken_env = \"TG_AGENT_BOX_TOKEN\"\nrole = \"triage\"\n"
	)
	srv := httpEnv(t)
	for _, c := range []struct {
		agents string
		want   int
	}{{triage + box, http.StatusUnauthorized}, {box + triage, http.StatusUnauthorized}, {box, 0}} {
		if err := os.WriteFile(filepath.Join(config.Root, "config", "agents.toml"), []byte(c.agents), 0o600); err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodPost, srv.URL+HTTPPath, strings.NewReader("{}"))
		resp, err := (&http.Client{Transport: bearer{agentToken}}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if c.want == 0 {
			if resp.StatusCode == http.StatusUnauthorized {
				t.Fatalf("свой токен не принят: %s", body)
			}
			continue
		}
		if resp.StatusCode != c.want || !strings.Contains(string(body), "нескольких агентов") {
			t.Fatalf("%d: %s", resp.StatusCode, body)
		}
	}
}
