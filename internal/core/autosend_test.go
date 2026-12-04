package core

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"tgagent/internal/config"
	"tgagent/internal/omap"
	"tgagent/internal/outbox"
)

func TestSendDueInServiceDoesNotBlockOtherChats(t *testing.T) {
	s := watchEnv(t)
	prevSvc := inService
	prevSend := sendClaimed
	inService = func() bool { return true }

	releaseSlow := make(chan struct{})
	var (
		releaseOnce sync.Once
		callers     sync.WaitGroup
	)
	release := func() { releaseOnce.Do(func() { close(releaseSlow) }) }
	t.Cleanup(func() {
		release()
		callers.Wait()
		autoSend.wait()
		inService = prevSvc
		sendClaimed = prevSend
	})

	box := outbox.New(s.DataDir())
	past := time.Now().Add(-time.Second)
	slow, err := box.Create(outbox.CreateOpts{Chat: "chat-slow", Text: "big upload", TTLMin: 60, SendAt: &past})
	if err != nil {
		t.Fatal(err)
	}
	fast, err := box.Create(outbox.CreateOpts{Chat: "chat-fast", Text: "quick text", TTLMin: 60, SendAt: &past})
	if err != nil {
		t.Fatal(err)
	}

	slowStarted := make(chan struct{})
	fastDone := make(chan struct{})
	laterDone := make(chan struct{})
	var (
		laterMu sync.Mutex
		laterID string
	)

	sendClaimed = func(ctx context.Context, s *config.Settings, draftID, by string) (*omap.Map, error) {
		laterMu.Lock()
		lid := laterID
		laterMu.Unlock()
		switch draftID {
		case slow.ID:
			close(slowStarted)
			<-releaseSlow
		case fast.ID:
			defer close(fastDone)
		case lid:
			if lid != "" {
				defer close(laterDone)
			}
		}
		_, err := outbox.New(s.DataDir()).MarkSent(draftID, 100, time.Now().UTC().Format(time.RFC3339))
		if err != nil {
			return nil, err
		}
		return omap.New().Set("sent", true).Set("message_id", int64(100)), nil
	}

	sendDone := make(chan struct{})
	callers.Add(1)
	go func() {
		defer callers.Done()
		defer close(sendDone)
		SendDue(context.Background(), s)
	}()

	select {
	case <-sendDone:
	case <-time.After(2 * time.Second):
		t.Fatal("SendDue blocked waiting for slow upload")
	}

	select {
	case <-slowStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("slow draft did not start delivering")
	}

	// Fast draft to another chat must finish while slow draft is still uploading.
	select {
	case <-fastDone:
	case <-time.After(2 * time.Second):
		t.Fatal("fast draft to another chat was blocked by slow upload")
	}

	// A third draft becoming due later must also be claimed and delivered while slow is still running.
	later, err := box.Create(outbox.CreateOpts{Chat: "chat-later", Text: "arrived later", TTLMin: 60, SendAt: &past})
	if err != nil {
		t.Fatal(err)
	}
	laterMu.Lock()
	laterID = later.ID
	laterMu.Unlock()

	sendDone2 := make(chan struct{})
	callers.Add(1)
	go func() {
		defer callers.Done()
		defer close(sendDone2)
		SendDue(context.Background(), s)
	}()
	select {
	case <-sendDone2:
	case <-time.After(2 * time.Second):
		t.Fatal("second SendDue blocked waiting for slow upload")
	}
	select {
	case <-laterDone:
	case <-time.After(2 * time.Second):
		t.Fatal("later draft to another chat was blocked by slow upload")
	}

	release()
	callers.Wait()
	autoSend.wait()

	for _, id := range []string{slow.ID, fast.ID, later.ID} {
		d, err := box.Get(id)
		if err != nil || d.Status != outbox.Sent {
			t.Fatalf("draft %s not sent: %+v, %v", id, d, err)
		}
	}
}

