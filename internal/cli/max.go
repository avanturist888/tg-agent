package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/skip2/go-qrcode"
	"golang.org/x/term"

	"tgagent/internal/config"
	"tgagent/internal/core"
	"tgagent/internal/maxc"
	"tgagent/internal/service"
	"tgagent/internal/upstream"
)

const maxUsage = `tg max — аккаунт в мессенджере MAX (вход как веб-клиент, web.max.ru).

  tg max login          вход по QR: отсканировать в приложении MAX на телефоне;
                        облачный пароль спросит здесь же, скрытым вводом
  tg max import [файл]  перенести сессию PyMax (по умолчанию data\max\pymax-web.db)
  tg max status         жив ли вход: профиль и число чатов (--chats — список)
  tg max inspect [--limit N] [--] <id>
                        структура attaches последних сообщений разрешённого чата (без текста/секретов)

Сессия — data\max\session.json: это полный доступ к аккаунту, никому не давать.`

func cmdMax(ctx context.Context, args []string) int {
	sub := ""
	if len(args) > 0 {
		sub, args = args[0], args[1:]
	}
	switch sub {
	case "login":
		return maxLogin(ctx, args)
	case "import":
		return maxImport(ctx, args)
	case "status", "":
		return maxStatus(ctx, args)
	case "inspect":
		return maxInspect(ctx, args)
	case "-h", "--help", "help":
		fmt.Println(maxUsage)
		return 0
	}
	fmt.Fprintln(os.Stderr, maxUsage)
	return 2
}

func maxDir() string         { return filepath.Dir(core.MaxSessionPath()) }
func maxSessionPath() string { return core.MaxSessionPath() }

var semver = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

// maxWebVersion — версия веб-клиента, которую видело слежение за
// обновлениями (состояние upstream в state.db); не видело — запасная.
func maxWebVersion() string {
	st, err := upstream.Load(config.DataPath())
	if err == nil {
		if ss := st.Sources[upstream.MaxWeb.ID]; ss != nil && semver.MatchString(ss.Values["app_version"]) {
			return ss.Values["app_version"]
		}
	}
	return maxc.FallbackWebVersion
}

func maxLogin(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("max login", flag.ContinueOnError)
	force := fs.Bool("force", false, "войти заново, даже если сессия есть")
	if _, err := parse(fs, args); err != nil {
		return 2
	}
	if old, err := maxc.LoadSession(maxSessionPath()); err == nil && !*force {
		fmt.Printf("Вход в MAX уже есть (с %s). Проверить — tg max status; войти заново — tg max login --force.\n",
			old.Created.Local().Format("02.01.2006 15:04"))
		return 0
	}
	sess := &maxc.Session{DeviceID: maxc.NewDeviceID(), UserAgent: maxc.WebUserAgent(maxWebVersion()), Source: "qr"}
	qrPath := filepath.Join(maxDir(), "qr.png")
	defer os.Remove(qrPath)
	in := bufio.NewReader(os.Stdin)

	for attempt := 1; ; attempt++ {
		c, err := maxc.Dial(ctx, maxc.Options{UserAgent: sess.UserAgent.HeaderUserAgent})
		if err != nil {
			return fail(err)
		}
		if err := c.Handshake(ctx, sess.UserAgent, sess.DeviceID); err != nil {
			c.Close()
			return fail(err)
		}
		token, err := c.LoginQR(ctx, func(q maxc.QR) error { return showQR(q, qrPath) }, func(hint string, prev error) (string, error) {
			if prev != nil {
				fmt.Println("Пароль не принят:", prev)
			}
			return askMaxPassword(in, hint)
		})
		if errors.Is(err, maxc.ErrQRExpired) && attempt < 10 {
			c.Close()
			fmt.Println("\nQR-код истёк — вот новый.")
			continue
		}
		if err != nil {
			c.Close()
			return fail(err)
		}
		r, err := c.Login(ctx, token)
		c.Close()
		if err != nil {
			return fail(err)
		}
		sess.Token, sess.UserID, sess.Created = token, r.Profile.Contact.ID, time.Now()
		if err := sess.Save(maxSessionPath()); err != nil {
			return fail(err)
		}
		fmt.Printf("\nВход в MAX выполнен: %s, чатов %d. Сессия — %s\n",
			r.Profile.Contact.DisplayName(), len(r.Chats), maxSessionPath())
		return 0
	}
}

// showQR — QR в консоли и картинкой рядом с сессией.
func showQR(q maxc.QR, png string) error {
	code, err := qrcode.New(q.Link, qrcode.Medium)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(png), 0o700); err != nil {
		return err
	}
	if err := code.WriteFile(320, png); err != nil {
		return err
	}
	fmt.Println(code.ToSmallString(false))
	fmt.Printf("Отсканируй QR-код в приложении MAX на телефоне.\n"+
		"Плохо видно — открой картинку: %s\nКод действует до %s.\n", png, q.ExpiresAt().Format("15:04:05"))
	return nil
}

func askMaxPassword(in *bufio.Reader, hint string) (string, error) {
	if hint != "" {
		fmt.Printf("Подсказка к паролю: %s\n", hint)
	}
	fmt.Print("Облачный пароль MAX: ")
	if term.IsTerminal(int(os.Stdin.Fd())) {
		raw, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		return string(raw), err
	}
	line, err := in.ReadString('\n')
	return strings.TrimSpace(line), err
}

