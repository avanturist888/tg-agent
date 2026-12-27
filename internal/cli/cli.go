// Package cli — командная строка для владельца аккаунта. Агенты сюда не
// ходят — у них MCP.
package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/term"

	"tgagent/internal/accounts"
	"tgagent/internal/audit"
	"tgagent/internal/chatsfile"
	"tgagent/internal/config"
	"tgagent/internal/core"
	"tgagent/internal/inbox"
	"tgagent/internal/mcpproxy"
	"tgagent/internal/mcpserver"
	"tgagent/internal/omap"
	"tgagent/internal/outbox"
	"tgagent/internal/service"
	"tgagent/internal/store"
	"tgagent/internal/svc"
	"tgagent/internal/tgc"
)

// GUI — запуск окна управления (подставляется из cmd, чтобы cli не тянул WebView).
var GUI func(ctx context.Context, args []string) error

type command struct {
	name  string
	help  string
	run   func(ctx context.Context, args []string) int
	flags func(fs *flag.FlagSet)
}

func printJSON(v any) { fmt.Println(omap.Pretty(v)) }

func fail(err error) int {
	fmt.Fprintln(os.Stderr, "Ошибка:", err)
	return 1
}

// parse — флаги в любом месте строки, как у argparse: `allow x --send`.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return positional, nil
		}
		positional = append(positional, rest[0])
		args = rest[1:]
	}
}

func settings() (*config.Settings, error) { return config.Load() }

var commands []command

func init() {
	commands = []command{
		{name: "init", help: "заготовка профиля: tg --profile <имя> init [--phone +7…]", run: cmdInit},
		{name: "login", help: "вход и сохранение сессии", run: cmdLogin},
		{name: "logout", help: "отозвать сессию на стороне Telegram", run: cmdLogout},
		{name: "whoami", help: "под каким аккаунтом работаем", run: cmdWhoami},
		{name: "dialogs", help: "все диалоги (вкл. архив) — искать чат по имени", run: cmdDialogs},
		{name: "allow", help: "добавить чат в белый список или поменять права", run: cmdAllow},
		{name: "deny", help: "убрать чат из белого списка", run: cmdDeny},
		{name: "chats", help: "что разрешено агентам (+ непрочитанные)", run: cmdChats},
		{name: "read", help: "прочитать чат", run: cmdRead},
		{name: "bot-token", help: "токен бота из ответа BotFather — только в трубу: tg bot-token botfather | …", run: cmdBotToken},
		{name: "drafts", help: "очередь черновиков от агентов", run: cmdDrafts},
		{name: "cleanup-saved-file", help: "удалить свой файл из Избранного по draft_id (не старше часа)", run: cmdCleanupSavedFile},
		{name: "pending", help: "что ждёт нажатия кнопки", run: cmdPending},
		{name: "serve", help: "служба: соединение с Telegram, ленты, кнопки бота (её запускает Планировщик)", run: cmdServe},
		{name: "approvals", help: "--once: разобрать накопившиеся нажатия без службы", run: cmdApprovals},
		{name: "approve", help: "подтвердить отправку (--send — и отправить)", run: cmdApprove},
		{name: "reject", help: "отменить черновик", run: cmdReject},
		{name: "send", help: "отправить подтверждённый черновик вручную", run: cmdSend},
		{name: "watch", help: "подписка: «alias id» на каждое новое сообщение (для Monitor)", run: cmdWatch},
		{name: "feeds", help: "состояние лент новых сообщений", run: cmdFeeds},
		{name: "doctor", help: "проверить конфигурацию", run: cmdDoctor},
		{name: "mcp", help: "MCP-сервер для Claude Code (stdio)", run: cmdMCP},
		{name: "t3", help: "окружения T3 Code в контейнерах и треды шлюза (tg t3 help)", run: cmdT3},
		{name: "max", help: "аккаунт MAX: вход по QR, перенос из PyMax, состояние (tg max help)", run: cmdMax},
		{name: "wa", help: "аккаунт WhatsApp: связать устройство (QR или код), состояние (tg wa help)", run: cmdWA},
		{name: "updates", help: "карточки обновлений MAX: что ждёт разбора, ack — разобрано (tg updates help)", run: cmdUpdates},
		{name: "agents", help: "агенты из контейнеров: MCP по HTTP (--new-token — токен для .env)", run: cmdAgents},
		{name: "gui", help: "окно управления: чаты, черновики, настройки", run: cmdGUI},
		// служебные: их запускает сама программа
		{name: "tool-list", run: cmdToolList},
		{name: "tool-call", run: cmdToolCall},
		{name: "send-due", run: cmdSendDue},
		{name: "send-card", run: cmdSendCard},
		{name: "op", run: cmdOp},
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "tg-agent — доступ агентов Claude Code к Telegram по белому списку чатов.\n\n"+
		"Профиль (второй аккаунт): tg --profile <имя> <команда> или TG_PROFILE=<имя>.\n\nКоманды:")
	for _, c := range commands {
		if c.help != "" {
			fmt.Fprintf(os.Stderr, "  %-10s %s\n", c.name, c.help)
		}
	}
}

