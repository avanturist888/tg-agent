package core

import (
	"context"
	"errors"
	"strings"
	"testing"

	"tgagent/internal/config"
	"tgagent/internal/omap"
)

func TestSliceMessagesText(t *testing.T) {
	full := "Привет, мир! 🔥 Длинное сообщение с кириллицей и эмодзи."
	var parts []string
	offset := 0
	for {
		m := omap.New().Set("id", 1).Set("text", full)
		sliceMessagesText([]*omap.Map{m}, 15, offset)
		chunk, _ := m.Get("text")
		parts = append(parts, chunk.(string))
		if gotOff, _ := m.Get("text_offset"); gotOff != offset {
			t.Fatalf("text_offset = %v, want %d", gotOff, offset)
		}
		if gotLen, _ := m.Get("text_len"); gotLen != len([]rune(full)) {
			t.Fatalf("text_len = %v, want %d", gotLen, len([]rune(full)))
		}
		trunc, _ := m.Get("text_truncated")
		if trunc != true {
			if _, hasNext := m.Get("next_offset"); hasNext {
				t.Fatalf("next_offset не должен быть на последнем куске: %v", m)
			}
			break
		}
		next, ok := m.Get("next_offset")
		if !ok || next.(int) <= offset {
			t.Fatalf("некорректный next_offset: %v", next)
		}
		offset = next.(int)
	}
	if strings.Join(parts, "") != full {
		t.Fatalf("склейка не совпала: %q != %q", strings.Join(parts, ""), full)
	}

	// Короткое сообщение не получает служебных полей.
	short := omap.New().Set("id", 2).Set("text", "ок")
	sliceMessagesText([]*omap.Map{short}, 100, 0)
	if _, ok := short.Get("text_truncated"); ok {
		t.Fatalf("у короткого сообщения не должно быть text_truncated: %v", short)
	}

	// Сдвиг за пределы текста даёт пустую строку и text_truncated=false.
	past := omap.New().Set("id", 3).Set("text", "abc")
	sliceMessagesText([]*omap.Map{past}, 10, 99)
	if v, _ := past.Get("text"); v != "" {
		t.Fatalf("ожидали пустой text, получили %q", v)
	}
	if v, _ := past.Get("text_truncated"); v != false {
		t.Fatalf("ожидали text_truncated=false, получили %v", v)
	}

	// reply_to_message тоже обрезается по max_chars (с offset=0).
	reply := omap.New().Set("id", 10).Set("text", "0123456789abcdef")
	parent := omap.New().Set("id", 11).Set("text", "abcdefghijklmnop").Set("reply_to_message", reply)
	sliceMessagesText([]*omap.Map{parent}, 5, 5)
	if v, _ := parent.Get("text"); v != "fghij" {
		t.Fatalf("parent text = %q, want fghij", v)
	}
	if v, _ := reply.Get("text"); v != "01234" {
		t.Fatalf("reply text = %q, want 01234", v)
	}
	if v, _ := reply.Get("text_truncated"); v != true {
		t.Fatalf("reply text_truncated = %v, want true", v)
	}
}

func TestReadRuleRejectsNegativeSliceParams(t *testing.T) {
	s := &config.Settings{
		MaxLimit:  100,
		Chats:     map[string]config.ChatRule{"c": {Alias: "c", Peer: int64(1), Read: true}},
		ChatOrder: []string{"c"},
	}
	var bad *Bad
	if _, err := ReadChat(context.Background(), s, "c", ReadOpts{MaxChars: -1}); !errors.As(err, &bad) {
		t.Fatalf("MaxChars=-1: want Bad, got %v", err)
	}
	if _, err := ReadChat(context.Background(), s, "c", ReadOpts{TextOffset: -5}); !errors.As(err, &bad) {
		t.Fatalf("TextOffset=-5: want Bad, got %v", err)
	}
}
