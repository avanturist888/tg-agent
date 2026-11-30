package maxc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Опкоды, которыми пользуемся (полный список — pymax/protocol/enums.py).
const (
	OpPing           uint16 = 1
	OpSessionInit    uint16 = 6
	OpLogin2         uint16 = 8
	OpLogin          uint16 = 19
	OpLogout         uint16 = 20
	OpContactInfo    uint16 = 32
	OpChatHistory    uint16 = 49
	OpMsgSend        uint16 = 64
	OpMsgDelete      uint16 = 66
	OpMsgEdit        uint16 = 67
	OpMsgGet         uint16 = 71
	OpCheckPassword  uint16 = 115
	OpNotifMessage   uint16 = 128
	OpNotifMark      uint16 = 130
	OpNotifPresence  uint16 = 132
	OpNotifMsgDelete uint16 = 142
	OpWebAppInitData uint16 = 160
	OpGetQR          uint16 = 288
	OpQRStatus       uint16 = 289
	OpLoginByQR      uint16 = 291
)

const (
	DefaultURL     = "wss://api.oneme.ru/websocket"
	DefaultTCPAddr = "api2.oneme.ru:443"
	DefaultOrigin  = "https://web.max.ru"
	pingEvery      = 30 * time.Second
	callTimeout    = 30 * time.Second
	readLimit      = 16 << 20
)

// ErrClosed — соединение закрыто (нами или сервером).
var ErrClosed = errors.New("maxc: соединение закрыто")

// Error — отказ сервера (кадр cmd=3).
type Error struct {
	Opcode    uint16
	Code      string `json:"error"`
	Message   string `json:"message"`
	Localized string `json:"localizedMessage"`
	Title     string `json:"title"`
}

func (e *Error) Error() string {
	msg := e.Localized
	if msg == "" {
		msg = e.Message
	}
	return fmt.Sprintf("MAX opcode %d: %s [%s]", e.Opcode, msg, e.Code)
}

// Options — настройки соединения; нули — значения по умолчанию.
type Options struct {
	URL, Origin string
	TCPAddr     string      // адрес TLS TCP для мобильного клиента (по умолчанию DefaultTCPAddr)
	TLSConfig   *tls.Config // TLS-конфиг для DialTCP (по умолчанию с российским корневым CA)
	UserAgent   string      // заголовок User-Agent рукопожатия WebSocket
	HTTPClient  *http.Client
	// OnEvent — кадры, которые сервер прислал сам (новые сообщения, правки,
	// прочтения…). Зовётся из одной горутины в порядке прихода; долгая
	// работа в нём задерживает следующие события, но не ответы на запросы.
	OnEvent func(Frame)
	// Interactive — пинг с interactive=true: сервер считает, что человек у
	// экрана (так шлёт PyMax). false — просто держим соединение.
	Interactive bool
}

// wire — нижний транспорт одного соединения (WebSocket или TLS TCP).
type wire interface {
	ReadFrames(ctx context.Context) ([]Frame, error)
	WriteFrame(ctx context.Context, data []byte) error
	Close() error
}

type wsWire struct{ ws *websocket.Conn }

func (w wsWire) ReadFrames(ctx context.Context) ([]Frame, error) {
	for {
		typ, data, err := w.ws.Read(ctx)
		if err != nil {
			return nil, fmt.Errorf("maxc: чтение: %w", err)
		}
		if typ != websocket.MessageBinary {
			continue // протокол JSON (v11) не используем
		}
		return decodeFrames(data)
	}
}

func (w wsWire) WriteFrame(ctx context.Context, data []byte) error {
	return w.ws.Write(ctx, websocket.MessageBinary, data)
}

func (w wsWire) Close() error {
	return w.ws.Close(websocket.StatusNormalClosure, "")
}

type tcpWire struct{ conn net.Conn }

func (w tcpWire) ReadFrames(_ context.Context) ([]Frame, error) {
	var hdr [headerSize]byte
	if _, err := io.ReadFull(w.conn, hdr[:]); err != nil {
		return nil, fmt.Errorf("maxc: чтение tcp: %w", err)
	}
	n := int(binary.BigEndian.Uint32(hdr[6:]) & maxPayload)
	buf := make([]byte, headerSize+n)
	copy(buf[:headerSize], hdr[:])
	if n > 0 {
		if _, err := io.ReadFull(w.conn, buf[headerSize:]); err != nil {
			return nil, fmt.Errorf("maxc: чтение тела tcp: %w", err)
		}
	}
	return decodeFrames(buf)
}