// takeProfile — вынуть --profile <имя> (или --profile=<имя>) из любого места
// строки: у команд такого флага нет, а писать его удобно где угодно.
func takeProfile(args []string) (rest []string, name string, set bool, err error) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if v, ok := strings.CutPrefix(a, "--profile="); ok {
			name, set = v, true
			continue
		}
		if a == "--profile" || a == "-profile" {
			if i+1 >= len(args) {
				return nil, "", false, errors.New("--profile: нужно имя профиля")
			}
			i++
			name, set = args[i], true
			continue
		}
		rest = append(rest, a)
	}
	return rest, name, set, nil
}

// Main — точка входа; возвращает код выхода.
func Main(args []string) int {
	args, name, set, err := takeProfile(args)
	if err != nil {
		return fail(err)
	}
	if set {
		if err := config.SetProfile(name); err != nil {
			return fail(err)
		}
	} else if err := config.SetProfile(config.Profile()); err != nil { // из TG_PROFILE
		return fail(err)
	}
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		usage()
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	for _, c := range commands {
		if c.name == args[0] {
			return c.run(ctx, args[1:])
		}
	}
	fmt.Fprintf(os.Stderr, "Неизвестная команда: %s\n\n", args[0])
	usage()
	return 2
}

// ── вход ─────────────────────────────────────────────────────────────────

type terminal struct {
	phone string
	in    *bufio.Reader
}

