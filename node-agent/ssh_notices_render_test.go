package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

var testSGR = regexp.MustCompile("\x1b\\[([0-9;]*)m")

// testSGRCodes 是横幅允许使用的全部颜色代码。正文不上色，因此没有 sgrBody。
var testSGRCodes = []string{
	"0", sgrCritical, sgrHigh, sgrNormal, sgrCriticalBadge, sgrHighBadge, sgrNormalBadge, sgrLowBadge,
	sgrTitle, sgrTime, sgrHint, sgrLink,
}

func testNotice(priority string, title string, body string) SSHNotice {
	return SSHNotice{Priority: priority, Title: title, Body: body, CreatedAt: time.Date(2026, 12, 21, 6, 3, 0, 0, time.UTC)}
}

func testNoticeUser(unread int, notices ...SSHNotice) SSHNoticeUser {
	return SSHNoticeUser{LocalUsername: "alice", UnreadCount: unread, HasRealtimeChannel: true, Notices: notices}
}

// checkSafeBanner 检查任何输入都必须满足的性质，返回去掉颜色之后的彩色版与纯文本版。
func checkSafeBanner(t *testing.T, u SSHNoticeUser, baseURL string) (string, string) {
	t.Helper()
	ansi, plain := renderSSHNotices(u, baseURL)
	for _, m := range testSGR.FindAllSubmatch(ansi, -1) {
		if !slices.Contains(testSGRCodes, string(m[1])) {
			t.Fatalf("出现了配色之外的控制序列 %q：%q", m[0], ansi)
		}
	}
	bare := testSGR.ReplaceAllString(string(ansi), "")
	for name, text := range map[string]string{"彩色版去掉颜色后": bare, "纯文本版": string(plain)} {
		if !utf8.ValidString(text) || strings.ContainsFunc(text, func(r rune) bool { return r != '\n' && !unicode.IsPrint(r) }) {
			t.Fatalf("%s仍有控制字符或非法 UTF-8：%q", name, text)
		}
	}
	for name, text := range map[string]string{"彩色版": string(ansi), "纯文本版": string(plain)} {
		if !strings.HasSuffix(text, "\n") {
			t.Fatalf("%s没有以换行结尾，会与提示符连在一起：%q", name, text)
		}
	}
	lines := strings.Split(strings.TrimSuffix(string(ansi), "\n"), "\n")
	expectedWidth := displayWidth(testSGR.ReplaceAllString(lines[0], ""))
	hasLongLink := strings.Contains(bare, "://")
	if expectedWidth > sshNoticeRuleWidth && !hasLongLink {
		t.Fatalf("无超长链接时整框宽度 %d 超过 %d", expectedWidth, sshNoticeRuleWidth)
	}
	for i, line := range lines {
		if !strings.HasSuffix(line, sgrReset) {
			t.Fatalf("第 %d 行没有以重置颜色结尾：%q", i+1, line)
		}
		visible := testSGR.ReplaceAllString(line, "")
		if edge := i == 0 || i == len(lines)-1; !edge && (!strings.HasPrefix(visible, "┃") || !strings.HasSuffix(visible, "┃")) {
			t.Fatalf("第 %d 行没有闭合左右竖线：%q", i+1, line)
		}
		if width := displayWidth(visible); width != expectedWidth {
			t.Fatalf("第 %d 行占 %d 列，与整框宽度 %d 不一致：%q", i+1, width, expectedWidth, line)
		}
	}
	return bare, string(plain)
}