func (w tcpWire) WriteFrame(ctx context.Context, data []byte) error {
	dl, ok := ctx.Deadline()
	if !ok {
		dl = time.Now().Add(callTimeout)
	}
	_ = w.conn.SetWriteDeadline(dl)
	defer func() { _ = w.conn.SetWriteDeadline(time.Time{}) }()
	for len(data) > 0 {
		n, err := w.conn.Write(data)
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

func (w tcpWire) Close() error { return w.conn.Close() }

// Conn — одно соединение (WebSocket или TLS TCP) с сервером MAX.
type Conn struct {
	tr   wire
	opts Options

	wmu sync.Mutex // писать в транспорт — по одному

	mu      sync.Mutex
	seq     uint16
	pending map[uint16]chan Frame
	err     error // почему закрыто

	evMu   sync.Mutex
	evCond *sync.Cond
	events []Frame

	waitMu sync.Mutex
	waits  map[string]chan Frame // «вложение готово», «расшифровка готова»

	done   chan struct{}
	cancel context.CancelFunc
}

func newConn(tr wire, opts Options) *Conn {
	lctx, cancel := context.WithCancel(context.Background())
	c := &Conn{tr: tr, opts: opts, pending: map[uint16]chan Frame{}, done: make(chan struct{}), cancel: cancel}
	c.evCond = sync.NewCond(&c.evMu)
	go c.readLoop(lctx)
	go c.dispatch()
	go c.pingLoop(lctx)
	return c
}

// Dial — открыть WebSocket-соединение. Входа в нём ещё нет: дальше Handshake и Login.
func Dial(ctx context.Context, opts Options) (*Conn, error) {
	if opts.URL == "" {
		opts.URL = DefaultURL
	}
	if opts.Origin == "" {
		opts.Origin = DefaultOrigin
	}
	h := http.Header{"Origin": {opts.Origin}}
	if opts.UserAgent != "" {
		h.Set("User-Agent", opts.UserAgent)
	}
	ws, _, err := websocket.Dial(ctx, opts.URL, &websocket.DialOptions{HTTPHeader: h, HTTPClient: opts.HTTPClient})
	if err != nil {
		return nil, fmt.Errorf("maxc: подключение к %s: %w", opts.URL, err)
	}
	ws.SetReadLimit(readLimit)
	return newConn(wsWire{ws: ws}, opts), nil
}

// DialTCP — открыть мобильное TLS TCP-соединение (api2.oneme.ru:443).
func DialTCP(ctx context.Context, opts Options) (*Conn, error) {
	addr := opts.TCPAddr
	if addr == "" {
		addr = DefaultTCPAddr
	}
	tlsCfg := opts.TLSConfig
	if tlsCfg == nil {
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		pool.AppendCertsFromPEM(russianRootCA)
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			host = addr
		}
		tlsCfg = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12, ServerName: host}
	}
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: callTimeout, KeepAlive: 30 * time.Second}, Config: tlsCfg}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("maxc: tcp подключение к %s: %w", addr, err)
	}
	return newConn(tcpWire{conn: conn}, opts), nil
}

// Agent — User-Agent, которым представлено соединение (браузер веб-клиента).
// С ним же надо качать файлы: ссылки видео на okcdn подписаны под браузер
// (srcAg), с чужим User-Agent CDN отвечает 400 «10».
func (c *Conn) Agent() string {
	if c.opts.UserAgent != "" {
		return c.opts.UserAgent
	}
	return WebUserAgent("").HeaderUserAgent
}

// Done — закрывается вместе с соединением; причина — Err.
func (c *Conn) Done() <-chan struct{} { return c.done }

func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Close — закрыть соединение; ждущие ответа получат ErrClosed.
func (c *Conn) Close() error {
	c.fail(ErrClosed)
	return nil
}

func (c *Conn) fail(err error) {
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return
	}
	c.err = err
	for seq, ch := range c.pending {
		close(ch)
		delete(c.pending, seq)
	}
	c.mu.Unlock()
	c.cancel()
	_ = c.tr.Close()
	c.evMu.Lock()
	c.evCond.Broadcast()
	c.evMu.Unlock()
	close(c.done)
}