func maxImport(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("max import", flag.ContinueOnError)
	force := fs.Bool("force", false, "заменить имеющуюся сессию")
	rest, err := parse(fs, args)
	if err != nil {
		return 2
	}
	src := filepath.Join(maxDir(), "pymax-web.db")
	if len(rest) > 0 {
		src = rest[0]
	}
	if _, err := maxc.LoadSession(maxSessionPath()); err == nil && !*force {
		fmt.Println("Сессия MAX уже есть; заменить — tg max import --force.")
		return 1
	}
	sess, err := maxc.ImportPyMax(ctx, src)
	if err != nil {
		return fail(err)
	}
	cctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	c, r, err := maxc.Open(cctx, sess, maxc.Options{})
	if err != nil {
		return fail(fmt.Errorf("сессия из %s не подошла: %w", src, err))
	}
	c.Close()
	if r.Token != "" {
		sess.Token = r.Token
	}
	sess.UserID = r.Profile.Contact.ID
	if err := sess.Save(maxSessionPath()); err != nil {
		return fail(err)
	}
	fmt.Printf("Сессия PyMax перенесена: %s, чатов %d. Теперь она — %s\n",
		r.Profile.Contact.DisplayName(), len(r.Chats), maxSessionPath())
	return 0
}

func maxStatus(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("max status", flag.ContinueOnError)
	list := fs.Bool("chats", false, "показать чаты")
	if _, err := parse(fs, args); err != nil {
		return 2
	}
	sess, err := maxc.LoadSession(maxSessionPath())
	if err != nil {
		return fail(err)
	}
	cctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	// служба держит соединение — спросить её, а не открывать второе с тем же токеном
	var st core.MaxStatus
	switch err := service.Do(cctx, "max_status", nil, &st); {
	case err == nil:
		state := "на связи"
		if !st.Connected {
			state = "нет связи (переподключается)"
		}
		fmt.Printf("MAX: %s (id %d) — служба %s, чатов %d.\n", st.Name, st.UserID, state, st.Chats)
		if *list {
			fmt.Println("Список чатов при работающей службе: tg --profile " + config.Profile() + " dialogs")
		}
		return 0
	case !errors.Is(err, core.ErrNoMax) && !strings.Contains(err.Error(), core.ErrNoMax.Error()):
		return fail(err)
	}
	c, r, err := maxc.Open(cctx, sess, maxc.Options{})
	if errors.Is(err, maxc.ErrTokenRevoked) {
		fmt.Println("Сессия MAX завершена на стороне MAX (выход на телефоне или «со всех устройств»). Войти заново: tg max login --force")
		return 1
	}
	if err != nil {
		return fail(err)
	}
	c.Close()
	if r.Token != "" && r.Token != sess.Token {
		sess.Token = r.Token
		_ = sess.Save(maxSessionPath())
	}
	types := map[string]int{}
	for _, ch := range r.Chats {
		types[ch.Type]++
	}
	fmt.Printf("MAX: %s (id %d), вход с %s (%s), веб-клиент %s.\nЧатов: %d %v\n",
		r.Profile.Contact.DisplayName(), r.Profile.Contact.ID, sess.Created.Local().Format("02.01.2006 15:04"),
		sess.Source, sess.UserAgent.AppVersion, len(r.Chats), types)
	if *list {
		chats := r.Chats
		sort.SliceStable(chats, func(i, j int) bool { return chats[i].LastEventTime > chats[j].LastEventTime })
		for _, ch := range chats {
			fmt.Printf("  %-20d %-8s %s\n", ch.ID, ch.Type, ch.Title)
		}
	}
	return 0
}

func maxInspect(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("max inspect", flag.ContinueOnError)
	limit := fs.Int("limit", 5, "сколько последних сообщений показать (1..20)")
	// Отрицательный chat_id (группы MAX) выглядит как флаг — отделяем через "--".
	var norm []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			norm = append(norm, args[i:]...)
			break
		}
		if len(args[i]) > 1 && args[i][0] == '-' {
			if _, err := strconv.ParseInt(args[i], 10, 64); err == nil {
				norm = append(norm, "--")
				norm = append(norm, args[i:]...)
				break
			}
		}
		norm = append(norm, args[i])
	}
	rest, err := parse(fs, norm)
	if err != nil {
		return 2
	}
	if len(rest) != 1 {
		fmt.Fprintln(os.Stderr, "Нужен числовой id чата MAX: tg --profile max max inspect [--limit 5] [--] <chat_id>")
		return 2
	}
	chatID, err := strconv.ParseInt(strings.TrimSpace(rest[0]), 10, 64)
	if err != nil {
		return fail(fmt.Errorf("некорректный chat_id %q: %w", rest[0], err))
	}
	var raw json.RawMessage
	if err := service.Do(ctx, "max_inspect", service.MaxInspectArgs{ChatID: chatID, Limit: *limit}, &raw); err != nil {
		return fail(err)
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		return fail(err)
	}
	buf.WriteByte('\n')
	_, _ = os.Stdout.Write(buf.Bytes())
	return 0
}
