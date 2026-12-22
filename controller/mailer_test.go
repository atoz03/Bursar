package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/textproto"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// fakeSMTPServer 接收邮件并返回每次连接收到的命令与正文；quitReply 为空时在 QUIT 后直接断开连接。
type fakeSMTPServer struct {
	settings MailSettings
	conns    atomic.Int32 // 接受过的连接数
	commands chan []string
	message  chan string
}

func newFakeSMTPServer(t *testing.T, rcptReply string, quitReply string) *fakeSMTPServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	f := &fakeSMTPServer{
		settings: MailSettings{SMTPHost: "127.0.0.1", SMTPPort: ln.Addr().(*net.TCPAddr).Port, FromEmail: "ops@example.com"},
		commands: make(chan []string, 8),
		message:  make(chan string, 8),
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			f.conns.Add(1)
			f.serve(conn, rcptReply, quitReply)
		}
	}()
	return f
}

func (f *fakeSMTPServer) serve(conn net.Conn, rcptReply string, quitReply string) {
	defer conn.Close()
	reply := func(line string) { _, _ = fmt.Fprintf(conn, "%s\r\n", line) }
	var commands []string
	defer func() { f.commands <- commands }()
	reply("220 fake ESMTP")
	in := bufio.NewScanner(conn)
	for in.Scan() {
		line := in.Text()
		commands = append(commands, line)
		switch verb, _, _ := strings.Cut(line, " "); strings.ToUpper(verb) {
		case "EHLO":
			reply("250-fake")
			reply("250 AUTH PLAIN")
		case "AUTH":
			reply("235 ok")
		case "RCPT":
			reply(rcptReply)
		case "DATA":
			reply("354 go ahead")
			var body strings.Builder
			for in.Scan() && in.Text() != "." {
				body.WriteString(in.Text() + "\n")
			}
			f.message <- body.String()
			reply("250 queued")
		case "QUIT":
			if quitReply != "" {
				reply(quitReply)
			}
			return
		default:
			reply("250 ok")
		}
	}
}

// withBackup 返回以 primary 为主、backup 为已启用副 SMTP 的设置；两台的发件邮箱不同，可以看出邮件由谁送达。
func withBackup(primary *fakeSMTPServer, backup *fakeSMTPServer, mode string) MailSettings {
	m := primary.settings
	m.BackupSMTPEnabled, m.BackupSMTPMode = true, mode
	m.BackupSMTPHost, m.BackupSMTPPort = backup.settings.SMTPHost, backup.settings.SMTPPort
	m.BackupFromEmail = "backup@example.com"
	return m
}

// captureLog 返回 run 期间写入标准日志的内容。
func captureLog(run func()) string {
	var buf bytes.Buffer
	saved := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(saved)
	run()
	log.SetOutput(saved)
	return buf.String()
}

// receivedMail 是按标准解析后的邮件：与收件方的邮箱一样，先解码再显示发件人名称与标题。
type receivedMail struct {
	header                             mail.Header
	fromName, fromEmail, subject, body string
}

func parseReceivedMail(t *testing.T, raw string) receivedMail {
	t.Helper()
	msg, err := mail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("邮件格式不合法：%v\n%s", err, raw)
	}
	from, err := mail.ParseAddress(msg.Header.Get("From"))
	if err != nil {
		t.Fatalf("发件人不合法：%v\n%s", err, raw)
	}
	subject, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	if err != nil {
		t.Fatalf("标题不合法：%v\n%s", err, raw)
	}
	body, err := io.ReadAll(msg.Body)
	if err != nil {
		t.Fatal(err)
	}
	return receivedMail{header: msg.Header, fromName: from.Name, fromEmail: from.Address, subject: subject, body: string(body)}
}

var testMessageIDPattern = regexp.MustCompile(`^<[0-9a-f]{24}\.[0-9]{19}@example\.com>$`)

