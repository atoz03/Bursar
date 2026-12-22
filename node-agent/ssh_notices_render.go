package main

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

// SSH 登录提醒的排版。每个账号生成两份内容：彩色版与纯文本版，排版相同，只有配色与边框字符不同。
// 四周闭合边框（┏━━┓ / ┃  ┃ / ┗━━┛），内部避免使用宽窄不确定的字符以保证右侧边框在主流终端对齐。

const (
	sshNoticeRuleWidth = 76 // 整框总宽度；80 列的终端放得下
	sshNoticeTextWidth = 72 // 扣除左右边框与各 1 列留白后，每行正文可用列宽
	sshNoticeIndent    = 7  // 标签与一个空格的宽度；正文与标题对齐

	sshNoticeMaxItems      = 5
	sshNoticeTitleMaxLines = 2
	sshNoticeBodyMaxLines  = 3
	sshNoticeTitleMaxRunes = 240
	sshNoticeBodyMaxRunes  = 400

	sshNoticeWebPath = "/user/notifications"
)

// 配色（SGR 参数）。
const (
	sgrReset = "\x1b[0m"

	sgrCritical = "1;91" // 横线与竖线
	sgrHigh     = "1;93"
	sgrNormal   = "1;96"

	sgrCriticalBadge = "1;97;41" // 色块标签
	sgrHighBadge     = "1;30;103"
	sgrNormalBadge   = "1;30;106"
	sgrLowBadge      = "1;37;100"

	// 标题与正文用终端默认的前景色，深色与浅色背景下都清楚。
	sgrTitle = "1"
	sgrBody  = ""
	sgrTime  = "90"
	sgrHint  = "1;95"
	sgrLink  = "4;96"
)

// noticeSpan 是一段同色文字。badge 在彩色版里是色块，在纯文本版里写成 [文字]，两者宽度相同。
type noticeSpan struct {
	sgr   string
	text  string
	badge bool
}

func badgeSpan(sgr string, text string) noticeSpan {
	return noticeSpan{sgr: sgr, text: text, badge: true}
}

func plainSpan(text string) noticeSpan { return noticeSpan{text: text} }

// sshNoticeRank 返回优先级的高低；未知的优先级按 normal 处理。
func sshNoticeRank(priority string) int {
	switch priority {
	case "critical":
		return 3
	case "high":
		return 2
	case "low":
		return 0
	default:
		return 1
	}
}

func sshNoticePill(priority string, en bool) noticeSpan {
	if en {
		switch sshNoticeRank(priority) {
		case 3:
			return badgeSpan(sgrCriticalBadge, "CRIT")
		case 2:
			return badgeSpan(sgrHighBadge, "HIGH")
		case 1:
			return badgeSpan(sgrNormalBadge, "INFO")
		default:
			return badgeSpan(sgrLowBadge, "NOTE")
		}
	}
	switch sshNoticeRank(priority) {
	case 3:
		return badgeSpan(sgrCriticalBadge, "紧急")
	case 2:
		return badgeSpan(sgrHighBadge, "重要")
	case 1:
		return badgeSpan(sgrNormalBadge, "提醒")
	default:
		return badgeSpan(sgrLowBadge, "通知")
	}
}

// sshNoticeTheme 按最高的优先级决定横线、竖线的颜色与抬头的标签。
func sshNoticeTheme(notices []SSHNotice, en bool) (accent string, heading []noticeSpan) {
	top := 0
	for _, n := range notices {
		top = max(top, sshNoticeRank(n.Priority))
	}
	if en {
		switch top {
		case 3:
			return sgrCritical, []noticeSpan{badgeSpan(sgrCriticalBadge, "CRITICAL ALERT")}
		case 2:
			return sgrHigh, []noticeSpan{badgeSpan(sgrHighBadge, "IMPORTANT")}
		default:
			return sgrNormal, []noticeSpan{badgeSpan(sgrNormalBadge, "PLATFORM NOTICE")}
		}
	}
	switch top {
	case 3:
		return sgrCritical, []noticeSpan{badgeSpan(sgrCriticalBadge, "紧急告警"), plainSpan(" "), badgeSpan(sgrCriticalBadge, "CRITICAL")}
	case 2:
		return sgrHigh, []noticeSpan{badgeSpan(sgrHighBadge, "重要提醒")}
	default:
		return sgrNormal, []noticeSpan{badgeSpan(sgrNormalBadge, "平台提醒")}
	}
}