func (t *terminal) ask(prompt string) (string, error) {
	fmt.Print(prompt)
	line, err := t.in.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func (t *terminal) Phone(context.Context) (string, error) {
	if t.phone != "" {
		return t.phone, nil
	}
	return t.ask("Телефон (+7...): ")
}

func (t *terminal) Code(context.Context) (string, error) {
	return t.ask("Код из Telegram: ")
}

func (t *terminal) Password(context.Context) (string, error) {
	fmt.Print("Пароль двухфакторной защиты: ")
	if term.IsTerminal(int(os.Stdin.Fd())) {
		raw, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		return string(raw), err
	}
	line, err := t.in.ReadString('\n')
	return strings.TrimSpace(line), err
}

func cmdLogin(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	phone := fs.String("phone", "", "номер телефона")
	if _, err := parse(fs, args); err != nil {
		return 2
	}
	s, err := settings()
	if err != nil {
		return fail(err)
	}
	p := *phone
	if p == "" {
		p = s.Phone
	}
	if prof := config.Profile(); prof != "" {
		fmt.Printf("Профиль %s: вход в аккаунт Telegram этого профиля.\n", prof)
		fmt.Printf("  Сессия ляжет в %s; основной профиль и его сессия не затрагиваются.\n", s.SessionPath)
		if p == "" {
			fmt.Printf("  Номер не задан в %s (TG_PHONE) — введи его сейчас, в международном формате.\n", config.EnvPath())
		} else {
			fmt.Printf("  Номер: %s (из %s или --phone).\n", p, config.EnvPath())
		}
		fmt.Println("  Код придёт в приложение Telegram этого аккаунта (или SMS). Если включена")
		fmt.Println("  двухфакторная защита, следом спросит пароль. Прервать — Ctrl+C.")
		fmt.Println()
	}
	term := &terminal{phone: p, in: bufio.NewReader(os.Stdin)}
	if service.Up(ctx) {
		// сессию держит служба — вход идёт через неё
		if p == "" {
			if p, err = term.Phone(ctx); err != nil {
				return fail(err)
			}
		}
		var step tgc.LoginStep
		if err := service.Do(ctx, "login_begin", service.ValueArgs{Value: p}, &step); err != nil {
			return fail(err)
		}
		for step.Stage != "done" {
			var answer string
			if step.Stage == "need_password" {
				answer, err = term.Password(ctx)
			} else {
				answer, err = term.Code(ctx)
			}
			if err != nil {
				return fail(err)
			}
			if err := service.Do(ctx, "login_answer", service.ValueArgs{Value: answer}, &step); err != nil {
				return fail(err)
			}
		}
		fmt.Printf("Готово. Аккаунт: %s\n", step.User)
		return 0
	}
	me, err := tgc.Login(ctx, s, term)
	if err != nil {
		return fail(err)
	}
	_ = audit.Log(s.AuditPath(), "login", "user_id", me.ID, "username", me.Username)
	fmt.Printf("Готово. Сессия сохранена: %s\n", s.SessionPath)
	username := me.Username
	if username == "" {
		username = "—"
	}
	fmt.Printf("Аккаунт: %s @%s (id %d)\n", me.FirstName, username, me.ID)
	return 0
}

func cmdLogout(ctx context.Context, args []string) int {
	s, err := settings()
	if err != nil {
		return fail(err)
	}
	if service.Up(ctx) {
		if err := service.Do(ctx, "logout", nil, nil); err != nil {
			return fail(err)
		}
	} else {
		if err := tgc.Logout(ctx, s); err != nil {
			return fail(err)
		}
		_ = audit.Log(s.AuditPath(), "logout")
	}
	fmt.Println("Сессия отозвана на стороне Telegram.")
	return 0
}

func cmdWhoami(ctx context.Context, args []string) int {
	s, err := settings()
	if err != nil {
		return fail(err)
	}
	var me service.Self
	if err := service.Do(ctx, "self", nil, &me); err != nil {
		return fail(err)
	}
	var username any
	if me.Username != "" {
		username = me.Username
	}
	printJSON(omap.New().Set("id", me.ID).Set("username", username).Set("name", me.FirstName).
		Set("session", s.SessionPath).Set("send_policy", s.SendPolicy).Set("chats_allowed", len(s.Chats)))
	return 0
}

// ── белый список ─────────────────────────────────────────────────────────

func cmdDialogs(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("dialogs", flag.ContinueOnError)
	filter := fs.String("filter", "", "подстрока в названии")
	limit := fs.Int("limit", 200, "сколько диалогов смотреть")
	if _, err := parse(fs, args); err != nil {
		return 2
	}
	s, err := settings()
	if err != nil {
		return fail(err)
	}
	_ = s
	var rows []tgc.DialogRow
	if err := service.Do(ctx, "dialogs", service.LimitArgs{Limit: *limit}, &rows); err != nil {
		return fail(err)
	}
	needle := strings.ToLower(*filter)
	shown := 0
	for _, r := range rows {
		if needle != "" && !strings.Contains(strings.ToLower(r.Title), needle) {
			continue
		}
		uname, flagArch := "", ""
		if r.Username != "" {
			uname = " @" + r.Username
		}
		if r.Archived {
			flagArch = " [архив]"
		}
		fmt.Printf("%16d  %-7s %s%s%s\n", r.ID, r.Kind, r.Title, uname, flagArch)
		shown++
	}
	if shown == 0 {
		fmt.Fprintln(os.Stderr, "Ничего не нашлось. Попробуй другой --filter или увеличь --limit.")
		return 1
	}
	fmt.Fprintf(os.Stderr, "\nНайдено: %d. Добавить в белый список: tg allow <alias> --id <id>\n", shown)
	return 0
}

func cmdAllow(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("allow", flag.ContinueOnError)
	id := fs.String("id", "", "id чата из tg dialogs, @username или me")
	match := fs.String("match", "", "найти чат по куску названия")
	title := fs.String("title", "", "название для людей")
	send := fs.Bool("send", false, "разрешить отправку (с подтверждением)")
	auto := fs.Bool("auto", false, "автоотправка без кнопки, с окном на отмену (вместе с --send)")
	noRead := fs.Bool("no-read", false, "запретить чтение")
	note := fs.String("note", "", "заметка для агента")
	limit := fs.Int("limit", 200, "сколько диалогов смотреть для --match")
	folder := fs.String("folder", "", "открыть папку целиком: id или название (alias не нужен)")
	public := fs.Bool("public-channels", false, "открыть все публичные каналы на чтение (alias не нужен)")
	manage := fs.Bool("manage-folders", false, "дать агентам право раскладывать чаты по папкам и архиву")
	pos, err := parse(fs, args)
	if err == nil && (*folder != "" || *public || *manage) && len(pos) == 0 {
		if *auto && !*send {
			fmt.Fprintln(os.Stderr, "--auto работает только вместе с --send.")
			return 2
		}
		return allowSet(*folder, *public, *manage, !*noRead, *send, *auto, *note)
	}
	if err != nil || len(pos) != 1 {
		fmt.Fprintln(os.Stderr, "Использование: tg allow <alias> [--id X | --match X] [--send [--auto]] [--no-read]\n"+
			"            tg allow --folder <id|название> [--send [--auto]]\n"+
			"            tg allow --public-channels\n"+
			"            tg allow --manage-folders")
		return 2
	}
	alias := pos[0]
	if *auto && !*send {
		fmt.Fprintln(os.Stderr, "--auto работает только вместе с --send.")
		return 2
	}
	var hasID, hasMatch bool
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "id":
			hasID = true
		case "match":
			hasMatch = true
		}
	})
	s, err := settings()
	if err != nil {
		return fail(err)
	}
	if rule, exists := findAlias(s, alias); exists && rule.Via != "" {
		if hasMatch || (hasID && !samePeer(rule.Peer, *id)) {
			fmt.Fprintf(os.Stderr, "Алиас '%s' уже занят другим чатом (из группы %s, peer %v).\n", alias, rule.Via, rule.Peer)
			return 1
		}
		// чат из группы: свои права — отдельным [[chat]] с тем же alias
		c := chatsfile.Chat{Alias: rule.Alias, Peer: rule.Peer, Title: rule.Title, Read: !*noRead, Send: *send, Auto: *auto, Note: *note}
		if err := chatsfile.Add(c); err != nil {
			return fail(err)
		}
		fmt.Printf("Чат был открыт группой (%s), теперь у него свои права:%s", rule.Via, chatsfile.Block(c))
		return 0
	}
	if _, exists := findAlias(s, alias); exists {
		if hasID || hasMatch {
			fmt.Fprintf(os.Stderr, "Алиас '%s' уже занят другим чатом.\n", alias)
			return 1
		}
		var notePtr *string
		if *note != "" {
			notePtr = note
		}
		if err := chatsfile.Update(alias, !*noRead, *send, *auto, nil, notePtr); err != nil {
			return fail(err)
		}
		fmt.Printf("Права '%s' обновлены: read = %t, send = %t, auto_send = %t\n", alias, !*noRead, *send, *send && *auto)
		return 0
	}

	var peer any
	name := *title
	if *id != "" {
		if n, err := strconv.ParseInt(*id, 10, 64); err == nil {
			peer = n
		} else {
			peer = *id
		}
	}
	if *match != "" {
		var rows []tgc.DialogRow
		if err := service.Do(ctx, "dialogs", service.LimitArgs{Limit: *limit}, &rows); err != nil {
			return fail(err)
		}
		needle := strings.ToLower(*match)
		var found []tgc.DialogRow
		for _, r := range rows {
			if strings.Contains(strings.ToLower(r.Title), needle) {
				found = append(found, r)
			}
		}
		switch {
		case len(found) == 0:
			fmt.Fprintf(os.Stderr, "По '%s' ничего не нашлось.\n", *match)
			return 1
		case len(found) > 1:
			fmt.Fprintln(os.Stderr, "Под запрос подходит несколько чатов — уточни --match или задай --id:")
			for _, r := range found[:min(10, len(found))] {
				fmt.Printf("  %16d  %-7s %s\n", r.ID, r.Kind, r.Title)
			}
			return 1
		}
		peer = found[0].ID
		if name == "" {
			name = found[0].Title
		}
	}
	if peer == nil {
		fmt.Fprintln(os.Stderr, "Нужен --id или --match.")
		return 1
	}
	c := chatsfile.Chat{Alias: alias, Peer: peer, Title: strings.ReplaceAll(name, `"`, "'"), Read: !*noRead, Send: *send, Auto: *auto, Note: *note}
	if err := chatsfile.Add(c); err != nil {
		return fail(err)
	}
	fmt.Printf("Добавлено в белый список:%s", chatsfile.Block(c))
	fmt.Println("Перезапускать ничего не нужно — сервер перечитает файл на следующем вызове.")
	return 0
}