func TestSendPlainTextMailDelivers(t *testing.T) {
	for name, quitReply := range map[string]string{"正常结束": "221 bye", "QUIT 时断开连接": ""} {
		f := newFakeSMTPServer(t, "250 ok", quitReply)
		// 服务器收下邮件后，QUIT 失败不能算发送失败，否则重试会发出第二封。
		if err := sendPlainTextMail(f.settings, " alice@example.com ", "Bursar 测试", "第一行\n第二行"); err != nil {
			t.Fatalf("%s：%v", name, err)
		}
		message := <-f.message
		got := parseReceivedMail(t, message)
		if got.fromName != defaultPlatformName || got.fromEmail != "ops@example.com" || got.subject != "Bursar 测试" || got.body != "第一行\n第二行\n" {
			t.Fatalf("%s：解析结果 %+v\n%s", name, got, message)
		}
		for header, want := range map[string]string{
			"To": "alice@example.com", "MIME-Version": "1.0", "Content-Type": "text/plain; charset=UTF-8", "Content-Transfer-Encoding": "8bit",
		} {
			if values := got.header[textproto.CanonicalMIMEHeaderKey(header)]; len(values) != 1 || values[0] != want {
				t.Fatalf("%s：%s=%q，期望 %q", name, header, values, want)
			}
		}
		if date, err := got.header.Date(); err != nil || time.Since(date).Abs() > time.Minute {
			t.Fatalf("%s：Date=%q err=%v", name, got.header.Get("Date"), err)
		}
		if id := got.header.Get("Message-ID"); !testMessageIDPattern.MatchString(id) {
			t.Fatalf("%s：Message-ID=%q，应使用发件邮箱的域名", name, id)
		}
		commands := strings.Join(<-f.commands, "|")
		if !strings.Contains(commands, "MAIL FROM:<ops@example.com>") || !strings.Contains(commands, "RCPT TO:<alice@example.com>") {
			t.Fatalf("%s：SMTP 命令 %s", name, commands)
		}
	}
}

// 头部只含 ASCII、每行不超过上限，解码后与原文一致；名称与标题里的换行、引号等不能破坏头部结构。
func TestPlainTextMailHeaders(t *testing.T) {
	now := time.Date(2026, 12, 22, 9, 5, 7, 123, beijingLocation)
	messageIDs := map[string]bool{}
	for name, tc := range map[string]struct{ fromName, subject string }{
		"中文":       {"运维值班", "【紧急】节点 60001 终止了你的进程"},
		"纯英文":      {"Bursar", "Points Request Approved"},
		"名称含标点":    {`Ops, "GPU" (lab) <x@y>`, "a=?b?=_c"},
		"中文名称含标点":  {`运维, "值班" (GPU)`, "余额 = 50%？"},
		"长标题":      {strings.Repeat("平台运维值班", 10), strings.Repeat("积分余额不足", 40)},
		"中文标题带换行":  {"运维\r\nBcc: victim@example.com", "标题\r\nBcc: victim@example.com\r\n\r\n伪造的正文"},
		"英文标题带换行":  {"Ops\nBcc: victim@example.com", "Hello\r\nBcc: victim@example.com"},
		"表情与四字节字符": {"运维🔔", "🔔𠮷野家 提醒"},
		"标题为空":     {"运维", ""},
	} {
		raw := string(plainTextMail(tc.fromName, "ops@example.com", "alice@example.com", tc.subject, "正文", now))
		got := parseReceivedMail(t, raw)
		if got.fromName != tc.fromName || got.fromEmail != "ops@example.com" || got.subject != tc.subject || got.body != "正文\r\n" {
			t.Errorf("%s：解析结果 %+v\n%s", name, got, raw)
		}
		if len(got.header) != 8 || got.header.Get("Bcc") != "" || got.header.Get("Date") != "Tue, 22 Dec 2026 09:05:07 +0800" {
			t.Errorf("%s：头部 %v", name, got.header)
		}
		id := got.header.Get("Message-ID")
		if !testMessageIDPattern.MatchString(id) || messageIDs[id] {
			t.Errorf("%s：Message-ID=%q，同一时刻发出的邮件也不能重复", name, id)
		}
		messageIDs[id] = true
		head, _, _ := strings.Cut(raw, "\r\n\r\n")
		for _, line := range strings.Split(head, "\r\n") {
			if len(line) > 90 || strings.ContainsFunc(line, func(r rune) bool { return r < ' ' || r > '~' }) { // 编码字最长 75 个字符，另加头部名称
				t.Errorf("%s：头部行 %q（%d 个字符）", name, line, len(line))
			}
		}
	}
	// 纯英文标题保持原样，没有编码也能读。
	if raw := string(plainTextMail("Bursar", "ops@example.com", "alice@example.com", "Points Request Approved", "", now)); !strings.Contains(raw, "\r\nSubject: Points Request Approved\r\n") {
		t.Errorf("英文标题不必编码：\n%s", raw)
	}
}