// renderSSHNotices 生成一个账号的横幅，返回彩色版与纯文本版。
// 标题与正文来自平台消息，其中可能有其他用户填写的内容（例如约卡留言），排版前一律先清理。
func renderSSHNotices(u SSHNoticeUser, publicBaseURL string) (ansi []byte, plain []byte) {
	en := strings.EqualFold(strings.TrimSpace(u.Lang), "en")
	shown := u.Notices[:min(len(u.Notices), sshNoticeMaxItems)]
	accent, heading := sshNoticeTheme(shown, en)
	headerText := fmt.Sprintf("GPU-OPS | 你有 %d 条未读消息", u.UnreadCount)
	if en {
		unit := "notices"
		if u.UnreadCount == 1 {
			unit = "notice"
		}
		headerText = fmt.Sprintf("GPU-OPS | %d unread %s", u.UnreadCount, unit)
	}
	lines := [][]noticeSpan{
		append(heading, plainSpan(" "), noticeSpan{sgr: sgrTitle, text: headerText}),
		nil,
	}
	for _, n := range shown {
		lines = append(lines, sshNoticeItemLines(n, en)...)
	}
	if rest := u.UnreadCount - len(shown); rest > 0 {
		moreText := fmt.Sprintf("... 还有 %d 条未读消息", rest)
		if en {
			moreText = fmt.Sprintf("... and %d more unread", rest)
		}
		lines = append(lines, []noticeSpan{{sgr: accent, text: moreText}})
	}
	lines = append(lines, nil)
	if !u.HasRealtimeChannel && !u.HasNotificationEmail {
		hint := "提示: 未绑定常用通知邮箱或实时推送，建议到平台优先绑定 QQ/163/Gmail 等常用邮箱（不限校内邮箱）"
		if en {
			hint = "Tip: Bind your daily email (Gmail/Outlook) or push channel on the web portal so you don't miss alerts."
		}
		for _, line := range wrapDisplay(hint, sshNoticeTextWidth, 2) {
			lines = append(lines, []noticeSpan{{sgr: sgrHint, text: line}})
		}
	}
	// 地址单独占行尾且不折行，终端才能把它整段识别成链接。
	if link := sshNoticeLink(publicBaseURL); link != "" {
		label := "平台入口: "
		if en {
			label = "Portal: "
		}
		lines = append(lines, []noticeSpan{{sgr: sgrBody, text: label}, {sgr: sgrLink, text: link}})
	}
	footer := "登录网页点击右上角铃铛「标为已读」后，本提醒将在 1 分钟内自动消失"
	if en {
		footer = "Mark as read via the bell icon on the web portal to clear within 1 min."
	}
	lines = append(lines, []noticeSpan{{sgr: sgrTime, text: footer}})
	return paintSSHNotice(lines, accent, true), paintSSHNotice(lines, accent, false)
}