// allowSet — tg allow --folder / --public-channels / --manage-folders.
func allowSet(folder string, public, manage, read, send, auto bool, note string) int {
	switch {
	case manage:
		if err := chatsfile.SetManageFolders(true); err != nil {
			return fail(err)
		}
		fmt.Println("Агенты могут раскладывать чаты по папкам и архиву ([manage] folders = true).")
	case public:
		if err := chatsfile.SetPublicChannels(true, note); err != nil {
			return fail(err)
		}
		fmt.Println("Публичные каналы открыты на чтение ([public_channels]). Служба соберёт список за минуту.")
	default:
		f := chatsfile.Folder{Read: read, Send: send, Auto: auto, Note: note}
		if _, err := strconv.Atoi(strings.TrimSpace(folder)); err == nil {
			f.ID = strings.TrimSpace(folder)
		} else {
			f.Name = strings.TrimSpace(folder)
		}
		if err := chatsfile.SetFolder(f); err != nil {
			return fail(err)
		}
		fmt.Printf("Папка %s открыта: read = %t, send = %t, auto_send = %t. Служба соберёт её чаты за минуту.\n",
			folder, read, send, send && auto)
	}
	return 0
}

func findAlias(s *config.Settings, alias string) (config.ChatRule, bool) {
	for a, r := range s.Chats {
		if strings.EqualFold(a, alias) {
			return r, true
		}
	}
	return config.ChatRule{}, false
}

// samePeer — совпадает ли --id из CLI с peer уже известного правила.
func samePeer(rulePeer any, rawID string) bool {
	rawID = strings.TrimSpace(rawID)
	if rawID == "" {
		return false
	}
	switch p := rulePeer.(type) {
	case int64:
		n, err := strconv.ParseInt(rawID, 10, 64)
		return err == nil && n == p
	case int:
		n, err := strconv.ParseInt(rawID, 10, 64)
		return err == nil && n == int64(p)
	case string:
		p = strings.TrimSpace(p)
		if pn, err := strconv.ParseInt(p, 10, 64); err == nil {
			n, err2 := strconv.ParseInt(rawID, 10, 64)
			return err2 == nil && n == pn
		}
		return strings.EqualFold(strings.TrimPrefix(p, "@"), strings.TrimPrefix(rawID, "@"))
	}
	return false
}

func cmdDeny(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("deny", flag.ContinueOnError)
	folder := fs.String("folder", "", "закрыть папку: id или название")
	public := fs.Bool("public-channels", false, "закрыть публичные каналы")
	manage := fs.Bool("manage-folders", false, "снять право раскладывать чаты по папкам")
	pos, err := parse(fs, args)
	if err == nil && len(pos) == 0 && (*folder != "" || *public || *manage) {
		switch {
		case *manage:
			err = chatsfile.SetManageFolders(false)
		case *public:
			err = chatsfile.SetPublicChannels(false, "")
		default:
			id, name := "", strings.TrimSpace(*folder)
			if _, e := strconv.Atoi(name); e == nil {
				id, name = name, ""
			}
			err = chatsfile.RemoveFolder(id, name)
		}
		if err != nil {
			return fail(err)
		}
		fmt.Println("Закрыто: агенты больше не видят эти чаты (кроме открытых своим [[chat]]).")
		return 0
	}
	if err != nil || len(pos) != 1 {
		fmt.Fprintln(os.Stderr, "Использование: tg deny <alias> | --folder <id|название> | --public-channels | --manage-folders")
		return 2
	}
	if err := chatsfile.Remove(pos[0]); err != nil {
		return fail(err)
	}
	fmt.Printf("Чат '%s' убран из белого списка.\n", pos[0])
	return 0
}