func TestSSHNoticeThemes(t *testing.T) {
	for _, tc := range []struct {
		name       string
		priorities []string
		accent     string // 期望的完整转义序列，与需求给出的配色逐字对照
		heading    string
		pills      []string
	}{
		{"紧急", []string{"critical", "high", "low"}, "\x1b[1;91m", "\x1b[1;97;41m 紧急告警 \x1b[0m \x1b[1;97;41m CRITICAL \x1b[0m",
			[]string{"\x1b[1;97;41m 紧急 \x1b[0m", "\x1b[1;30;103m 重要 \x1b[0m", "\x1b[1;37;100m 通知 \x1b[0m"}},
		{"重要", []string{"high", "normal"}, "\x1b[1;93m", "\x1b[1;30;103m 重要提醒 \x1b[0m",
			[]string{"\x1b[1;30;103m 重要 \x1b[0m", "\x1b[1;30;106m 提醒 \x1b[0m"}},
		{"普通", []string{"normal", "low"}, "\x1b[1;96m", "\x1b[1;30;106m 平台提醒 \x1b[0m",
			[]string{"\x1b[1;30;106m 提醒 \x1b[0m", "\x1b[1;37;100m 通知 \x1b[0m"}},
		{"只有低优先级", []string{"low"}, "\x1b[1;96m", "\x1b[1;30;106m 平台提醒 \x1b[0m", []string{"\x1b[1;37;100m 通知 \x1b[0m"}},
		{"未知优先级按普通处理", []string{"urgent!"}, "\x1b[1;96m", "\x1b[1;30;106m 平台提醒 \x1b[0m", []string{"\x1b[1;30;106m 提醒 \x1b[0m"}},
		{"最高级不在第一条", []string{"low", "critical"}, "\x1b[1;91m", "\x1b[1;97;41m 紧急告警 \x1b[0m", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			notices := make([]SSHNotice, 0)
			for i, p := range tc.priorities {
				notices = append(notices, testNotice(p, fmt.Sprintf("标题%d", i), "正文"))
			}
			u := testNoticeUser(len(notices), notices...)
			checkSafeBanner(t, u, "https://gpu.example.com")
			raw, _ := renderSSHNotices(u, "https://gpu.example.com")
			lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")

			topRule := tc.accent + "┏" + strings.Repeat("━", sshNoticeRuleWidth-2) + "┓\x1b[0m"
			botRule := tc.accent + "┗" + strings.Repeat("━", sshNoticeRuleWidth-2) + "┛\x1b[0m"
			if lines[0] != topRule || lines[len(lines)-1] != botRule {
				t.Fatalf("上下边框：%q / %q", lines[0], lines[len(lines)-1])
			}
			for _, line := range lines[1 : len(lines)-1] {
				if !strings.HasPrefix(line, tc.accent+"┃\x1b[0m") || !strings.HasSuffix(line, tc.accent+"┃\x1b[0m") {
					t.Fatalf("左右竖线颜色：%q", line)
				}
			}
			if !strings.Contains(lines[1], tc.heading) || !strings.Contains(lines[1], fmt.Sprintf("\x1b[1mGPU-OPS | 你有 %d 条未读消息\x1b[0m", len(notices))) {
				t.Fatalf("抬头：%q", lines[1])
			}
			for i, pill := range tc.pills {
				want := pill + fmt.Sprintf("\x1b[1m 标题%d\x1b[0m \x1b[90m(12-21 14:03)\x1b[0m", i)
				if !strings.Contains(string(raw), want) {
					t.Fatalf("缺少 %q：\n%q", want, raw)
				}
			}
			if !strings.Contains(string(raw), tc.accent+"┃\x1b[0m        正文 ") {
				t.Fatalf("正文应使用终端默认的前景色并与标题对齐：%q", raw)
			}
		})
	}
}