// sshNoticeItemLines 排一条消息：标签、标题与时间，正文另起一行并与标题对齐。
func sshNoticeItemLines(n SSHNotice, en bool) [][]noticeSpan {
	const width = sshNoticeTextWidth - sshNoticeIndent
	indent := plainSpan(strings.Repeat(" ", sshNoticeIndent))

	title := sanitizeNoticeText(n.Title, sshNoticeTitleMaxRunes)
	if title == "" {
		if en {
			title = "Platform Notice"
		} else {
			title = "平台通知"
		}
	}
	lines := make([][]noticeSpan, 0, sshNoticeTitleMaxLines+sshNoticeBodyMaxLines)
	titleLines := wrapDisplay(title, width, sshNoticeTitleMaxLines)
	for i, text := range titleLines {
		lead := indent
		if i == 0 {
			lead = sshNoticePill(n.Priority, en)
			text = " " + text
		}
		lines = append(lines, []noticeSpan{lead, {sgr: sgrTitle, text: text}})
	}
	if !n.CreatedAt.IsZero() {
		stamp := noticeSpan{sgr: sgrTime, text: n.CreatedAt.In(beijingLocation).Format("(01-02 15:04)")}
		if last := len(lines) - 1; displayWidth(titleLines[last])+1+displayWidth(stamp.text) <= width {
			lines[last] = append(lines[last], plainSpan(" "), stamp)
		} else {
			lines = append(lines, []noticeSpan{indent, stamp})
		}
	}
	for _, text := range wrapDisplay(sanitizeNoticeText(n.Body, sshNoticeBodyMaxRunes), width, sshNoticeBodyMaxLines) {
		lines = append(lines, []noticeSpan{indent, {sgr: sgrBody, text: text}})
	}
	return lines
}

func noticeLineDisplayWidth(line []noticeSpan) int {
	total := 0
	for _, span := range line {
		if span.badge {
			total += displayWidth(span.text) + 2
		} else {
			total += displayWidth(span.text)
		}
	}
	return total
}

// paintSSHNotice 加上四周闭合边框并上色。彩色版的每一行都以 sgrReset 结尾，颜色不会带到用户的提示符里。
func paintSSHNotice(lines [][]noticeSpan, accent string, color bool) []byte {
	innerWidth := sshNoticeTextWidth
	for _, line := range lines {
		if w := noticeLineDisplayWidth(line); w > innerWidth {
			innerWidth = w
		}
	}
	var b strings.Builder
	paint := func(sgr string, text string) {
		if color && sgr != "" {
			text = "\x1b[" + sgr + "m" + text + sgrReset
		}
		b.WriteString(text)
	}
	tl, tr, bl, br, rule, bar := "+", "+", "+", "+", "=", "|"
	if color {
		tl, tr, bl, br, rule, bar = "┏", "┓", "┗", "┛", "━", "┃"
	}
	paint(accent, tl+strings.Repeat(rule, innerWidth+2)+tr)
	b.WriteByte('\n')
	for _, line := range lines {
		paint(accent, bar)
		b.WriteByte(' ')
		for _, span := range line {
			switch {
			case !span.badge:
				paint(span.sgr, span.text)
			case color:
				paint(span.sgr, " "+span.text+" ")
			default:
				paint("", "["+span.text+"]")
			}
		}
		if pad := innerWidth - noticeLineDisplayWidth(line); pad > 0 {
			b.WriteString(strings.Repeat(" ", pad))
		}
		b.WriteByte(' ')
		paint(accent, bar)
		b.WriteByte('\n')
	}
	paint(accent, bl+strings.Repeat(rule, innerWidth+2)+br)
	b.WriteByte('\n')
	return []byte(b.String())
}

// sshNoticeLink 返回平台网页的地址；未配置或不是 http(s) 地址时返回空串。
func sshNoticeLink(publicBaseURL string) string {
	u, err := url.Parse(sanitizeNoticeText(publicBaseURL, 300))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host + strings.TrimRight(u.EscapedPath(), "/") + sshNoticeWebPath
}

// ---------- 清理与折行 ----------

// terminalSequence 匹配完整的终端控制序列：CSI（颜色、光标移动）、OSC / DCS / SOS / PM / APC 及其携带的内容，
// 以及其余由 ESC 开头的短序列。C1 控制符是前两类的单字符写法。
var terminalSequence = regexp.MustCompile(
	`(?:\x1b\[|\x{9b})[0-?]*[ -/]*[@-~]` +
		`|(?:\x1b[\]PX^_]|[\x{90}\x{98}\x{9d}-\x{9f}])[^\x07\x1b\x{9c}]*(?:\x07|\x1b\\|\x{9c})?` +
		`|\x1b[ -/]*[0-~]`)

