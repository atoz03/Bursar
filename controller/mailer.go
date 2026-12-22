package main

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"fmt"
	"log"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

// SMTP 的连接与整次会话时限。邮件由后台队列逐封发送，服务器不响应时不能一直占住队列。
var (
	smtpDialTimeout    = 15 * time.Second
	smtpSessionTimeout = 60 * time.Second
)

// 副 SMTP 启用后的使用方式。两种模式下，先用的一台失败都会改用另一台。
const (
	backupSMTPModeFallback           = "fallback"            // 全部邮件先走主 SMTP
	backupSMTPModeNotificationsFirst = "notifications_first" // 通知邮件（见 sendNotificationMail）先走副 SMTP，其余邮件先走主 SMTP
)

func isValidBackupSMTPMode(mode string) bool {
	return mode == backupSMTPModeFallback || mode == backupSMTPModeNotificationsFirst
}

// smtpEndpointConfig 是一台 SMTP 服务器的地址、账号与发件人。
type smtpEndpointConfig struct {
	Label     string // 日志与错误信息里的称呼
	Host      string
	Port      int
	User      string
	Pass      string
	FromEmail string
	FromName  string
}

func (cfg smtpEndpointConfig) ready() bool {
	return cfg.Host != "" && cfg.Port > 0 && cfg.FromEmail != ""
}

func primarySMTPEndpoint(m MailSettings) smtpEndpointConfig {
	return smtpEndpointConfig{
		Label:     "主 SMTP",
		Host:      strings.TrimSpace(m.SMTPHost),
		Port:      m.SMTPPort,
		User:      strings.TrimSpace(m.SMTPUser),
		Pass:      strings.TrimSpace(m.SMTPPass),
		FromEmail: strings.TrimSpace(m.FromEmail),
		FromName:  strings.TrimSpace(m.FromName),
	}
}

// backupSMTPEndpoint 返回副 SMTP，不判断是否启用。发件邮箱留空时用副 SMTP 用户名，发件人名称留空时与主 SMTP 相同。
func backupSMTPEndpoint(m MailSettings) smtpEndpointConfig {
	cfg := smtpEndpointConfig{
		Label:     "副 SMTP",
		Host:      strings.TrimSpace(m.BackupSMTPHost),
		Port:      m.BackupSMTPPort,
		User:      strings.TrimSpace(m.BackupSMTPUser),
		Pass:      strings.TrimSpace(m.BackupSMTPPass),
		FromEmail: strings.TrimSpace(m.BackupFromEmail),
		FromName:  strings.TrimSpace(m.BackupFromName),
	}
	if cfg.FromEmail == "" {
		cfg.FromEmail = cfg.User
	}
	if cfg.FromName == "" {
		cfg.FromName = strings.TrimSpace(m.FromName)
	}
	return cfg
}

// sendPlainTextMail 发送账号与业务邮件：先走主 SMTP，主 SMTP 未配置完整或发送失败时改用已启用的副 SMTP。
func sendPlainTextMail(settings MailSettings, toEmail string, subject string, body string) error {
	primary := primarySMTPEndpoint(settings)
	if !settings.BackupSMTPEnabled {
		return sendPlainTextMailSingle(primary, toEmail, subject, body)
	}
	return sendPlainTextMailWithFailover(primary, backupSMTPEndpoint(settings), toEmail, subject, body)
}

// sendNotificationMail 发送通知邮件，即邮件兜底与发往常用通知邮箱的邮件：notifications_first 模式下先走副 SMTP，
// 失败时改用主 SMTP；其他情况与 sendPlainTextMail 相同。改动选择顺序时要同步 notificationSenderEmail。
func sendNotificationMail(settings MailSettings, toEmail string, subject string, body string) error {
	backup := backupSMTPEndpoint(settings)
	if settings.BackupSMTPEnabled && settings.BackupSMTPMode == backupSMTPModeNotificationsFirst && backup.ready() {
		return sendPlainTextMailWithFailover(backup, primarySMTPEndpoint(settings), toEmail, subject, body)
	}
	return sendPlainTextMail(settings, toEmail, subject, body)
}

// sendPlainTextMailWithFailover 先用 first 发送，失败时改用 second；都不成功时返回两边的原因。
// first 已收下邮件但应答丢失时同样会改用 second，收件人可能收到两封，这好过漏发。
func sendPlainTextMailWithFailover(first smtpEndpointConfig, second smtpEndpointConfig, toEmail string, subject string, body string) error {
	err := sendPlainTextMailSingle(first, toEmail, subject, body)
	if err == nil {
		return nil
	}
	err = fmt.Errorf("%s 发送失败：%w", first.Label, err)
	if !second.ready() {
		return fmt.Errorf("%w；%s 配置不完整", err, second.Label)
	}
	log.Printf("[warn] %v；改用%s", err, second.Label)
	if secondErr := sendPlainTextMailSingle(second, toEmail, subject, body); secondErr != nil {
		return fmt.Errorf("%w；%s 发送失败：%w", err, second.Label, secondErr)
	}
	return nil
}