func cmdChats(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("chats", flag.ContinueOnError)
	status := fs.Bool("status", false, "непрочитанные и последнее сообщение")
	if _, err := parse(fs, args); err != nil {
		return 2
	}
	s, err := settings()
	if err != nil {
		return fail(err)
	}
	_ = s
	return runTool(ctx, "tg_list_chats", map[string]any{"with_status": *status})
}

// cmdBotToken печатает только токен (агентам через инструменты он не виден):
// его место — труба прямо в настройки, а не экран и не лог.
func cmdBotToken(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("bot-token", flag.ContinueOnError)
	limit := fs.Int("limit", 10, "сколько последних сообщений смотреть")
	pos, err := parse(fs, args)
	if err != nil || len(pos) != 1 {
		fmt.Fprintln(os.Stderr, "Использование: tg bot-token @бот | <куда положить токен>   (из хранилища, см. tg_bots)\n"+
			"            tg bot-token <alias чата> [--limit N] | …        (самый свежий токен в последних сообщениях)")
		return 2
	}
	if strings.HasPrefix(pos[0], "@") {
		if _, err := settings(); err != nil { // профиль и пути данных
			return fail(err)
		}
		tok, ok := core.VaultToken(pos[0])
		if !ok {
			fmt.Fprintf(os.Stderr, "Бота %s нет в хранилище — tg_botfather(action=\"token\", bot=%q) положит его туда.\n", pos[0], pos[0])
			return 1
		}
		fmt.Fprintf(os.Stderr, "токен %s из хранилища (в stdout, без перевода строки)\n", pos[0])
		fmt.Print(tok)
		return 0
	}
	var res service.BotToken
	if err := service.Do(ctx, "bot_token", service.BotTokenArgs{Chat: pos[0], Limit: *limit}, &res); err != nil {
		return fail(err)
	}
	fmt.Fprintf(os.Stderr, "токен из сообщения %d (в stdout, без перевода строки)\n", res.MessageID)
	fmt.Print(res.Token)
	return 0
}

func cmdRead(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("read", flag.ContinueOnError)
	limit := fs.Int("limit", 20, "сколько сообщений")
	search := fs.String("search", "", "поиск по тексту")
	pos, err := parse(fs, args)
	if err != nil || len(pos) != 1 {
		fmt.Fprintln(os.Stderr, "Использование: tg read <alias> [--limit N] [--search x]")
		return 2
	}
	s, err := settings()
	if err != nil {
		return fail(err)
	}
	_ = s
	if *search != "" {
		return runTool(ctx, "tg_search_chat", map[string]any{"chat": pos[0], "query": *search, "limit": *limit})
	}
	return runTool(ctx, "tg_read_chat", map[string]any{"chat": pos[0], "limit": *limit})
}

// ── черновики ────────────────────────────────────────────────────────────

func cmdDrafts(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("drafts", flag.ContinueOnError)
	status := fs.String("status", "", "pending / approved / scheduled / sent / cancelled / expired")
	limit := fs.Int("limit", 0, "максимум завершённых черновиков для --json (0 — все, до 200)")
	asJSON := fs.Bool("json", false, "вывести JSON")
	if _, err := parse(fs, args); err != nil {
		return 2
	}
	s, err := settings()
	if err != nil {
		return fail(err)
	}
	if *asJSON {
		lim := *limit
		if lim == 0 {
			lim = core.MaxListDraftsLimit
		}
		out, err := core.ListDraftsLimit(s, *status, lim)
		if err != nil {
			return fail(err)
		}
		printJSON(out)
		return 0
	}
	drafts, err := outbox.New(s.DataDir()).List(*status)
	if err != nil {
		return fail(err)
	}
	if len(drafts) == 0 {
		fmt.Println("Черновиков нет.")
		return 0
	}
	for _, d := range drafts {
		fmt.Printf("[%s] %s → %s  (истекает %s)\n", d.Status, d.ID, d.Chat, d.ExpiresAt)
		for _, line := range strings.Split(d.Text, "\n") {
			fmt.Println("    " + line)
		}
		fmt.Println()
	}
	return 0
}