// sanitizeNoticeText 把不可信文本变成可以安全打印的一行，最多 maxRunes 个字符。
//
// 先整段去掉控制序列，只是为了不留下 “[31m” 这类残片；安全性由后面的逐字符白名单保证：只留可见字符，
// 连续空白合并成一个空格。ESC、其余 C0 / C1 控制符与 DEL 都不在白名单里，双向文字控制符与零宽字符也不在。
func sanitizeNoticeText(raw string, maxRunes int) string {
	var b strings.Builder
	count, space := 0, false
	for _, r := range terminalSequence.ReplaceAllString(strings.ToValidUTF8(raw, ""), "") {
		if unicode.IsSpace(r) {
			space = count > 0
			continue
		}
		if !unicode.IsPrint(r) {
			continue
		}
		if space {
			b.WriteByte(' ')
			count, space = count+1, false
		}
		if count >= maxRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	return strings.TrimSpace(b.String())
}

// runeDisplayWidth 返回字符在等宽终端里占的列数。只用于折行，拿不准的符号按 2 列算：宁可早折，不要超出。
func runeDisplayWidth(r rune) int {
	switch {
	case r < 0x300:
		return 1
	case unicode.In(r, unicode.Mn, unicode.Me):
		return 0
	case r >= 0x1100 && r <= 0x115f, // 谚文字母
		r >= 0x2600 && r <= 0x27bf,   // 杂项符号
		r >= 0x2e80 && r <= 0xa4cf,   // 部首、标点、假名、汉字、彝文
		r >= 0xac00 && r <= 0xd7a3,   // 谚文音节
		r >= 0xf900 && r <= 0xfaff,   // 兼容汉字
		r >= 0xfe30 && r <= 0xfe6f,   // 兼容标点
		r >= 0xff00 && r <= 0xff60,   // 全角字符
		r >= 0xffe0 && r <= 0xffe6,   // 全角符号
		r >= 0x1f000 && r <= 0x1faff, // 表情符号
		r >= 0x20000 && r <= 0x3fffd: // 扩展汉字
		return 2
	}
	return 1
}

func displayWidth(text string) int {
	width := 0
	for _, r := range text {
		width += runeDisplayWidth(r)
	}
	return width
}

// wrapDisplay 按显示列宽折行，最多 maxLines 行，放不下时末行以 ... 结尾。
func wrapDisplay(text string, width int, maxLines int) []string {
	lines := make([]string, 0, maxLines)
	for text != "" && len(lines) < maxLines {
		head, rest := splitDisplay(text, width)
		if rest != "" && len(lines) == maxLines-1 {
			if width > 3 {
				head, _ = splitDisplay(text, width-3)
			} else {
				head = ""
			}
			head += "..."
		}
		lines = append(lines, head)
		text = rest
	}
	return lines
}

// splitDisplay 切下不超过 width 列的一行。优先在空格或汉字旁边断开，整行是一个长单词时才从中间切。
func splitDisplay(text string, width int) (head string, rest string) {
	used, breakAt := 0, 0
	var prev rune
	for i, r := range text {
		if i > 0 && canBreakBetween(prev, r) {
			breakAt = i
		}
		used += runeDisplayWidth(r)
		if used > width {
			if breakAt == 0 {
				breakAt = i
			}
			return strings.TrimRight(text[:breakAt], " "), strings.TrimLeft(text[breakAt:], " ")
		}
		prev = r
	}
	return text, ""
}

// canBreakBetween 判断能否在两个字符之间换行；标点不放到行首，左括号不留在行尾。
func canBreakBetween(prev rune, next rune) bool {
	if strings.ContainsRune("，。、；：！？）】》」』”’…,.;:!?)]}%", next) || strings.ContainsRune("（【《「『“‘([{", prev) {
		return false
	}
	return prev == ' ' || next == ' ' || runeDisplayWidth(prev) == 2 || runeDisplayWidth(next) == 2
}