func TestSendPlainTextMailFailures(t *testing.T) {
	f := newFakeSMTPServer(t, "550 no such user", "221 bye")
	if err := sendPlainTextMail(f.settings, "nobody@example.com", "s", "b"); err == nil || !strings.Contains(err.Error(), "550") {
		t.Fatalf("收件人被拒绝应返回错误：%v", err)
	}
	if err := sendPlainTextMail(MailSettings{SMTPHost: "127.0.0.1"}, "a@example.com", "s", "b"); err == nil {
		t.Fatal("SMTP 配置不完整应返回错误")
	}
	f = newFakeSMTPServer(t, "250 ok", "221 bye")
	if err := sendPlainTextMail(f.settings, "a@example.com\r\nBcc: b@example.com", "s", "b"); err == nil || !strings.Contains(err.Error(), "CR or LF") {
		t.Fatalf("收件人地址带换行应被拒绝：%v", err)
	}
}

// TestSendPlainTextMailTimesOut：服务器接受连接后一直不响应时，发送在会话时限内返回，不会占住邮件队列。
func TestSendPlainTextMailTimesOut(t *testing.T) {
	saved := smtpSessionTimeout
	smtpSessionTimeout = 200 * time.Millisecond
	t.Cleanup(func() { smtpSessionTimeout = saved })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	done := make(chan error, 1)
	go func() {
		done <- sendPlainTextMail(MailSettings{SMTPHost: "127.0.0.1", SMTPPort: ln.Addr().(*net.TCPAddr).Port, FromEmail: "ops@example.com"}, "a@example.com", "s", "b")
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("没有响应的服务器应返回错误")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("发送没有在会话时限内返回")
	}
}

const (
	smtpAccept = "250 ok"
	smtpReject = "550 rejected"
)

// smtpErrorText 是服务器拒绝时 net/smtp 返回的错误文本；不同 Go 版本对应答内容是否加引号不一致。
func smtpErrorText(code int, message string) string {
	return (&textproto.Error{Code: code, Msg: message}).Error()
}

// mailRoute 描述一次发信：主、副两台服务器对收件人的应答，以及期望各收到几次连接、由哪一台送达。
type mailRoute struct {
	name                      string
	send                      func(settings MailSettings, toEmail string, subject string, body string) error
	mode                      string
	primaryReply, backupReply string
	primaryConns, backupConns int32
	deliveredFrom             string // 送达邮件的发件邮箱；空表示两台都没有送达，应返回错误
}