// Invoke — запрос и ответ на него. out — указатель на структуру с тегами
// json (или nil). Отказ сервера — *Error.
func (c *Conn) Invoke(ctx context.Context, opcode uint16, payload, out any) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, callTimeout)
		defer cancel()
	}
	if payload == nil {
		payload = map[string]any{}
	}
	ch := make(chan Frame, 1)
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return c.err
	}
	seq := c.nextSeq()
	c.pending[seq] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, seq)
		c.mu.Unlock()
	}()

	data, err := encodeFrame(CmdRequest, seq, opcode, payload)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	err = c.tr.WriteFrame(ctx, data)
	c.wmu.Unlock()
	if err != nil {
		c.fail(fmt.Errorf("maxc: запись: %w", err))
		return c.Err()
	}
	select {
	case f, ok := <-ch:
		if !ok {
			return c.Err()
		}
		if f.Cmd == CmdError {
			e := &Error{Opcode: opcode}
			_ = f.Decode(e)
			return e
		}
		if out != nil {
			if err := f.Decode(out); err != nil {
				return fmt.Errorf("maxc: ответ на opcode %d: %w", opcode, err)
			}
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("maxc: нет ответа на opcode %d: %w", opcode, ctx.Err())
	}
}

// nextSeq — следующий свободный номер запроса (под c.mu).
func (c *Conn) nextSeq() uint16 {
	for {
		c.seq++
		if _, busy := c.pending[c.seq]; !busy {
			return c.seq
		}
	}
}

func (c *Conn) readLoop(ctx context.Context) {
	for {
		frames, err := c.tr.ReadFrames(ctx)
		for _, f := range frames {
			c.route(f)
		}
		if err != nil {
			c.fail(err)
			return
		}
	}
}

func (c *Conn) route(f Frame) {
	c.notifyWaits(f)
	if f.Cmd == CmdResponse || f.Cmd == CmdError {
		c.mu.Lock()
		ch := c.pending[f.Seq]
		delete(c.pending, f.Seq)
		c.mu.Unlock()
		if ch != nil {
			ch <- f
			return
		}
	}
	c.evMu.Lock()
	c.events = append(c.events, f)
	c.evCond.Signal()
	c.evMu.Unlock()
}

// dispatch — события по одному в порядке прихода.
func (c *Conn) dispatch() {
	for {
		c.evMu.Lock()
		for len(c.events) == 0 && c.Err() == nil {
			c.evCond.Wait()
		}
		if len(c.events) == 0 {
			c.evMu.Unlock()
			return
		}
		f := c.events[0]
		c.events = c.events[1:]
		c.evMu.Unlock()
		if c.opts.OnEvent != nil {
			c.opts.OnEvent(f)
		}
	}
}

func (c *Conn) pingLoop(ctx context.Context) {
	t := time.NewTicker(pingEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		pctx, cancel := context.WithTimeout(ctx, callTimeout)
		err := c.Invoke(pctx, OpPing, map[string]any{"interactive": c.opts.Interactive}, nil)
		cancel()
		if err != nil && ctx.Err() == nil {
			c.fail(fmt.Errorf("maxc: пинг: %w", err))
			return
		}
	}
}

// waitFor — канал, куда придёт событие с ключом key (см. notifyWaits).
func (c *Conn) waitFor(key string) <-chan Frame {
	ch := make(chan Frame, 1)
	c.waitMu.Lock()
	if c.waits == nil {
		c.waits = map[string]chan Frame{}
	}
	c.waits[key] = ch
	c.waitMu.Unlock()
	return ch
}

func (c *Conn) stopWait(key string) {
	c.waitMu.Lock()
	delete(c.waits, key)
	c.waitMu.Unlock()
}

// notifyWaits — событие, которого ждут: вложение обработано (136) или
// готова расшифровка голосового (293).
func (c *Conn) notifyWaits(f Frame) {
	if f.Cmd != CmdRequest || (f.Opcode != OpNotifAttach && f.Opcode != OpNotifTranscript) {
		return
	}
	var p struct {
		FileID    ID    `json:"fileId"`
		VideoID   ID    `json:"videoId"`
		AudioID   ID    `json:"audioId"`
		ChatID    int64 `json:"chatId"`
		MessageID ID    `json:"messageId"`
	}
	if f.Decode(&p) != nil {
		return
	}
	var keys []string
	if f.Opcode == OpNotifTranscript {
		keys = append(keys, fmt.Sprintf("transcript:%d:%d", p.ChatID, p.MessageID))
	} else {
		for kind, id := range map[string]ID{"file": p.FileID, "video": p.VideoID, "audio": p.AudioID} {
			if id != 0 {
				keys = append(keys, fmt.Sprintf("%s:%d", kind, id))
			}
		}
	}
	c.waitMu.Lock()
	defer c.waitMu.Unlock()
	for _, k := range keys {
		if ch := c.waits[k]; ch != nil {
			select {
			case ch <- f:
			default:
			}
		}
	}
}