func TestSSHNoticePlainVersion(t *testing.T) {
	u := testNoticeUser(3, testNotice("critical", "进程已终止", "节点：60009\n原因：欠费"), testNotice("low", "公告", ""))
	u.HasRealtimeChannel = false
	bare, plain := checkSafeBanner(t, u, "https://gpu.example.com/")
	lines := strings.Split(strings.TrimSuffix(plain, "\n"), "\n")
	border := "+" + strings.Repeat("=", sshNoticeRuleWidth-2) + "+"
	if lines[0] != border || lines[len(lines)-1] != border {
		t.Fatalf("纯文本版上下边框不对：\n%s", plain)
	}
	for i, line := range lines[1 : len(lines)-1] {
		if !strings.HasPrefix(line, "| ") || !strings.HasSuffix(line, " |") {
			t.Fatalf("纯文本版第 %d 行没有闭合边框：%q", i+2, line)
		}
		if displayWidth(line) != sshNoticeRuleWidth {
			t.Fatalf("纯文本版第 %d 行宽度 %d != %d：%q", i+2, displayWidth(line), sshNoticeRuleWidth, line)
		}
	}
	for _, want := range []string{
		"[紧急告警] [CRITICAL] GPU-OPS | 你有 3 条未读消息",
		"[紧急] 进程已终止 (12-21 14:03)",
		"       节点：60009 原因：欠费",
		"[通知] 公告 (12-21 14:03)",
		"... 还有 1 条未读消息",
		"提示: 未绑定常用通知邮箱或实时推送，建议到平台优先绑定 QQ/163/Gmail",
		"平台入口: https://gpu.example.com/user/notifications",
		"登录网页点击右上角铃铛「标为已读」后，本提醒将在 1 分钟内自动消失",
	} {
		if !strings.Contains(plain, want) {
			t.Fatalf("纯文本版缺少 %q：\n%s", want, plain)
		}
	}
	// 两个版本只有边框与标签的写法不同。
	same := strings.NewReplacer("┏", "+", "┓", "+", "┗", "+", "┛", "+", "━", "=", "┃", "|", " 紧急告警 ", "[紧急告警]", " CRITICAL ", "[CRITICAL]", " 紧急 ", "[紧急]", " 通知 ", "[通知]").Replace(bare)
	if same != plain {
		t.Fatalf("彩色版与纯文本版内容不同：\n%s\n%s", same, plain)
	}
}

func TestSSHNoticeFooter(t *testing.T) {
	const hint = "提示: 未绑定常用通知邮箱或实时推送，建议到平台优先绑定 QQ/163/Gmail 等常用邮箱（不限校内邮箱）"
	render := func(realtime bool, email bool, baseURL string) (string, string) {
		u := testNoticeUser(1, testNotice("normal", "标题", "正文"))
		u.HasRealtimeChannel, u.HasNotificationEmail = realtime, email
		checkSafeBanner(t, u, baseURL)
		ansi, plain := renderSSHNotices(u, baseURL)
		return string(ansi), string(plain)
	}
	ansi, plain := render(false, false, "")
	if !strings.Contains(ansi, "\x1b[1;95m提示: 未绑定") {
		t.Fatalf("两样都没有绑定时应提示：%q", ansi)
	}
	// 提示折成两行，去掉边框后拼起来仍是完整的一句。
	lines := strings.Split(plain, "\n")
	first := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "提示: ") })
	inner := func(line string) string { return strings.TrimSpace(strings.Trim(line, "|")) }
	if got := inner(lines[first]) + inner(lines[first+1]); got != hint || !strings.Contains(lines[first+2], "标为已读") {
		t.Fatalf("绑定提示应正好占两行，得到 %q：\n%s", got, plain)
	}
	for _, bound := range [][2]bool{{true, false}, {false, true}, {true, true}} {
		if ansi, plain := render(bound[0], bound[1], ""); strings.Contains(ansi, "未绑定") || strings.Contains(plain, "未绑定") || strings.Contains(plain, "://") {
			t.Fatalf("实时通道 %v、通知邮箱 %v 时不应提示绑定，未配置网址时没有链接：\n%s", bound[0], bound[1], plain)
		}
	}
	ansi, _ = render(true, false, "https://gpu.example.com")
	if !strings.Contains(ansi, "┃\x1b[0m 平台入口: \x1b[4;96mhttps://gpu.example.com/user/notifications\x1b[0m") {
		t.Fatalf("链接应为带下划线的亮青色，前面的文字用终端默认的前景色：%q", ansi)
	}

	for raw, want := range map[string]string{
		"https://gpu.example.com/":                   "https://gpu.example.com/user/notifications",
		"http://10.0.0.5:8080":                       "http://10.0.0.5:8080/user/notifications",
		"https://gpu.example.com/portal/":            "https://gpu.example.com/portal/user/notifications",
		"https://gpu.example.com/\x1b]0;pwned\x07a?": "https://gpu.example.com/a/user/notifications",
		"":                             "",
		"gpu.example.com":              "",
		"javascript:alert(1)":          "",
		"https://":                     "",
		"https://user:pw@example.com":  "",
		"https://gpu.example .com":     "",
		"https://gpu.example.com:port": "",
	} {
		if got := sshNoticeLink(raw); got != want {
			t.Fatalf("sshNoticeLink(%q)=%q，期望 %q", raw, got, want)
		}
	}
}