func (r mailRoute) check(t *testing.T) {
	t.Helper()
	primary, backup := newFakeSMTPServer(t, r.primaryReply, "221 bye"), newFakeSMTPServer(t, r.backupReply, "221 bye")
	err := r.send(withBackup(primary, backup, r.mode), "alice@example.com", "主题", "正文")
	if p, b := primary.conns.Load(), backup.conns.Load(); p != r.primaryConns || b != r.backupConns {
		t.Fatalf("%s：主 SMTP %d 次连接，副 SMTP %d 次，期望 %d 与 %d", r.name, p, b, r.primaryConns, r.backupConns)
	}
	var delivered []string
	for _, f := range []*fakeSMTPServer{primary, backup} {
		for len(f.message) > 0 {
			delivered = append(delivered, <-f.message)
		}
	}
	if r.deliveredFrom == "" {
		if err == nil || len(delivered) != 0 {
			t.Fatalf("%s：应发送失败：err=%v，送达 %d 封", r.name, err, len(delivered))
		}
		return
	}
	if err != nil || len(delivered) != 1 || !strings.Contains(delivered[0], "<"+r.deliveredFrom+">\n") {
		t.Fatalf("%s：应由 %s 送达一封：err=%v，邮件 %q", r.name, r.deliveredFrom, err, delivered)
	}
}

func TestSendPlainTextMailFailover(t *testing.T) {
	for _, r := range []mailRoute{
		{"主成功，不连副", sendPlainTextMail, backupSMTPModeFallback, smtpAccept, smtpAccept, 1, 0, "ops@example.com"},
		{"主失败，改用副", sendPlainTextMail, backupSMTPModeFallback, smtpReject, smtpAccept, 1, 1, "backup@example.com"},
		{"两台都失败", sendPlainTextMail, backupSMTPModeFallback, smtpReject, smtpReject, 1, 1, ""},
		{"通知分流模式下业务邮件仍先走主", sendPlainTextMail, backupSMTPModeNotificationsFirst, smtpAccept, smtpAccept, 1, 0, "ops@example.com"},
		{"通知分流模式下业务邮件主失败改用副", sendPlainTextMail, backupSMTPModeNotificationsFirst, smtpReject, smtpAccept, 1, 1, "backup@example.com"},
	} {
		r.check(t)
	}
}

func TestMailFailoverErrors(t *testing.T) {
	primary, backup := newFakeSMTPServer(t, "550 primary says no", "221 bye"), newFakeSMTPServer(t, "554 backup says no", "221 bye")
	both := withBackup(primary, backup, backupSMTPModeNotificationsFirst)
	disabled, noPrimary, noBackup := both, both, both
	disabled.BackupSMTPEnabled = false
	noPrimary.FromEmail = ""
	noBackup.BackupSMTPHost = ""
	primaryErr, backupErr := smtpErrorText(550, "primary says no"), smtpErrorText(554, "backup says no")
	for _, tc := range []struct {
		name     string
		send     func(MailSettings, string, string, string) error
		settings MailSettings
		want     string
	}{
		{"两台都失败时给出两边原因", sendPlainTextMail, both, "主 SMTP 发送失败：" + primaryErr + "；副 SMTP 发送失败：" + backupErr},
		{"通知邮件先副后主", sendNotificationMail, both, "副 SMTP 发送失败：" + backupErr + "；主 SMTP 发送失败：" + primaryErr},
		{"主未配置完整", sendPlainTextMail, noPrimary, "主 SMTP 发送失败：SMTP 配置不完整；副 SMTP 发送失败：" + backupErr},
		{"通知邮件，主未配置完整", sendNotificationMail, noPrimary, "副 SMTP 发送失败：" + backupErr + "；主 SMTP 配置不完整"},
		{"副未配置完整", sendPlainTextMail, noBackup, "主 SMTP 发送失败：" + primaryErr + "；副 SMTP 配置不完整"},
		{"通知邮件，副未配置完整", sendNotificationMail, noBackup, "主 SMTP 发送失败：" + primaryErr + "；副 SMTP 配置不完整"},
		{"副未启用", sendPlainTextMail, disabled, primaryErr},
		{"通知邮件，副未启用", sendNotificationMail, disabled, primaryErr},
	} {
		if err := tc.send(tc.settings, "alice@example.com", "主题", "正文"); err == nil || err.Error() != tc.want {
			t.Fatalf("%s：\n%v\n期望\n%s", tc.name, err, tc.want)
		}
	}
}