// foldEncodedWords 让每个 RFC 2047 编码字单独占一行。一个汉字编码后占 9 个字符，长标题写在一行里
// 会超过 RFC 5322 规定的 998 个字符，被服务器拒收或从中间截断。
func foldEncodedWords(header string) string {
	return strings.ReplaceAll(header, "?= =?", "?=\r\n =?")
}

// plainTextMail 生成完整的邮件。中文的发件人名称与标题按 RFC 2047 编码，直接写中文会被部分邮箱显示成乱码或判为垃圾邮件；
// 其中的换行也会被编码，不能借此添加其他头部。
func plainTextMail(fromName string, fromEmail string, toEmail string, subject string, body string, now time.Time) []byte {
	var random [12]byte
	_, _ = rand.Read(random[:]) // crypto/rand 不会返回错误
	domain := fromEmail[strings.LastIndex(fromEmail, "@")+1:]
	from := mail.Address{Name: fromName, Address: fromEmail}

	var msg bytes.Buffer
	for _, header := range [][2]string{
		{"From", foldEncodedWords(from.String())},
		{"To", toEmail},
		{"Subject", foldEncodedWords(mime.QEncoding.Encode("UTF-8", subject))},
		{"Date", now.Format(time.RFC1123Z)},
		{"Message-ID", fmt.Sprintf("<%x.%d@%s>", random, now.UnixNano(), domain)},
		{"MIME-Version", "1.0"},
		{"Content-Type", "text/plain; charset=UTF-8"},
		{"Content-Transfer-Encoding", "8bit"},
	} {
		msg.WriteString(header[0] + ": " + header[1] + "\r\n")
	}
	msg.WriteString("\r\n" + body + "\r\n")
	return msg.Bytes()
}

// sendPlainTextMailSingle 只用指定的一台服务器发送，不切换。
func sendPlainTextMailSingle(cfg smtpEndpointConfig, toEmail string, subject string, body string) error {
	host, port, user, pass := cfg.Host, cfg.Port, cfg.User, cfg.Pass
	fromEmail, fromName := cfg.FromEmail, cfg.FromName
	toEmail = strings.TrimSpace(toEmail)

	if !cfg.ready() || toEmail == "" {
		return fmt.Errorf("SMTP 配置不完整")
	}
	if fromName == "" {
		fromName = defaultPlatformName
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	msg := plainTextMail(fromName, fromEmail, toEmail, subject, body, time.Now())

	// 465 端口为隐式 TLS，先建 TLS 连接再 SMTP 握手；其他端口在服务端支持时用 STARTTLS 升级。
	implicitTLS := port == 465
	tlsConfig := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	dialer := &net.Dialer{Timeout: smtpDialTimeout}
	var conn net.Conn
	var err error
	if implicitTLS {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, tlsConfig)
	} else {
		conn, err = dialer.Dial("tcp", addr)
	}
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(smtpSessionTimeout)); err != nil {
		return err
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer c.Close()
	if !implicitTLS {
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(tlsConfig); err != nil {
				return err
			}
		}
	}
	if user != "" {
		if ok, _ := c.Extension("AUTH"); ok {
			if err := c.Auth(smtp.PlainAuth("", user, pass, host)); err != nil {
				return err
			}
		}
	}
	if err := c.Mail(fromEmail); err != nil {
		return err
	}
	if err := c.Rcpt(toEmail); err != nil {
		return err
	}
	wc, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := wc.Write(msg); err != nil {
		_ = wc.Close()
		return err
	}
	if err := wc.Close(); err != nil {
		return err
	}
	// 服务器已接收邮件。QUIT 失败不算发送失败，否则重试会发出第二封。
	_ = c.Quit()
	return nil
}

func sendResetPasswordMail(settings MailSettings, toEmail string, subject string, body string) error {
	return sendPlainTextMail(settings, toEmail, subject, body)
}

const (
	mailTestChannelPrimary = "primary"
	mailTestChannelBackup  = "backup"
	mailTestChannelAuto    = "auto"
)

// mailTestChannels 列出测试邮件可选的发信器，值是测试邮件正文与错误信息里的称呼。
var mailTestChannels = map[string]string{
	mailTestChannelPrimary: "主 SMTP",
	mailTestChannelBackup:  "副 SMTP",
	mailTestChannelAuto:    "SMTP",
}

// sendTestMail 发送测试邮件。primary、backup 只用指定的一台而不切换，结果才能说明这一台是否可用；
// 测试副 SMTP 不要求它已启用，可以先验证再启用。auto 与业务邮件走同一条路径。
func sendTestMail(settings MailSettings, channel string, toEmail string, subject string, body string) error {
	switch channel {
	case mailTestChannelPrimary:
		return sendPlainTextMailSingle(primarySMTPEndpoint(settings), toEmail, subject, body)
	case mailTestChannelBackup:
		return sendPlainTextMailSingle(backupSMTPEndpoint(settings), toEmail, subject, body)
	default:
		return sendPlainTextMail(settings, toEmail, subject, body)
	}
}