func TestSSHNoticeLimits(t *testing.T) {
	notices := make([]SSHNotice, 0)
	for i := range 9 {
		notices = append(notices, testNotice("normal", fmt.Sprintf("标题-%d", i), "正文"))
	}
	_, plain := checkSafeBanner(t, testNoticeUser(42, notices...), "")
	if !strings.Contains(plain, "标题-4") || strings.Contains(plain, "标题-5") || !strings.Contains(plain, "... 还有 37 条未读消息") {
		t.Fatalf("最多显示 5 条，其余只计数：\n%s", plain)
	}
	if _, plain := checkSafeBanner(t, testNoticeUser(2, notices[:2]...), ""); strings.Contains(plain, "还有") {
		t.Fatalf("全部显示时不应提示还有更多：\n%s", plain)
	}
	// 没有消息明细也能给出数量。
	if _, plain := checkSafeBanner(t, testNoticeUser(3), ""); !strings.Contains(plain, "你有 3 条未读消息") {
		t.Fatalf("没有明细时：\n%s", plain)
	}

	// 超长标题最多两行、超长正文最多三行，末尾用省略号，时间另起一行。
	_, plain = checkSafeBanner(t, testNoticeUser(1, testNotice("high", strings.Repeat("超长标题", 60), strings.Repeat("很长的正文，", 60))), "")
	lines := strings.Split(plain, "\n")
	if got := lines[3:9]; !strings.HasPrefix(got[0], "| [重要] 超长标题") || !strings.Contains(got[1], "...") || !strings.HasPrefix(got[2], "|        (12-21 14:03)") ||
		!strings.HasPrefix(got[3], "|        很长的正文") || !strings.Contains(got[5], "...") || strings.TrimSpace(strings.Trim(lines[9], "|")) != "" {
		t.Fatalf("超长内容：\n%s", plain)
	}
	// 标题最后一行放得下时间时不另起一行。
	if _, plain := checkSafeBanner(t, testNoticeUser(1, testNotice("high", strings.Repeat("字", 25), "")), ""); !strings.Contains(plain, "字 (12-21 14:03)") {
		t.Fatalf("短标题：\n%s", plain)
	}
	if _, plain := checkSafeBanner(t, testNoticeUser(1, SSHNotice{Priority: "low", Title: "\x1b[31m\x07"}), ""); !strings.Contains(plain, "| [通知] 平台通知 ") {
		t.Fatalf("标题清理后为空、没有时间时：\n%s", plain)
	}

	enUser := SSHNoticeUser{
		LocalUsername:      "alex",
		Lang:               "en",
		UnreadCount:        1,
		HasRealtimeChannel: false,
		Notices: []SSHNotice{
			testNotice("normal", "Monthly Budget Alert: 2026-12 reached 80% (3600/4500 pts)", "Current balance: 1200.50 pts. You can self-request more points anytime under My Points."),
		},
	}
	_, enPlain := checkSafeBanner(t, enUser, "https://gpu.example.com")
	for _, want := range []string{"[PLATFORM NOTICE]", "GPU-OPS | 1 unread notice", "[INFO]", "Tip: Bind your daily email", "Portal: https://gpu.example.com/user/notifications", "Mark as read via the bell icon"} {
		if !strings.Contains(enPlain, want) {
			t.Fatalf("英文横幅缺少 %q：\n%s", want, enPlain)
		}
	}
}