// TestBackupSMTPUsesItsOwnAccount：主 SMTP 连不上时由副 SMTP 用自己的账号发出；两台的密码既不会发给对方，也不进日志。
func TestBackupSMTPUsesItsOwnAccount(t *testing.T) {
	primary, backup := newFakeSMTPServer(t, smtpReject, "221 bye"), newFakeSMTPServer(t, smtpAccept, "221 bye")
	settings := withBackup(primary, backup, backupSMTPModeFallback)
	settings.FromName = "运维值班"
	settings.SMTPUser, settings.SMTPPass = "ops@example.com", "primary-test-pass"
	settings.BackupSMTPUser, settings.BackupSMTPPass = "relay@example.com", "backup-test-pass"
	settings.BackupFromEmail = "" // 留空时用副 SMTP 用户名，名称同主 SMTP
	var err error
	logs := captureLog(func() { err = sendPlainTextMail(settings, "alice@example.com", "主题", "正文") })
	if err != nil {
		t.Fatal(err)
	}
	if got := parseReceivedMail(t, <-backup.message); got.fromName != "运维值班" || got.fromEmail != "relay@example.com" {
		t.Fatalf("副 SMTP 的发件人：%+v", got)
	}
	plainAuth := func(user, pass string) string {
		return "AUTH PLAIN " + base64.StdEncoding.EncodeToString([]byte("\x00"+user+"\x00"+pass))
	}
	for name, tc := range map[string]struct {
		server *fakeSMTPServer
		want   string
	}{
		"主 SMTP": {primary, plainAuth("ops@example.com", "primary-test-pass")},
		"副 SMTP": {backup, plainAuth("relay@example.com", "backup-test-pass")},
	} {
		var auth []string
		for _, command := range <-tc.server.commands {
			if strings.HasPrefix(command, "AUTH") {
				auth = append(auth, command)
			}
		}
		if len(auth) != 1 || auth[0] != tc.want {
			t.Fatalf("%s 收到的登录命令 %q，期望 %q", name, auth, tc.want)
		}
	}
	if !strings.Contains(logs, "主 SMTP 发送失败："+smtpErrorText(550, "rejected")+"；改用副 SMTP") {
		t.Fatalf("切换时应记一条警告：%q", logs)
	}
	for _, secret := range []string{"primary-test-pass", "backup-test-pass", "AUTH"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("日志不应包含 %q：%q", secret, logs)
		}
	}
}

func TestMailFailoverWhenPrimaryUnreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unreachable := &fakeSMTPServer{settings: MailSettings{SMTPHost: "127.0.0.1", SMTPPort: ln.Addr().(*net.TCPAddr).Port, FromEmail: "ops@example.com"}}
	_ = ln.Close()
	backup := newFakeSMTPServer(t, smtpAccept, "221 bye")
	if err := sendPlainTextMail(withBackup(unreachable, backup, backupSMTPModeFallback), "alice@example.com", "主题", "正文"); err != nil {
		t.Fatalf("主 SMTP 拒绝连接时应改用副 SMTP：%v", err)
	}
	if backup.conns.Load() != 1 || len(backup.message) != 1 {
		t.Fatalf("副 SMTP %d 次连接，%d 封邮件", backup.conns.Load(), len(backup.message))
	}
}

