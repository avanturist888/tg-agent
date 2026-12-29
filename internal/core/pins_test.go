package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"tgagent/internal/config"
)

func TestDraftCardPins(t *testing.T) {
	old := config.Root
	config.Root = t.TempDir()
	os.MkdirAll(config.DataPath(), 0o700)
	var calls []string
	oldBot := pinBot
	pinBot = func(_ context.Context, _ *config.Settings, method string, payload any, _ any) error {
		calls = append(calls, fmt.Sprintf("%s:%v", method, payload.(map[string]any)["message_id"]))
		return nil
	}
	t.Cleanup(func() { config.Root, pinBot = old, oldBot })
	s := &config.Settings{BotToken: "x", ApprovalChatID: 42}
	ctx := context.Background()

	pinDraftCard(ctx, s, "d1", 7)
	pinDraftCard(ctx, s, "d2", 8)
	unpinDraftCard(ctx, s, "d1")
	unpinDraftCard(ctx, s, "d1") // уже снята — Telegram не трогаем
	// черновика d2 в очереди нет — уборка снимает его карточку
	sweepPins(ctx, s)
	if got := strings.Join(calls, "|"); got != "pinChatMessage:7|pinChatMessage:8|unpinChatMessage:7|unpinChatMessage:8" {
		t.Fatalf("вызовы: %s", got)
	}
	_ = editPins(s, func(m map[string]int64) {
		if len(m) != 0 {
			t.Fatalf("остались закреплённые: %v", m)
		}
	})
}

func TestAccessCardPinsLifecycleAndRetries(t *testing.T) {
	s := watchEnv(t)
	s.BotToken, s.ApprovalChatID = "1:x", 42
	ctx := context.Background()

	var calls []string
	failPin, failUnpin := false, false
	oldPin, oldSend, oldFinish, oldTell := pinBot, sendAccessCard, finishAccessCard, tellAgentAccess
	t.Cleanup(func() {
		pinBot, sendAccessCard, finishAccessCard, tellAgentAccess = oldPin, oldSend, oldFinish, oldTell
	})

	pinBot = func(_ context.Context, _ *config.Settings, method string, payload any, _ any) error {
		id := payload.(map[string]any)["message_id"]
		calls = append(calls, fmt.Sprintf("%s:%v", method, id))
		if method == "pinChatMessage" && failPin {
			return errors.New("pin failed")
		}
		if method == "unpinChatMessage" && failUnpin {
			return errors.New("unpin failed")
		}
		return nil
	}
	sendAccessCard = func(context.Context, *config.Settings, *accessRequest, *config.ChatRule) (int64, error) {
		return 101, nil
	}
	finishAccessCard = func(context.Context, *config.Settings, *accessRequest, string) bool { return true }
	tellAgentAccess = func(context.Context, *accessRequest) bool { return true }

	// 1. Отправка карточки закрепляет её (с retry через sweep при временном сбое).
	failPin = true
	req := &accessRequest{ID: "a1", Peer: 10, Title: "Chat", Status: accessPending, Created: time.Now()}
	if err := editAccess(s, func(m map[string]*accessRequest) bool { m[req.ID] = req; return true }); err != nil {
		t.Fatal(err)
	}
	if sent, err := sendPublishedAccess(ctx, s, req, nil); !sent || err != nil {
		t.Fatalf("sendPublishedAccess: sent=%v err=%v", sent, err)
	}
	if got := loadAccess(s)["a1"]; got.CardID != 101 || got.Pinned {
		t.Fatalf("после сбоя pin: %+v", got)
	}

	// Уборка дозакрепляет ждущий запрос.
	failPin = false
	sweepPins(ctx, s)
	if got := loadAccess(s)["a1"]; !got.Pinned {
		t.Fatalf("sweepPins не закрепил a1: %+v", got)
	}
	// Повторная уборка уже закреплённый не трогает.
	calls = nil
	sweepPins(ctx, s)
	if len(calls) != 0 {
		t.Fatalf("лишние вызовы для уже закреплённого: %v", calls)
	}

	// 2. Решение по запросу открепляет карточку; при сбое unpin — уборка дооткрепит.
	failUnpin = true
	if err := editAccess(s, func(m map[string]*accessRequest) bool {
		r := m["a1"]
		r.Status, r.Result, r.Decided = accessGranted, "✅", time.Now()
		return true
	}); err != nil {
		t.Fatal(err)
	}
	tellAccess(ctx, s, loadAccess(s)["a1"])
	if got := loadAccess(s)["a1"]; !got.Pinned {
		t.Fatalf("при сбое unpin флаг Pinned должен остаться true: %+v", got)
	}
	failUnpin = false
	calls = nil
	sweepPins(ctx, s)
	if got := loadAccess(s)["a1"]; got.Pinned {
		t.Fatalf("sweepPins не снял Pinned: %+v", got)
	}
	if strings.Join(calls, "|") != "unpinChatMessage:101" {
		t.Fatalf("ожидали unpinChatMessage:101, получили %v", calls)
	}
}