func TestSanitizeNoticeText(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"普通文本", "节点 60009：GPU 2, 3 空闲（80%）", "节点 60009：GPU 2, 3 空闲（80%）"},
		{"换行与制表符", " 第一行\r\n第二行\t第三列\v\f末尾 \n", "第一行 第二行 第三列 末尾"},
		{"颜色", "a\x1b[1;31mred\x1b[0mb", "aredb"},
		{"清屏与光标移动", "\x1b[2J\x1b[H\x1b[10;20Hx\x1b[1A\x1b[K", "x"},
		{"私有模式", "\x1b[?1049h\x1b[?25lx", "x"},
		{"窗口标题", "\x1b]0;evil\x07x\x1b]2;evil\x1b\\y", "xy"},
		{"OSC 8 链接", "\x1b]8;;https://evil.example\x1b\\点我\x1b]8;;\x1b\\", "点我"},
		{"OSC 52 写剪贴板", "\x1b]52;c;cm0gLXJmIH4=\x07x", "x"},
		{"没有结束符的 OSC", "前\x1b]0;evil 后面全部算作它的内容", "前"},
		{"DCS / APC / PM / SOS", "\x1bPq#0\x1b\\a\x1b_x\x1b\\b\x1b^x\x1b\\c\x1bXx\x1b\\d", "abcd"},
		{"C1 控制符", "\u009b31mred\u009d0;evil\u009cx\u0090q\u009cy\u0085z", "redxy z"},
		{"重置终端与字符集切换", "\x1bcx\x1b(0lqk\x1b)Bz", "xlqkz"},
		{"嵌套后拼成的序列", "\x1b\x1b[31m[31mx", "[31mx"},
		{"被截断的序列", "x\x1b", "x"},
		{"被截断的 CSI", "x\x1b[", "x"},
		{"其他控制字符", "a\x00b\x07c\x08d\x7fe\x0ef\x1ag", "abcdefg"},
		{"双向文字与零宽字符", "a\u202eb\u2066c\u200bd\u200de\ufefff\u00adg", "abcdefg"},
		{"特殊空白", "a\u00a0b\u3000c\u2028d\u2029e", "a b c d e"},
		{"非法 UTF-8", "a\xff\xfeb\x9b31mc", "ab31mc"},
		{"私用区与标签字符", "a\ue000b\U000e0041c", "abc"},
		{"表情与组合字符", "完成 ✅ e\u0301 🎉", "完成 ✅ e\u0301 🎉"},
		{"只有控制字符", "\x1b[31m\x1b[0m\r\n", ""},
	} {
		if got := sanitizeNoticeText(tc.in, 100); got != tc.want {
			t.Errorf("%s：sanitizeNoticeText(%q)=%q，期望 %q", tc.name, tc.in, got, tc.want)
		}
	}
	if got := sanitizeNoticeText("汉字 abc", 4); got != "汉字 a" {
		t.Errorf("按字符数截断：%q", got)
	}
	if got := sanitizeNoticeText("汉字 abc", 3); got != "汉字" {
		t.Errorf("截断后不留尾部空格：%q", got)
	}
}