// TestSendTestMailChannels：测试邮件要能单独说明某一台是否可用，因此 primary、backup 都不切换。
func TestSendTestMailChannels(t *testing.T) {
	rejected := smtpErrorText(550, "rejected")
	for _, tc := range []struct {
		channel                   string
		backupEnabled             bool
		primaryConns, backupConns int32
		wantErr                   string
	}{
		{mailTestChannelPrimary, true, 1, 0, rejected},
		{mailTestChannelBackup, true, 0, 1, ""},
		{mailTestChannelBackup, false, 0, 1, ""}, // 先测试再启用
		{mailTestChannelAuto, true, 1, 1, ""},
		{mailTestChannelAuto, false, 1, 0, rejected},
	} {
		primary, backup := newFakeSMTPServer(t, smtpReject, "221 bye"), newFakeSMTPServer(t, smtpAccept, "221 bye")
		settings := withBackup(primary, backup, backupSMTPModeNotificationsFirst)
		settings.BackupSMTPEnabled = tc.backupEnabled
		got := ""
		if err := sendTestMail(settings, tc.channel, "alice@example.com", "主题", "正文"); err != nil {
			got = err.Error()
		}
		if p, b := primary.conns.Load(), backup.conns.Load(); got != tc.wantErr || p != tc.primaryConns || b != tc.backupConns {
			t.Fatalf("channel=%s 副启用=%v：err=%q，主 %d 次连接，副 %d 次；期望 %+v", tc.channel, tc.backupEnabled, got, p, b, tc)
		}
	}
	if err := sendTestMail(MailSettings{BackupSMTPPort: 465}, mailTestChannelBackup, "alice@example.com", "主题", "正文"); err == nil || err.Error() != "SMTP 配置不完整" {
		t.Fatalf("没有填写副 SMTP：%v", err)
	}
}

// ---------- 设置的保存与读取 ----------

// memorySettings 是只认识 app_settings 读写语句的内存数据库，没有 PostgreSQL 时也能测试设置的保存与读取。
type memorySettings struct {
	mu     sync.Mutex
	values map[string]string
}

func (m *memorySettings) Connect(context.Context) (driver.Conn, error) {
	return memorySettingsConn{m}, nil
}
func (m *memorySettings) Driver() driver.Driver { return nil }

type memorySettingsConn struct{ db *memorySettings }

func (memorySettingsConn) Close() error    { return nil }
func (memorySettingsConn) Commit() error   { return nil }
func (memorySettingsConn) Rollback() error { return nil }
func (memorySettingsConn) Prepare(query string) (driver.Stmt, error) {
	return nil, errors.New("内存数据库不支持：" + query)
}
func (c memorySettingsConn) Begin() (driver.Tx, error) { return c, nil }
func (c memorySettingsConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return c, nil
}

func (c memorySettingsConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if !strings.Contains(query, "INSERT INTO app_settings(key, value, updated_at)") {
		return nil, errors.New("内存数据库不支持：" + query)
	}
	c.db.mu.Lock()
	defer c.db.mu.Unlock()
	c.db.values[args[0].Value.(string)] = args[1].Value.(string)
	return driver.RowsAffected(1), nil
}

func (c memorySettingsConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if query != `SELECT key, value FROM app_settings WHERE key = ANY($1)` {
		return nil, errors.New("内存数据库不支持：" + query)
	}
	keys := args[0].Value.(string) // {"smtp_host","smtp_port",…}
	c.db.mu.Lock()
	defer c.db.mu.Unlock()
	rows := &memorySettingsRows{}
	for k, v := range c.db.values {
		if strings.Contains(keys, `"`+k+`"`) {
			rows.left = append(rows.left, [2]string{k, v})
		}
	}
	return rows, nil
}

type memorySettingsRows struct{ left [][2]string }

func (*memorySettingsRows) Columns() []string { return []string{"key", "value"} }
func (*memorySettingsRows) Close() error      { return nil }
func (r *memorySettingsRows) Next(dest []driver.Value) error {
	if len(r.left) == 0 {
		return io.EOF
	}
	dest[0], dest[1], r.left = r.left[0][0], r.left[0][1], r.left[1:]
	return nil
}

func TestMailSettingsRoundTrip(t *testing.T) {
	db := sql.OpenDB(&memorySettings{values: map[string]string{}})
	t.Cleanup(func() { _ = db.Close() })
	checkMailSettingsRoundTrip(t, &Store{db: db})
}