func cmdPending(ctx context.Context, args []string) int {
	s, err := settings()
	if err != nil {
		return fail(err)
	}
	rows, err := core.PendingSummary(s)
	if err != nil {
		return fail(err)
	}
	if len(rows) == 0 {
		fmt.Println("Ничего не ждёт подтверждения.")
		return 0
	}
	for _, d := range rows {
		card := "карточки нет"
		if d.BotMessageID != nil {
			card = "карточка в боте"
		}
		fmt.Printf("%s → %s  (%s, создан %s)\n", d.ID, d.Chat, card, d.CreatedAt)
		for _, line := range strings.Split(d.Text, "\n") {
			fmt.Println("    " + line)
		}
		fmt.Println()
	}
	return 0
}

func cmdApprove(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("approve", flag.ContinueOnError)
	send := fs.Bool("send", false, "сразу и отправить")
	pos, err := parse(fs, args)
	if err != nil || len(pos) != 1 {
		fmt.Fprintln(os.Stderr, "Использование: tg approve <draft_id> [--send]")
		return 2
	}
	s, err := settings()
	if err != nil {
		return fail(err)
	}
	box := outbox.New(s.DataDir())
	d, err := box.Get(pos[0])
	if err != nil {
		return fail(err)
	}
	if d.Leave != nil {
		return fail(errors.New("выход из каналов и групп подтверждается только кнопкой «Выйти» в боте " +
			"подтверждений — tg approve его не одобряет (отменить — tg reject " + d.ID + ")"))
	}
	fmt.Printf("Чат: %s\n--- текст ---\n%s\n-------------\n", d.Chat, d.Text)
	if d.Status != outbox.Pending {
		fmt.Printf("Статус: %s — подтверждать нечего.\n", d.Status)
		return 1
	}
	if _, err := box.Approve(pos[0], "human"); err != nil {
		return fail(err)
	}
	_ = audit.Log(s.AuditPath(), "approve", "draft_id", pos[0], "chat", d.Chat, "by", "human")
	fmt.Println("Подтверждено:", pos[0])
	if *send {
		return runTool(ctx, "tg_send_draft", map[string]any{"draft_id": pos[0], "user_confirmation": "tg approve --send"})
	} else {
		fmt.Println("Агент может отправить его через tg_send_draft (или запусти `tg send <id>`).")
	}
	return 0
}

func cmdReject(ctx context.Context, args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "Использование: tg reject <draft_id>")
		return 2
	}
	s, err := settings()
	if err != nil {
		return fail(err)
	}
	out, err := core.CancelDraft(ctx, s, args[0], "human")
	if err != nil {
		return fail(err)
	}
	printJSON(out)
	return 0
}

func cmdSend(ctx context.Context, args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "Использование: tg send <draft_id>")
		return 2
	}
	s, err := settings()
	if err != nil {
		return fail(err)
	}
	_ = s
	return runTool(ctx, "tg_send_draft", map[string]any{"draft_id": args[0], "user_confirmation": "cli send by owner"})
}

// ── служба и ленты ────────────────────────────────────────────────────

func cmdApprovals(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("approvals", flag.ContinueOnError)
	once := fs.Bool("once", false, "разобрать накопившиеся нажатия и выйти")
	if _, err := parse(fs, args); err != nil {
		return 2
	}
	s, err := settings()
	if err != nil {
		return fail(err)
	}
	if !s.BotReady() {
		fmt.Fprintln(os.Stderr, "Бот подтверждений не настроен: нет токена или chat_id.")
		return 1
	}
	if *once {
		if service.Up(ctx) {
			fmt.Println("Кнопки разбирает служба — разбирать вручную нечего.")
			return 0
		}
		n, err := core.SweepOnce(ctx, s)
		if err != nil {
			return fail(err)
		}
		fmt.Println("Разобрано накопившихся нажатий:", n)
		return 0
	}
	if err := service.Run(ctx, config.Load); err != nil && !errors.Is(err, context.Canceled) {
		return fail(err)
	}
	return 0
}

func cmdWatch(ctx context.Context, args []string) int {
	s, err := settings()
	if err != nil {
		return fail(err)
	}
	// --after <id>: сразу выдать сообщения новее id — подписка перезапущена без
	// пропусков. Флаг может стоять и после alias, поэтому разбираем сами.
	var aliases []string
	after := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		val, isFlag := strings.CutPrefix(a, "--after=")
		if a == "--after" {
			if i+1 < len(args) {
				i++
				val = args[i]
			}
			isFlag = true
		}
		if !isFlag {
			aliases = append(aliases, a)
			continue
		}
		n, err := strconv.Atoi(val)
		if err != nil {
			return fail(&core.Bad{Msg: "--after: нужен id сообщения (число)"})
		}
		after = n
	}
	if err := core.Watch(ctx, s, aliases, after, os.Stdout); err != nil {
		return fail(err)
	}
	return 0
}

func cmdFeeds(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("feeds", flag.ContinueOnError)
	poll := fs.Bool("poll", false, "сделать один проход сейчас")
	if _, err := parse(fs, args); err != nil {
		return 2
	}
	s, err := settings()
	if err != nil {
		return fail(err)
	}
	if *poll {
		var added map[string]int
		if err := service.Do(ctx, "poll", nil, &added); err != nil {
			return fail(err)
		}
		if len(added) == 0 {
			fmt.Println("добавлено: ничего нового")
		} else {
			fmt.Println("добавлено:", added)
		}
	}
	for _, r := range s.Rules() {
		if r.Read {
			fmt.Printf("  %-28s последний id %d\n", r.Alias, core.FeedLast(s, r.Alias))
		}
	}
	return 0
}