// 逐个放进每一处不可信的字段，检查整个横幅。
func TestSSHNoticeInjection(t *testing.T) {
	for _, evil := range []string{
		"\x1b[2J\x1b[H", "\x1b]0;pwned\x07", "\x1b]52;c;cm0gLXJmIH4=\x07", "\x9b31m", "\u009b31m", "\u009d0;pwned\u009c",
		"\x1b[0m\r\n$ sudo rm -rf / \r", "\x1b\x1b[31m[2J", "\x1bP$q\"p\x1b\\", "\x1b[6n", "\x1bZ", "\u202e", "\x08\x08\x08", "\x1b",
		"\r\x1b[K$ ", "\x1b[?1049h", "\x00", "\x7f", "\x0e",
	} {
		u := testNoticeUser(2, testNotice(evil, "标题"+evil+"尾", "正文"+evil+"尾"), testNotice("high", evil, evil))
		u.LocalUsername, u.HasRealtimeChannel = evil, false
		_, plain := checkSafeBanner(t, u, "https://gpu.example.com/"+evil)
		if strings.Contains(plain, "pwned") {
			t.Fatalf("控制序列携带的内容不应显示：%q", plain)
		}
		// 换行被换成空格：每条消息仍是一行标题加一行正文，不能伪造出多余的行。
		if got := strings.Count(plain, "\n"); got > 14 {
			t.Fatalf("%q 使横幅多出了行（共 %d 行）：\n%s", evil, got, plain)
		}
	}
}

func TestWrapDisplay(t *testing.T) {
	for _, tc := range []struct {
		name     string
		text     string
		width    int
		maxLines int
		want     []string
	}{
		{"空文本", "", 10, 2, []string{}},
		{"放得下", "hello", 5, 2, []string{"hello"}},
		{"在空格处断开", "hello world", 8, 2, []string{"hello", "world"}},
		{"恰好在空格处满行", "abc def", 3, 2, []string{"abc", "def"}},
		{"单词不拆开", "节点 python train.py", 12, 3, []string{"节点 python", "train.py"}},
		{"长单词从中间切", "abcdefghij", 4, 3, []string{"abcd", "efgh", "ij"}},
		{"汉字占两列", "一二三四五", 6, 2, []string{"一二三", "四五"}},
		{"奇数宽度", "一二三四五", 5, 3, []string{"一二", "三四", "五"}},
		{"标点不放在行首", "一二三，四五六", 6, 3, []string{"一二", "三，四", "五六"}},
		{"左括号不留在行尾", "一二（三四）", 6, 3, []string{"一二", "（三", "四）"}},
		{"超出行数时加省略号", "一二三四五六七八", 6, 2, []string{"一二三", "四..."}},
		{"只允许一行", "hello world", 8, 1, []string{"hello..."}},
	} {
		if got := wrapDisplay(tc.text, tc.width, tc.maxLines); !slices.Equal(got, tc.want) {
			t.Errorf("%s：wrapDisplay(%q, %d, %d)=%q，期望 %q", tc.name, tc.text, tc.width, tc.maxLines, got, tc.want)
		}
	}
}

func FuzzRenderSSHNotices(f *testing.F) {
	f.Add("critical", "[进程终止告警] 节点 60009", "节点：60009\n进程：python train.py", "https://gpu.example.com", 3)
	f.Add("low", "\x1b]0;evil\x07标题", "\x1b\x1b[31m[2J\u009b1A\r\n$ ", "https://\x1b[31m/", -1)
	f.Add("", strings.Repeat("，", 300), strings.Repeat("a", 500), "http://[::1]:80/%zz", 0)
	f.Add("high", strings.Repeat("e\u0301", 200), strings.Repeat("🎉 ", 100), "https://例子.测试/路径", 1<<30)
	f.Fuzz(func(t *testing.T, priority string, title string, body string, baseURL string, unread int) {
		u := testNoticeUser(unread, testNotice(priority, title, body), testNotice("high", body, title))
		checkSafeBanner(t, u, baseURL)
		for _, line := range wrapDisplay(sanitizeNoticeText(title, 240), 67, 2) {
			if displayWidth(line) > 67 {
				t.Fatalf("折行后占 %d 列：%q", displayWidth(line), line)
			}
		}
	})
}