func TestSendDueInServiceSerializesSameChat(t *testing.T) {
	s := watchEnv(t)
	prevSvc := inService
	prevSend := sendClaimed
	inService = func() bool { return true }

	releaseFirst := make(chan struct{})
	var (
		releaseOnce sync.Once
		callers     sync.WaitGroup
	)
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	t.Cleanup(func() {
		release()
		callers.Wait()
		autoSend.wait()
		inService = prevSvc
		sendClaimed = prevSend
	})

	box := outbox.New(s.DataDir())
	past := time.Now().Add(-time.Second)
	first, err := box.Create(outbox.CreateOpts{Chat: "same-chat", Text: "first", TTLMin: 60, SendAt: &past})
	if err != nil {
		t.Fatal(err)
	}
	second, err := box.Create(outbox.CreateOpts{Chat: "same-chat", Text: "second", TTLMin: 60, SendAt: &past})
	if err != nil {
		t.Fatal(err)
	}

	firstStarted := make(chan struct{})
	var (
		mu    sync.Mutex
		order []string
	)
	sendClaimed = func(ctx context.Context, s *config.Settings, draftID, by string) (*omap.Map, error) {
		mu.Lock()
		order = append(order, draftID)
		mu.Unlock()
		if draftID == first.ID {
			close(firstStarted)
			<-releaseFirst
		}
		_, err := outbox.New(s.DataDir()).MarkSent(draftID, 200, time.Now().UTC().Format(time.RFC3339))
		if err != nil {
			return nil, err
		}
		return omap.New().Set("sent", true).Set("message_id", int64(200)), nil
	}

	sendDone := make(chan struct{})
	callers.Add(1)
	go func() {
		defer callers.Done()
		defer close(sendDone)
		SendDue(context.Background(), s)
	}()
	select {
	case <-sendDone:
	case <-time.After(2 * time.Second):
		t.Fatal("SendDue blocked on first draft")
	}

	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first draft did not start")
	}

	// While first is running, second is queued behind it — recoverApproved must NOT
	// deliver second out of order.
	recoverApproved(context.Background(), s, time.Now().Add(time.Minute), "test")

	mu.Lock()
	if len(order) != 1 || order[0] != first.ID {
		mu.Unlock()
		t.Fatalf("second draft started before first finished: %v", order)
	}
	mu.Unlock()

	release()
	callers.Wait()
	autoSend.wait()

	mu.Lock()
	defer mu.Unlock()
	if len(order) != 2 || order[0] != first.ID || order[1] != second.ID {
		t.Fatalf("expected FIFO order [%s %s], got %v", first.ID, second.ID, order)
	}
}

