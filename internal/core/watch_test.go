package core

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"tgagent/internal/config"
	"tgagent/internal/inbox"
	"tgagent/internal/t3"
)

type syncBuf struct {
	mu sync.Mutex
	sb strings.Builder
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sb.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sb.String()
}

func watchEnv(t *testing.T) *config.Settings {
	t.Helper()
	old := config.Root
	config.Root = t.TempDir()
	t.Cleanup(func() { config.Root = old })
	// настоящий T3 Code этой машины тесты не трогают
	oldWake, oldNotice, oldThreadNotice, oldSendThread := wakeT3, codexNotice, threadNotice, t3SendThread
	wakeT3 = func(context.Context, *config.Settings, string, string) error { return t3.Unavailable }
	codexNotice = func(context.Context, *config.Settings, inbox.Addr, string) error { return t3.Unavailable }
	threadNotice = func(context.Context, *config.Settings, string, string) error { return t3.Unavailable }
	t3SendThread = func(context.Context, string, string, string) error { return t3.Unavailable }
	t.Cleanup(func() {
		wakeT3, codexNotice, threadNotice, t3SendThread = oldWake, oldNotice, oldThreadNotice, oldSendThread
	})
	oldThread, oldCur, oldInfo := threadOf, currentSession, threadInfo
	threadOf = func(context.Context, string) (string, error) { return "", t3.NoThread }
	currentSession = func(context.Context, string) string { return "" }
	threadInfo = func(context.Context, string) (t3.SessionThread, error) { return t3.SessionThread{}, t3.NoThread }
	t.Cleanup(func() { threadOf, currentSession, threadInfo = oldThread, oldCur, oldInfo })
	t.Cleanup(func() { accessTells.Wait() })
	threadMemo.Lock()
	clear(threadMemo.m)
	threadMemo.Unlock()
	currentMemo.Lock()
	clear(currentMemo.m)
	currentMemo.Unlock()
	// «свои» сообщения — память процесса: прошлые тесты не должны в неё попадать
	outMu.Lock()
	clear(outIDs)
	outMu.Unlock()
	s := &config.Settings{
		Chats:     map[string]config.ChatRule{"test": {Alias: "test", Peer: int64(-100123), Read: true}},
		ChatOrder: []string{"test"},
	}
	return s
}

func TestWatchSeesAppends(t *testing.T) {
	s := watchEnv(t)
	feed := "test"
	if _, err := appendNewer(s, feed, []int{10}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &syncBuf{}
	done := make(chan error, 1)
	go func() { done <- Watch(ctx, s, []string{"test"}, 0, out) }()

	for i, id := range []int{11, 12, 13} {
		time.Sleep(300 * time.Millisecond)
		if _, err := appendNewer(s, feed, []int{id}); err != nil {
			t.Fatal(err)
		}
		want := "test " + []string{"11", "12", "13"}[i] + "\n"
		deadline := time.Now().Add(2 * time.Second)
		for !strings.Contains(out.String(), want) {
			if time.Now().After(deadline) {
				t.Fatalf("watch не увидел %q за 2 с; вывод:\n%s", want, out.String())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if strings.Contains(out.String(), "test 10") {
		t.Fatal("старое сообщение выдано как новое")
	}
	cancel()
	<-done
}

type closedWriter struct{ n int }

func (w *closedWriter) Write(p []byte) (int, error) {
	w.n++
	if w.n > 1 { // приветствие прошло, дальше читателя нет
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func TestWatchExitsWithoutReader(t *testing.T) {
	s := watchEnv(t)
	feed := "test"
	done := make(chan error, 1)
	go func() { done <- Watch(context.Background(), s, []string{"test"}, 0, &closedWriter{}) }()
	time.Sleep(300 * time.Millisecond)
	appendNewer(s, feed, []int{5})
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("watch без читателя не завершился")
	}
}

func TestWatchAfterCatchesUp(t *testing.T) {
	s := watchEnv(t)
	feed := "test"
	if _, err := appendNewer(s, feed, []int{20, 21, 22}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	out := &syncBuf{}
	done := make(chan error, 1)
	go func() { done <- Watch(ctx, s, []string{"test"}, 20, out) }()
	time.Sleep(200 * time.Millisecond)
	cancel()
	<-done
	got := out.String()
	if !strings.Contains(got, "test 21") || !strings.Contains(got, "test 22") || strings.Contains(got, "test 20") {
		t.Fatalf("после --after 20 ожидались 21 и 22:\n%s", got)
	}
}