// checkMailSettingsRoundTrip 经管理接口保存、读取设置，并核对实际入库的值。store 里不能已有邮件设置；
// mailer_db_integration_test.go 用 PostgreSQL 再跑一遍。
func checkMailSettingsRoundTrip(t *testing.T, store *Store) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	s := NewServer(Config{AdminToken: "admin-token", WarningThreshold: 100}, store)
	audit := &auditRecorder{}
	s.auditSink = audit.record
	web := s.RouterWeb()
	const path = "/api/admin/mail/settings"
	auth := map[string]string{"Authorization": "Bearer admin-token"}
	var responses strings.Builder
	load := func() map[string]any {
		t.Helper()
		w := doAuditRequest(t, web, http.MethodGet, path, "", auth)
		responses.WriteString(w.Body.String())
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK {
			t.Fatalf("读取设置：%d %s", w.Code, w.Body)
		}
		return out
	}
	save := func(name string, wantCode int, wantError string, changes map[string]any) {
		t.Helper()
		body := map[string]any{"smtp_host": "smtp.example.com", "smtp_port": 465, "smtp_user": "ops@example.com", "from_email": "ops@example.com", "from_name": "运维"}
		for k, v := range changes {
			body[k] = v
		}
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		w := doAuditRequest(t, web, http.MethodPost, path, string(raw), auth)
		responses.WriteString(w.Body.String())
		if w.Code != wantCode || !strings.Contains(w.Body.String(), wantError) {
			t.Fatalf("%s：%d %s，期望 %d %s", name, w.Code, w.Body, wantCode, wantError)
		}
	}
	stored := func() MailSettings {
		t.Helper()
		m, err := store.GetMailSettings(context.Background(), s.cfg)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	expect := func(when string, want MailSettings) {
		t.Helper()
		if got := stored(); got != want {
			t.Fatalf("%s：\n%+v\n期望\n%+v", when, got, want)
		}
	}

	if got := stored(); got.BackupSMTPEnabled || got.BackupSMTPMode != "fallback" || got.BackupSMTPPort != 587 || got.BackupSMTPHost != "" || got.BackupSMTPPass != "" {
		t.Fatalf("默认值：%+v", got)
	}
	if got := load(); got["backup_smtp_enabled"] != false || got["backup_smtp_mode"] != "fallback" || got["backup_smtp_port"] != 587.0 || got["backup_smtp_pass_set"] != false {
		t.Fatalf("默认值：%v", got)
	}

	// 全部字段原样存取；两个密码只返回是否已设置。
	save("首次保存", http.StatusOK, "", map[string]any{
		"smtp_pass": "primary-test-pass", "update_pass": true, "points_warning_email_threshold": 80,
		"backup_smtp_enabled": true, "backup_smtp_mode": "notifications_first", "backup_smtp_host": " relay.example.org ", "backup_smtp_port": 587,
		"backup_smtp_user": "relay@example.org", "backup_smtp_pass": "backup-test-pass", "update_backup_pass": true,
		"backup_from_email": "notice@example.org", "backup_from_name": "平台通知",
	})
	want := MailSettings{
		SMTPHost: "smtp.example.com", SMTPPort: 465, SMTPUser: "ops@example.com", SMTPPass: "primary-test-pass",
		FromEmail: "ops@example.com", FromName: "运维", PointsWarningEmailThreshold: 80,
		BackupSMTPEnabled: true, BackupSMTPMode: "notifications_first", BackupSMTPHost: "relay.example.org", BackupSMTPPort: 587,
		BackupSMTPUser: "relay@example.org", BackupSMTPPass: "backup-test-pass", BackupFromEmail: "notice@example.org", BackupFromName: "平台通知",
	}
	expect("首次保存", want)
	got := load()
	for k, v := range map[string]any{
		"backup_smtp_enabled": true, "backup_smtp_mode": "notifications_first", "backup_smtp_host": "relay.example.org", "backup_smtp_port": 587.0,
		"backup_smtp_user": "relay@example.org", "backup_smtp_pass_set": true, "backup_from_email": "notice@example.org", "backup_from_name": "平台通知",
	} {
		if got[k] != v {
			t.Fatalf("%s=%v，期望 %v", k, got[k], v)
		}
	}
	if _, leaked := got["backup_smtp_pass"]; leaked {
		t.Fatalf("不应返回副 SMTP 密码：%v", got)
	}

	// 旧版页面只提交主 SMTP：副 SMTP 与两个密码都保持原值。
	save("只提交主 SMTP", http.StatusOK, "", nil)
	expect("只提交主 SMTP", want)

	// update_backup_pass=false 时不动已存的密码，请求里带了也不写；两个密码互不影响。
	save("不更新副密码", http.StatusOK, "", map[string]any{"backup_smtp_host": "relay2.example.org", "backup_smtp_pass": "ignored-test-pass", "update_backup_pass": false})
	want.BackupSMTPHost = "relay2.example.org"
	expect("不更新副密码", want)
	save("只更新主密码", http.StatusOK, "", map[string]any{"smtp_pass": "primary-test-pass-2", "update_pass": true})
	want.SMTPPass = "primary-test-pass-2"
	expect("只更新主密码", want)
	save("只更新副密码", http.StatusOK, "", map[string]any{"backup_smtp_pass": "backup-test-pass-2", "update_backup_pass": true})
	want.BackupSMTPPass = "backup-test-pass-2"
	expect("只更新副密码", want)

	// 不合法的设置整体拒绝。
	for name, tc := range map[string]struct {
		changes map[string]any
		wantErr string
	}{
		"启用但没有主机":  {map[string]any{"backup_smtp_host": " "}, "副 SMTP 主机不能为空"},
		"启用但没有用户名": {map[string]any{"backup_smtp_user": ""}, "副 SMTP 用户名不能为空"},
		"更新为空密码":   {map[string]any{"backup_smtp_pass": " ", "update_backup_pass": true}, "副 SMTP 密码不能为空"},
		"未知模式":     {map[string]any{"backup_smtp_mode": "round_robin"}, "backup_smtp_mode 不合法"},
		"端口过大":     {map[string]any{"backup_smtp_port": 65536}, "backup_smtp_port 不合法"},
		"端口为负":     {map[string]any{"backup_smtp_port": -1}, "backup_smtp_port 不合法"},
	} {
		save(name, http.StatusBadRequest, tc.wantErr, tc.changes)
		expect(name, want)
	}

	// 停用后可以清空；发件邮箱与名称按留空保存，不会写成当时的用户名。
	save("停用并清空", http.StatusOK, "", map[string]any{
		"backup_smtp_enabled": false, "backup_smtp_mode": "", "backup_smtp_host": "", "backup_smtp_port": 0, "backup_smtp_user": "", "backup_from_email": "", "backup_from_name": "",
	})
	want.BackupSMTPEnabled, want.BackupSMTPMode, want.BackupSMTPHost, want.BackupSMTPPort = false, "fallback", "", 587
	want.BackupSMTPUser, want.BackupFromEmail, want.BackupFromName = "", "", ""
	expect("停用并清空", want)

	if w := doAuditRequest(t, web, http.MethodPost, "/api/admin/mail/test", `{"username":"alice","channel":"both"}`, auth); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "channel") {
		t.Fatalf("未知的测试通道：%d %s", w.Code, w.Body)
	}

	// 密码不出现在任何响应与审计记录里；审计摘要能看出副 SMTP 改成了什么。
	entries := audit.all()
	recorded, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"primary-test-pass", "backup-test-pass", "ignored-test-pass"} {
		if strings.Contains(responses.String(), secret) || strings.Contains(string(recorded), secret) {
			t.Fatalf("响应或审计记录里出现了密码 %q", secret)
		}
	}
	if first := entries[0]; first.Action != "mail.settings_set" ||
		!strings.Contains(first.Summary, "backup_smtp_enabled=true backup_smtp_mode=notifications_first backup_smtp_host=relay.example.org backup_smtp_port=587 backup_smtp_user=relay@example.org backup_from_email=notice@example.org") {
		t.Fatalf("审计记录：%s %s", first.Action, first.Summary)
	}
}