func TestSendDueInServiceReloadsSettingsBeforeDelivery(t *testing.T) {
	s := watchEnv(t)
	s.Chats["chat-a"] = config.ChatRule{Alias: "chat-a", Peer: int64(1), Read: true, Send: true}
	s.ChatOrder = append(s.ChatOrder, "chat-a")
	prevSvc := inService
	prevSend := sendClaimed
	inService = func() bool { return true }

	releaseFirst := make(chan struct{})
	var (
		releaseOnce sync.Once
		callers     sync.WaitGroup
	)
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	t.Cleanup(func() {
		release()
		callers.Wait()
		autoSend.wait()
		inService = prevSvc
		sendClaimed = prevSend
	})

	box := outbox.New(s.DataDir())
	past := time.Now().Add(-time.Second)
	first, err := box.Create(outbox.CreateOpts{Chat: "chat-a", Text: "first", TTLMin: 60, SendAt: &past})
	if err != nil {
		t.Fatal(err)
	}
	second, err := box.Create(outbox.CreateOpts{Chat: "chat-a", Text: "second", TTLMin: 60, SendAt: &past})
	if err != nil {
		t.Fatal(err)
	}
	third, err := box.Create(outbox.CreateOpts{Chat: "chat-a", Text: "third", TTLMin: 60, SendAt: &past})
	if err != nil {
		t.Fatal(err)
	}
	fourth, err := box.Create(outbox.CreateOpts{Chat: "chat-a", Text: "fourth", TTLMin: 60, SendAt: &past})
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu          sync.Mutex
		failOnce    bool
		live        = *s
		secondSaw   bool
		thirdTried  bool
		fourthTried bool
	)
	live.Chats = map[string]config.ChatRule{"chat-a": s.Chats["chat-a"]}
	loader := func() (*config.Settings, error) {
		mu.Lock()
		defer mu.Unlock()
		if failOnce {
			failOnce = false // transient failure on third: fourth would succeed if not held back!
			return nil, errors.New("config temporarily unreadable")
		}
		cp := live
		cp.Chats = map[string]config.ChatRule{}
		for k, v := range live.Chats {
			cp.Chats[k] = v
		}
		return &cp, nil
	}

	firstStarted := make(chan struct{})
	sendClaimed = func(ctx context.Context, cur *config.Settings, draftID, by string) (*omap.Map, error) {
		switch draftID {
		case first.ID:
			close(firstStarted)
			<-releaseFirst
			_, err := outbox.New(cur.DataDir()).MarkSent(draftID, 300, time.Now().UTC().Format(time.RFC3339))
			return omap.New().Set("sent", true).Set("message_id", int64(300)), err
		case second.ID:
			mu.Lock()
			secondSaw = !cur.Chats["chat-a"].Send
			failOnce = true // next reload (for third) fails transiently
			mu.Unlock()
			if _, err := sendable(cur, "chat-a"); err != nil {
				return nil, err
			}
			t.Errorf("second draft unexpectedly passed sendable")
			return nil, errors.New("unexpected")
		case third.ID:
			mu.Lock()
			thirdTried = true
			mu.Unlock()
			return nil, errors.New("should not deliver when reload fails")
		case fourth.ID:
			mu.Lock()
			fourthTried = true
			mu.Unlock()
			return nil, errors.New("fourth must not leapfrog failed third")
		}
		return nil, errors.New("unexpected draft")
	}

	sendDone := make(chan struct{})
	callers.Add(1)
	go func() {
		defer callers.Done()
		defer close(sendDone)
		sendDueWith(context.Background(), s, loader)
	}()
	select {
	case <-sendDone:
	case <-time.After(2 * time.Second):
		t.Fatal("sendDueWith blocked on first draft")
	}
	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first draft did not start")
	}

	// Owner revokes send permission while first draft is uploading.
	mu.Lock()
	r := live.Chats["chat-a"]
	r.Send = false
	live.Chats["chat-a"] = r
	mu.Unlock()

	release()
	callers.Wait()
	autoSend.wait()

	mu.Lock()
	sawRevoked := secondSaw
	triedThird := thirdTried
	triedFourth := fourthTried
	mu.Unlock()
	if !sawRevoked {
		t.Fatal("second draft did not observe revoked send permission from reloaded settings")
	}
	if triedThird {
		t.Fatal("third draft attempted delivery despite settings reload error")
	}
	if triedFourth {
		t.Fatal("fourth draft leapfrogged third after transient reload error")
	}
	d2, err := box.Get(second.ID)
	if err != nil || d2.Status != outbox.Approved || d2.SendError == nil {
		t.Fatalf("second draft = %+v, %v; want approved with send_error (denied)", d2, err)
	}
	for _, id := range []string{third.ID, fourth.ID} {
		d, err := box.Get(id)
		if err != nil || d.Status != outbox.Approved || d.SendError != nil {
			t.Fatalf("draft %s = %+v, %v; want recoverable approved without send_error", id, d, err)
		}
	}
}