func cmdMCP(ctx context.Context, args []string) int {
	run := mcpproxy.Run // вызовы — в службу или в свежую сборку, без перезапуска сессий
	if len(args) > 0 && args[0] == "--direct" {
		run = mcpserver.Run
	}
	if err := run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "mcp:", err)
		return 1
	}
	return 0
}

func cmdServe(ctx context.Context, args []string) int {
	run := service.Supervise // надзиратель: поднимает упавший рабочий процесс
	if len(args) > 0 && args[0] == service.WorkerArg {
		run = service.Run
	}
	if err := run(ctx, config.Load); err != nil && !errors.Is(err, context.Canceled) {
		return fail(err)
	}
	return 0
}

func cmdToolList(ctx context.Context, args []string) int {
	var tools []*mcp.Tool
	if err := service.Do(ctx, "tools", nil, &tools); err != nil {
		return fail(err)
	}
	return writeJSON(tools)
}

func cmdToolCall(ctx context.Context, args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "Использование: tg tool-call <инструмент> < аргументы.json")
		return 2
	}
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		return fail(err)
	}
	var res mcp.CallToolResult
	// запущены из сессии агента (Claude Code, Antigravity, Codex) — передаём её
	// идентификатор службе для tg_subscribe и проверки projects (по базе T3, не по cwd)
	ta := service.ToolArgs{Name: args[0], Args: json.RawMessage(raw), Agent: inbox.FromEnv()}
	if ta.Agent == nil {
		ta.Meta = inbox.MetaFromEnv()
	}
	if err := service.Do(ctx, "tool", ta, &res); err != nil {
		res = *mcpserver.Failed(err)
	}
	return writeJSON(&res)
}

func cmdCleanupSavedFile(ctx context.Context, args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "Использование: tg cleanup-saved-file <draft_id>")
		return 2
	}
	var res json.RawMessage
	if err := service.Do(ctx, "cleanup_saved_file", service.DraftArgs{ID: args[0]}, &res); err != nil {
		return fail(err)
	}
	return writeJSON(res)
}

// cmdOp — операция службы на месте: так её вызывает служба другого
// аккаунта, когда службы этого аккаунта нет (internal/accounts).
func cmdOp(ctx context.Context, args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "Использование: tg op <операция> < аргументы.json")
		return 2
	}
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		return fail(err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = []byte("null")
	}
	var rep accounts.Reply
	if err := service.Do(ctx, args[0], json.RawMessage(raw), &rep.Result); err != nil {
		rep.Result = nil
		rep.Error = &svc.Error{Kind: mcpserver.ErrorKind(err), Message: err.Error()}
	}
	return writeJSON(&rep)
}

// cmdSendDue — дослать автоотправку в срок, когда службы нет.
func cmdSendDue(ctx context.Context, args []string) int {
	if err := core.SendDueLoop(ctx, config.Load); err != nil && !errors.Is(err, context.Canceled) {
		return fail(err)
	}
	return 0
}

func cmdSendCard(ctx context.Context, args []string) int {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "Использование: tg send-card <draft_id> [--pin]")
		return 2
	}
	pin := false
	for _, a := range args[1:] {
		if a == "--pin" {
			pin = true
		}
	}
	if err := core.SendDraftCardNow(ctx, config.Load, args[0], pin); err != nil && !errors.Is(err, context.Canceled) {
		return fail(err)
	}
	return 0
}

func writeJSON(v any) int {
	if err := json.NewEncoder(os.Stdout).Encode(v); err != nil {
		return fail(err)
	}
	return 0
}

// runTool — инструмент агента (через службу или на месте); печатает его ответ.
func runTool(ctx context.Context, name string, args map[string]any) int {
	raw, _ := json.Marshal(args)
	var res mcp.CallToolResult
	if err := service.Do(ctx, "tool", service.ToolArgs{Name: name, Args: raw}, &res); err != nil {
		return fail(err)
	}
	code := 0
	if res.IsError {
		code = 1
	}
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			fmt.Println(t.Text)
			var probe struct {
				Error string `json:"error"`
			}
			if json.Unmarshal([]byte(t.Text), &probe) == nil && probe.Error != "" {
				code = 1
			}
		}
	}
	return code
}

func cmdGUI(ctx context.Context, args []string) int {
	if GUI == nil {
		fmt.Fprintln(os.Stderr, "Эта сборка без окна управления.")
		return 1
	}
	if err := GUI(ctx, args); err != nil {
		return fail(err)
	}
	return 0
}

// ── doctor ───────────────────────────────────────────────────────────────

const exampleAPIID = 1234567