func TestAccessCardPinRaceWithDecision(t *testing.T) {
	s := watchEnv(t)
	s.BotToken, s.ApprovalChatID = "1:x", 42
	ctx := context.Background()

	var calls []string
	oldPin := pinBot
	t.Cleanup(func() { pinBot = oldPin })

	// Владелец решает запрос ровно во время вызова pinChatMessage.
	pinBot = func(_ context.Context, _ *config.Settings, method string, payload any, _ any) error {
		id := payload.(map[string]any)["message_id"]
		calls = append(calls, fmt.Sprintf("%s:%v", method, id))
		if method == "pinChatMessage" {
			_ = editAccess(s, func(m map[string]*accessRequest) bool {
				r := m["race"]
				r.Status, r.Decided = accessDenied, time.Now()
				return true
			})
		}
		return nil
	}
	if err := editAccess(s, func(m map[string]*accessRequest) bool {
		m["race"] = &accessRequest{ID: "race", Peer: 20, Status: accessPending, CardID: 202, Created: time.Now()}
		return true
	}); err != nil {
		t.Fatal(err)
	}

	pinAccessCard(ctx, s, "race", 202)
	if got := loadAccess(s)["race"]; got.Pinned {
		t.Fatalf("карточка не должна остаться закреплённой после гонки: %+v", got)
	}
	if strings.Join(calls, "|") != "pinChatMessage:202|unpinChatMessage:202" {
		t.Fatalf("ожидали pin+unpin при гонке, получили %v", calls)
	}
}

func TestAccessCardPinEdgeCases(t *testing.T) {
	s := watchEnv(t)
	s.BotToken, s.ApprovalChatID = "1:x", 42
	ctx := context.Background()

	var calls []string
	var pinErr, unpinErr error
	oldPin, oldSend, oldFinish, oldTell := pinBot, sendAccessCard, finishAccessCard, tellAgentAccess
	t.Cleanup(func() {
		pinBot, sendAccessCard, finishAccessCard, tellAgentAccess = oldPin, oldSend, oldFinish, oldTell
	})

	pinBot = func(_ context.Context, _ *config.Settings, method string, payload any, _ any) error {
		id := payload.(map[string]any)["message_id"]
		calls = append(calls, fmt.Sprintf("%s:%v", method, id))
		if method == "pinChatMessage" {
			return pinErr
		}
		if method == "unpinChatMessage" {
			return unpinErr
		}
		return nil
	}
	sendAccessCard = func(context.Context, *config.Settings, *accessRequest, *config.ChatRule) (int64, error) {
		return 303, nil
	}
	finishAccessCard = func(context.Context, *config.Settings, *accessRequest, string) bool { return true }
	tellAgentAccess = func(context.Context, *accessRequest) bool { return true }

	// 1. adoptOrphan закрепляет восстановленную карточку.
	if err := editAccess(s, func(m map[string]*accessRequest) bool {
		m["orph"] = &accessRequest{ID: "orph", Peer: 1, Status: accessPending, PubPID: 999999, Created: time.Now()}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if ok, err := adoptOrphan(ctx, s, "orph"); !ok || err != nil {
		t.Fatalf("adoptOrphan: ok=%v err=%v", ok, err)
	}
	if got := loadAccess(s)["orph"]; !got.Pinned || got.CardID != 303 {
		t.Fatalf("adoptOrphan должен закрепить карточку: %+v", got)
	}

	// 2. Решение до recordAccessCard: закрепления быть не должно.
	calls = nil
	if err := editAccess(s, func(m map[string]*accessRequest) bool {
		m["pre"] = &accessRequest{ID: "pre", Peer: 2, Status: accessDenied, Result: "✋", Decided: time.Now()}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if sent, err := sendPublishedAccess(ctx, s, &accessRequest{ID: "pre", Status: accessPending}, nil); !sent || err != nil {
		t.Fatalf("sendPublishedAccess pre: sent=%v err=%v", sent, err)
	}
	if len(calls) != 0 || loadAccess(s)["pre"].Pinned {
		t.Fatalf("не должно быть pin для уже решённого запроса: calls=%v, req=%+v", calls, loadAccess(s)["pre"])
	}

	// 3. Потерянный ответ на pin (Pinned=false в БД): tellAccess всё равно вызывает unpinChatMessage.
	calls = nil
	if err := editAccess(s, func(m map[string]*accessRequest) bool {
		m["lostpin"] = &accessRequest{ID: "lostpin", Peer: 3, Status: accessGranted, CardID: 404, Result: "✅", Decided: time.Now()}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	tellAccess(ctx, s, loadAccess(s)["lostpin"])
	if strings.Join(calls, "|") != "unpinChatMessage:404" {
		t.Fatalf("tellAccess должен вызвать unpin даже при Pinned=false: %v", calls)
	}

	// 4. Постоянный отказ Bot API (400 Bad Request) при pin: PinGaveUp=true, уборка больше не спамит.
	calls = nil
	pinErr = errors.New("pinChatMessage: Bad Request: message to pin not found")
	if err := editAccess(s, func(m map[string]*accessRequest) bool {
		m["gone"] = &accessRequest{ID: "gone", Peer: 4, Status: accessPending, CardID: 505, Created: time.Now()}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	sweepPins(ctx, s)
	sweepPins(ctx, s)
	if !loadAccess(s)["gone"].PinGaveUp || len(calls) != 1 {
		t.Fatalf("ожидали 1 попытку и PinGaveUp=true, получили calls=%v req=%+v", calls, loadAccess(s)["gone"])
	}
	pinErr = nil

	// 5. Сбой unpin через >24ч после решения: одна последняя попытка и сдача (Pinned=false).
	calls = nil
	unpinErr = errors.New("network timeout")
	if err := editAccess(s, func(m map[string]*accessRequest) bool {
		m["old"] = &accessRequest{ID: "old", Peer: 5, Status: accessGranted, CardID: 606, Pinned: true, Decided: time.Now().Add(-25 * time.Hour)}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	sweepPins(ctx, s)
	if loadAccess(s)["old"].Pinned || strings.Join(calls, "|") != "unpinChatMessage:606" {
		t.Fatalf("после 24ч должна быть последняя попытка и сброс Pinned: calls=%v req=%+v", calls, loadAccess(s)["old"])
	}
}