func TestSendDueInServiceEnqueuesPreRestartApprovedBeforeNewDue(t *testing.T) {
	s := watchEnv(t)
	prevSvc := inService
	prevSend := sendClaimed
	prevStarted := processStarted
	inService = func() bool { return true }
	t.Cleanup(func() {
		autoSend.wait()
		inService = prevSvc
		sendClaimed = prevSend
		processStarted = prevStarted
	})

	box := outbox.New(s.DataDir())
	past := time.Now().Add(-time.Minute)
	older, err := box.Create(outbox.CreateOpts{Chat: "same-chat", Text: "before restart", TTLMin: 60, SendAt: &past})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := box.Approve(older.ID, "auto_send"); err != nil {
		t.Fatal(err)
	}
	// Simulate service restart in the same second: approvedBefore(older, processStarted)
	// is true, and newer will also be approved in the same second by ClaimDue.
	processStarted = time.Now()

	newer, err := box.Create(outbox.CreateOpts{Chat: "same-chat", Text: "after restart", TTLMin: 60, SendAt: &past})
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu    sync.Mutex
		order []string
		byMap = map[string]string{}
	)
	sendClaimed = func(ctx context.Context, cur *config.Settings, draftID, by string) (*omap.Map, error) {
		mu.Lock()
		order = append(order, draftID)
		byMap[draftID] = by
		mu.Unlock()
		_, err := outbox.New(cur.DataDir()).MarkSent(draftID, 400, time.Now().UTC().Format(time.RFC3339))
		return omap.New().Set("sent", true).Set("message_id", int64(400)), err
	}

	SendDue(context.Background(), s)
	autoSend.wait()

	mu.Lock()
	defer mu.Unlock()
	if len(order) != 2 || order[0] != older.ID || order[1] != newer.ID {
		t.Fatalf("expected restart FIFO [%s %s], got %v", older.ID, newer.ID, order)
	}
	if !strings.Contains(byMap[older.ID], "дослано") {
		t.Fatalf("older draft by = %q, want recovery path", byMap[older.ID])
	}
	if byMap[newer.ID] != "auto_send" {
		t.Fatalf("newer draft by = %q, want normal auto_send path", byMap[newer.ID])
	}
}

func TestWaitForDecisionScheduledAndAutoSendingHints(t *testing.T) {
	s := watchEnv(t)
	waitStatusService(t)
	box := outbox.New(s.DataDir())

	future := time.Now().Add(time.Hour)
	dFuture, err := box.Create(outbox.CreateOpts{Chat: "test", Text: "future", TTLMin: 120, SendAt: &future})
	if err != nil {
		t.Fatal(err)
	}
	out, err := WaitForDecision(context.Background(), s, dFuture.ID, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	hint, _ := out.Get("hint")
	if !strings.Contains(hint.(string), "время ещё не пришло") {
		t.Fatalf("future scheduled hint = %q, want 'время ещё не пришло'", hint)
	}

	past := time.Now().Add(-time.Minute)
	dPast, err := box.Create(outbox.CreateOpts{Chat: "test", Text: "past", TTLMin: 120, SendAt: &past})
	if err != nil {
		t.Fatal(err)
	}
	out, err = WaitForDecision(context.Background(), s, dPast.ID, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	hint, _ = out.Get("hint")
	if strings.Contains(hint.(string), "время ещё не пришло") || !strings.Contains(hint.(string), "уже наступило") {
		t.Fatalf("overdue scheduled hint = %q, want 'уже наступило'", hint)
	}

	if _, err := box.Approve(dPast.ID, "auto_send"); err != nil {
		t.Fatal(err)
	}
	out, err = WaitForDecision(context.Background(), s, dPast.ID, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	status, _ := out.Get("status")
	hint, _ = out.Get("hint")
	if status != "sending" || !strings.Contains(hint.(string), "Автоотправка идёт") {
		t.Fatalf("auto_send approved = (%v, %q), want (sending, 'Автоотправка идёт')", status, hint)
	}
}