func cmdDoctor(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	offline := fs.Bool("offline", false, "не обращаться к Telegram")
	if _, err := parse(fs, args); err != nil {
		return 2
	}
	var problems []string
	s, err := settings()
	if err != nil {
		fmt.Println("[x]", err)
		return 1
	}
	fmt.Printf("[v] .env прочитан, сеть %s, api_id=%d, корень %s\n", core.NetName(s.Network), s.APIID, config.Root)
	if p := config.Profile(); p != "" {
		fmt.Printf("[v] профиль %s: %s\n", p, config.Home())
	}
	if s.APIID == exampleAPIID {
		problems = append(problems, "в .env остались значения-заглушки из .env.example — впиши свои с my.telegram.org")
	}
	if db, err := store.Open(s.DataDir()); err != nil {
		fmt.Println("[x] база состояния:", err)
		problems = append(problems, "база состояния data/state.db не открывается — черновики, подписки и ленты недоступны")
	} else {
		fmt.Printf("[v] база состояния: %s (схема %d)\n", filepath.Join(db.Dir, store.FileName), store.Version())
	}
	up := service.Up(ctx)
	var status service.Status
	if up {
		_ = service.Do(ctx, "status", nil, &status)
		fmt.Printf("[v] служба запущена: сборка %s, pid %d, с %s\n", status.Build, status.PID, status.Started.Local().Format("02.01 15:04"))
	} else {
		fmt.Println("[?] служба не запущена — всё работает напрямую, но без лент в реальном времени и без кнопок, пока агент не ждёт")
		hint := "scripts\\install-task.ps1"
		if p := config.Profile(); p != "" {
			hint += " -Profile " + p
		}
		problems = append(problems, "служба не запущена — "+hint+" ставит её в автозапуск")
	}
	var chk service.Check
	switch {
	case *offline:
		fmt.Printf("[?] сессия: %s (проверка пропущена, --offline)\n", s.SessionPath)
	case s.APIID == exampleAPIID:
		fmt.Println("[?] сессия: не проверяю, пока не заданы настоящие ключи")
	default:
		if err := service.Do(ctx, "check", nil, &chk); err != nil {
			fmt.Printf("[x] сессия: не удалось проверить (%v)\n", err)
			problems = append(problems, "Telegram не ответил на проверку сессии")
			break
		}
		switch {
		case chk.Session == "ok" && !s.IsTelegram():
			fmt.Printf("[v] вход в %s: %s\n", core.NetName(s.Network), chk.User.FirstName)
		case chk.Session == "ok":
			u := chk.User.Username
			if u == "" {
				u = "—"
			}
			fmt.Printf("[v] авторизован: %s @%s (id %d)\n", chk.User.FirstName, u, chk.User.ID)
		case chk.Session == "not_logged_in" && s.IsWA():
			fmt.Println("[x] WhatsApp: устройство не связано")
			problems = append(problems, "аккаунт не подключён — владелец связывает устройство: tg --profile "+config.Profile()+" wa login")
		case chk.Session == "not_logged_in" && s.IsMAX():
			fmt.Println("[x] MAX: входа нет")
			problems = append(problems, "аккаунт не подключён — tg --profile "+config.Profile()+" max login")
		case chk.Session == "not_logged_in":
			fmt.Println("[x] сессия:", s.SessionPath)
			problems = append(problems, "аккаунт не подключён — выполни `tg login` или войди в окне управления")
		default:
			fmt.Printf("[x] сессия: не удалось проверить (%s)\n", chk.SessionError)
			problems = append(problems, "Telegram не ответил на проверку сессии")
		}
		if off := chk.ClockOffset; off > 2 || off < -2 {
			fmt.Printf("[?] часы компьютера расходятся с Telegram на %.0f с (учтено)\n", -off)
		}
	}
	fmt.Println("[v] политика отправки:", s.SendPolicy)
	if s.SendPolicy == "bot_approval" {
		switch {
		case *offline:
			fmt.Printf("[?] бот подтверждений: chat %d (не проверяю, --offline)\n", s.ApprovalChatID)
		case chk.Bot != "":
			fmt.Printf("[v] бот подтверждений: %s → chat %d\n", chk.Bot, s.ApprovalChatID)
		case chk.BotError != "":
			fmt.Println("[x] бот подтверждений:", chk.BotError)
			problems = append(problems, "бот недоступен — кнопки подтверждения работать не будут")
		}
		if up && status.Buttons {
			fmt.Println("[v] кнопки бота слушает служба")
		} else if !up {
			fmt.Println("[?] кнопки бота никто не слушает — нажатие сработает, только пока агент ждёт")
		}
	}
	fmt.Printf("[v] чатов в белом списке: %d (автоотправка через %d с)\n", len(s.Chats), s.AutoSendDelaySec)
	for _, r := range s.Rules() {
		flags := []byte("---")
		if r.Read {
			flags[0] = 'r'
		}
		if r.Send {
			flags[1] = 'w'
		}
		if r.AutoSend() {
			flags[2] = 'a'
		}
		fmt.Printf("    [%s] %-16s %s  %s\n", flags, r.Alias, r.PeerString(), r.Title)
	}
	problems = append(problems, doctorRemote(s, up, status)...)
	if len(problems) > 0 {
		fmt.Println("\nЧто поправить:")
		for _, p := range problems {
			fmt.Println("  -", p)
		}
		return 1
	}
	fmt.Println("\nВсё в порядке.")
	return 0
}
