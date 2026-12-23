package main

import (
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strconv"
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

	// 集群横幅的渲染上限；管理员输入已经在控制器校验，这里再做一层防御。
	sshBannerTitleMaxRunes       = 80
	sshBannerSubtitleMaxRunes    = 80
	sshBannerASCIIArtMaxLines    = 12
	sshBannerPolicyMaxLines      = 20
	sshBannerPolicyLineMaxRunes  = 300
	sshBannerHolidayNameMaxRunes = 60

	sshBannerDefaultSubtitle = "集群使用规范与提醒"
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

	// 集群横幅的节日强调色（金 / 绿）。
	sgrBannerTitle = "1;96"
	sgrBannerGold  = "1;33"
	sgrBannerGreen = "1;32"

	// 节假日横幅的自然色：不随主题变化。
	sgrHolidayRed        = "1;91"
	sgrHolidayGreen      = "1;92"
	sgrHolidayGold       = "1;93"
	sgrHolidayMagenta    = "1;95"
	sgrHolidayCyan       = "1;96"
	sgrHolidayWhite      = "1;97"
	sgrHolidayOrange     = "38;5;208"
	sgrHolidayGreenBadge = "1;30;102"
)

// sshBannerPalette 是配色主题对应的 SGR 参数：边框、字符画与标题、使用提醒、强调色。
type sshBannerPalette struct {
	border string
	title  string
	policy string
	accent string
}

// sshBannerPaletteFor 返回主题调色板，未知或空主题按赛博青蓝（cyan）处理。
func sshBannerPaletteFor(theme string) sshBannerPalette {
	switch strings.ToLower(strings.TrimSpace(theme)) {
	case "pink":
		return sshBannerPalette{border: "1;95", title: "38;5;205", policy: "38;5;205", accent: "1;93"}
	case "festive":
		return sshBannerPalette{border: "1;91", title: "1;93", policy: "1;97", accent: "1;93"}
	case "emerald":
		return sshBannerPalette{border: "1;92", title: "1;96", policy: "1;92", accent: "1;96"}
	case "amber":
		return sshBannerPalette{border: "1;93", title: "1;97", policy: "1;93", accent: "1;97"}
	case "violet":
		return sshBannerPalette{border: "1;95", title: "1;94", policy: "1;95", accent: "1;94"}
	default:
		return sshBannerPalette{border: "1;96", title: "1;97", policy: "1;96", accent: "1;97"}
	}
}

// noticeSpan 是一段同色文字。badge 在彩色版里是色块，在纯文本版里写成 [文字]，两者宽度相同。
type noticeSpan struct {
	sgr     string
	text    string
	badge   bool
	divider bool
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

// sshNoticeUserLines 排一个账号的未读消息区块（抬头、消息明细与绑定提示），返回内容与主题强调色。
func sshNoticeUserLines(u SSHNoticeUser) (lines [][]noticeSpan, accent string) {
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
	lines = [][]noticeSpan{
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
	return lines, accent
}

// sshNoticeFooterText 返回提示用户去平台标为已读的页脚文案。
func sshNoticeFooterText(u SSHNoticeUser) string {
	if strings.EqualFold(strings.TrimSpace(u.Lang), "en") {
		return "Mark as read via the bell icon on the web portal to clear within 1 min."
	}
	return "登录网页点击右上角铃铛「标为已读」后，本提醒将在 1 分钟内自动消失"
}

// renderSSHNotices 生成一个账号的横幅，返回彩色版与纯文本版。
// 标题与正文来自平台消息，其中可能有其他用户填写的内容（例如约卡留言），排版前一律先清理。
func renderSSHNotices(u SSHNoticeUser, publicBaseURL string) (ansi []byte, plain []byte) {
	lines, accent := sshNoticeUserLines(u)
	en := strings.EqualFold(strings.TrimSpace(u.Lang), "en")
	// 地址单独占行尾且不折行，终端才能把它整段识别成链接。
	if link := sshNoticeLink(publicBaseURL); link != "" {
		label := "平台入口: "
		if en {
			label = "Portal: "
		}
		lines = append(lines, []noticeSpan{{sgr: sgrBody, text: label}, {sgr: sgrLink, text: link}})
	}
	lines = append(lines, []noticeSpan{{sgr: sgrTime, text: sshNoticeFooterText(u)}})
	return paintSSHNotice(lines, accent, true), paintSSHNotice(lines, accent, false)
}

// sshBannerBodyLines 排集群横幅的主体（Logo、标题、规范与节假日活动），不含平台入口。
func sshBannerBodyLines(b SSHBanner, pal sshBannerPalette) [][]noticeSpan {
	title := sanitizeNoticeText(b.Title, sshBannerTitleMaxRunes)
	if title == "" {
		title = "Bursar"
	}
	subtitle := sanitizeNoticeText(b.Subtitle, sshBannerSubtitleMaxRunes)
	if subtitle == "" {
		subtitle = sshBannerDefaultSubtitle
	}
	lines := make([][]noticeSpan, 0, 32)
	if b.Holiday != nil {
		lines = append(lines, sshBannerHolidayLogoLines(b.Holiday.AtmosphereEffect, pal.title)...)
		lines = append(lines, nil)
	} else if art := sanitizeNoticeArt(b.ASCIIArt, sshBannerASCIIArtMaxLines, sshNoticeTextWidth); len(art) > 0 {
		for _, artLine := range art {
			lines = append(lines, []noticeSpan{{sgr: pal.title, text: artLine}})
		}
		lines = append(lines, nil)
	}
	header := title + " | " + subtitle
	for _, text := range wrapDisplay(header, sshNoticeTextWidth, 2) {
		lines = append(lines, []noticeSpan{{sgr: pal.title, text: text}})
	}

	policy := make([][]noticeSpan, 0)
	for i, raw := range b.PolicyLines {
		if i >= sshBannerPolicyMaxLines {
			break
		}
		text := sanitizeNoticeText(raw, sshBannerPolicyLineMaxRunes)
		if text == "" {
			continue
		}
		for _, wrapped := range wrapDisplay(text, sshNoticeTextWidth, 3) {
			policy = append(policy, []noticeSpan{{sgr: pal.policy, text: wrapped}})
		}
	}
	if len(policy) > 0 {
		lines = append(lines, nil)
		lines = append(lines, policy...)
	}

	if b.Holiday != nil {
		lines = append(lines, nil)
		lines = append(lines, sshBannerHolidayLines(*b.Holiday)...)
	}
	return lines
}

// renderSSHBanner 生成集群级动态 SSH 登录横幅，返回彩色版与纯文本版。
// 内容全部来自管理员配置与活动的公开字段，排版前同样先清理控制序列。
// 节假日生效时，顶部 Logo 自动动态切换为“多色节日图案 + Bursar”单层融合样式，不拆成两层框。
func renderSSHBanner(b SSHBanner, publicBaseURL string) (ansi []byte, plain []byte) {
	pal := sshBannerPaletteFor(b.Theme)
	lines := sshBannerBodyLines(b, pal)
	if link := sshNoticeLink(publicBaseURL); link != "" {
		lines = append(lines, nil, []noticeSpan{{sgr: pal.policy, text: "平台入口: "}, {sgr: sgrLink, text: link}})
	}
	return paintSSHNotice(lines, pal.border, true), paintSSHNotice(lines, pal.border, false)
}

// renderSSHCombinedBannerAndNotices 把集群横幅与个人未读消息合并进同一个框，返回彩色版与纯文本版。
// 顶部为集群横幅（Logo、标题、规范与节假日活动），中间用分隔线隔开个人未读消息，底部只保留一个平台入口。
func renderSSHCombinedBannerAndNotices(b SSHBanner, u SSHNoticeUser, publicBaseURL string) (ansi []byte, plain []byte) {
	pal := sshBannerPaletteFor(b.Theme)
	lines := sshBannerBodyLines(b, pal)
	noticeLines, noticeAccent := sshNoticeUserLines(u)
	lines = append(lines, []noticeSpan{{sgr: noticeAccent, divider: true}})
	lines = append(lines, noticeLines...)
	if link := sshNoticeLink(publicBaseURL); link != "" {
		lines = append(lines, nil, []noticeSpan{{sgr: pal.policy, text: "平台入口: "}, {sgr: sgrLink, text: link}})
	}
	lines = append(lines, []noticeSpan{{sgr: sgrTime, text: sshNoticeFooterText(u)}})
	// 个人消息有紧急/重要级别时提升外框颜色，其余沿用横幅主题。
	border := pal.border
	switch noticeAccent {
	case sgrCritical, sgrHigh:
		border = noticeAccent
	}
	return paintSSHNotice(lines, border, true), paintSSHNotice(lines, border, false)
}

var sshBannerDefaultWordmark = []string{
	"██████╗ ██╗   ██╗██████╗ ███████╗ █████╗ ██████╗",
	"██╔══██╗██║   ██║██╔══██╗██╔════╝██╔══██╗██╔══██╗",
	"██████╔╝██║   ██║██████╔╝███████╗███████║██████╔╝",
	"██╔══██╗██║   ██║██╔══██╗╚════██║██╔══██║██╔══██╗",
	"██████╔╝╚██████╔╝██║  ██║███████║██║  ██║██║  ██║",
	"╚═════╝  ╚═════╝ ╚═╝  ╚═╝╚══════╝╚═╝  ╚═╝╚═╝  ╚═╝",
}

// sshBannerHolidayLogoLines 生成节假日动态顶部 Logo：左侧 13 列多色节日图案 + 右侧 Bursar 立体字。
func sshBannerHolidayLogoLines(effect string, titleSGR string) [][]noticeSpan {
	emblem := sshBannerHolidayArt(effect)
	rows := max(len(emblem), len(sshBannerDefaultWordmark))
	out := make([][]noticeSpan, 0, rows)
	for i := 0; i < rows; i++ {
		var line []noticeSpan
		if i < len(emblem) {
			line = append(line, emblem[i]...)
		} else {
			line = append(line, plainSpan(strings.Repeat(" ", 13)))
		}
		if i < len(sshBannerDefaultWordmark) {
			line = append(line, plainSpan("   "), noticeSpan{sgr: titleSGR, text: sshBannerDefaultWordmark[i]})
		}
		out = append(out, line)
	}
	return out
}

// sanitizeNoticeArt 把管理员配置的字符画清理成若干行：去掉终端控制序列与不可见字符，保留行首缩进，
// 每行按显示列宽裁到 maxWidth，最多 maxLines 行，并去掉首尾空行。
func sanitizeNoticeArt(raw string, maxLines int, maxWidth int) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	cleaned := strings.ToValidUTF8(raw, "")
	cleaned = strings.ReplaceAll(cleaned, "\r\n", "\n")
	cleaned = strings.ReplaceAll(cleaned, "\r", "\n")
	cleaned = terminalSequence.ReplaceAllString(cleaned, "")
	out := make([]string, 0, maxLines)
	for _, line := range strings.Split(cleaned, "\n") {
		var b strings.Builder
		width := 0
		for _, r := range line {
			if r == '\t' {
				r = ' '
			}
			if !unicode.IsPrint(r) {
				continue
			}
			w := runeDisplayWidth(r)
			if width+w > maxWidth {
				break
			}
			b.WriteRune(r)
			width += w
		}
		out = append(out, strings.TrimRight(b.String(), " "))
	}
	for len(out) > 0 && out[0] == "" {
		out = out[1:]
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	if len(out) > maxLines {
		out = out[:maxLines]
	}
	return out
}

// sshBannerHolidayLines 在单层横幅内排紧凑的节假日活动说明（不含双层分隔线）。
func sshBannerHolidayLines(h SSHBannerHoliday) [][]noticeSpan {
	lines := make([][]noticeSpan, 0, 5)
	name := sanitizeNoticeText(h.Name, sshBannerHolidayNameMaxRunes)
	if name == "" {
		name = "节日活动"
	}
	head := []noticeSpan{
		badgeSpan(sgrCriticalBadge, "节假日特惠"),
		plainSpan(" "),
		{sgr: sgrHolidayGold, text: name},
	}
	if h.DiscountEnabled && h.DiscountRate < 1 {
		badge := "算力优惠"
		switch {
		case h.DiscountRate <= 0:
			badge = "算力免费"
		case h.DiscountRate == 0.5:
			badge = "算力半价"
		}
		phrase := sshBannerHolidayDiscountPhrase(h.DiscountRate)
		combined := append(append([]noticeSpan{}, head...),
			plainSpan("  "),
			badgeSpan(sgrHolidayGreenBadge, badge),
			plainSpan(" "),
			noticeSpan{sgr: sgrHolidayGold, text: "GPU/CPU " + phrase},
		)
		if noticeLineDisplayWidth(combined) <= sshNoticeTextWidth {
			lines = append(lines, combined)
		} else {
			lines = append(lines, head, []noticeSpan{
				badgeSpan(sgrHolidayGreenBadge, badge),
				plainSpan(" "),
				{text: "GPU + CPU 积分消耗享 "},
				{sgr: sgrHolidayGold, text: phrase},
			})
		}
	} else {
		lines = append(lines, head)
	}
	window := fmt.Sprintf("活动时段: %s ~ %s (UTC+8)",
		h.StartAt.In(beijingLocation).Format("2006-01-02 15:04"),
		h.EndAt.In(beijingLocation).Format("2006-01-02 15:04"))
	for _, text := range wrapDisplay(window, sshNoticeTextWidth, 2) {
		lines = append(lines, []noticeSpan{{sgr: sgrTime, text: text}})
	}
	for _, text := range wrapDisplay("祝节日快乐、实验顺利、Loss 稳步收敛、早日 Accept!", sshNoticeTextWidth, 2) {
		lines = append(lines, []noticeSpan{{sgr: sgrHolidayWhite, text: text}})
	}
	return lines
}

// sshBannerHolidayDiscountPhrase 返回折扣文案，例如“5 折优惠 (0.5x)”“免费”。
func sshBannerHolidayDiscountPhrase(rate float64) string {
	if rate <= 0 {
		return "免费"
	}
	tenths := strconv.FormatFloat(math.Round(rate*1000)/100, 'f', -1, 64)
	rateText := strconv.FormatFloat(rate, 'f', -1, 64)
	return fmt.Sprintf("%s 折优惠 (%sx)", tenths, rateText)
}

// sshBannerHolidayArt 按氛围特效返回 5 行 13 列的多色节日图形。
func sshBannerHolidayArt(effect string) [][]noticeSpan {
	switch strings.ToLower(strings.TrimSpace(effect)) {
	case "snow":
		return [][]noticeSpan{
			{{sgr: sgrHolidayGreen, text: "      *      "}},
			{{sgr: sgrHolidayGreen, text: "     ***     "}},
			{{sgr: sgrHolidayGreen, text: "    *****    "}},
			{{sgr: sgrHolidayGreen, text: "   *******   "}},
			{{sgr: sgrHolidayGold, text: "     |||     "}},
		}
	case "lantern_fireworks":
		return [][]noticeSpan{
			{{sgr: sgrHolidayGold, text: "     ===     "}},
			{{sgr: sgrHolidayRed, text: "   (#####)   "}},
			{{sgr: sgrHolidayRed, text: "   (#####)   "}},
			{{sgr: sgrHolidayGold, text: "     ===     "}},
			{{sgr: sgrHolidayGold, text: "    / | \\    "}},
		}
	case "confetti":
		return [][]noticeSpan{
			{
				{sgr: sgrHolidayGold, text: "   \\"},
				{sgr: sgrHolidayCyan, text: "  |  "},
				{sgr: sgrHolidayMagenta, text: "/"},
				{text: "   "},
			},
			{
				{text: "  "},
				{sgr: sgrHolidayGold, text: "--"},
				{text: "  "},
				{sgr: sgrHolidayCyan, text: "*"},
				{text: "  "},
				{sgr: sgrHolidayMagenta, text: "--"},
				{text: "  "},
			},
			{
				{text: "   "},
				{sgr: sgrHolidayMagenta, text: "/"},
				{sgr: sgrHolidayCyan, text: "  |  "},
				{sgr: sgrHolidayGold, text: "\\"},
				{text: "   "},
			},
			{
				{text: "  "},
				{sgr: sgrHolidayCyan, text: "."},
				{text: "  "},
				{sgr: sgrHolidayGold, text: "*"},
				{text: " "},
				{sgr: sgrHolidayMagenta, text: "*"},
				{text: "  "},
				{sgr: sgrHolidayCyan, text: "."},
				{text: "  "},
			},
			{
				{text: "   "},
				{sgr: sgrHolidayGold, text: "*"},
				{text: "  "},
				{sgr: sgrHolidayCyan, text: "."},
				{text: "  "},
				{sgr: sgrHolidayMagenta, text: "*"},
				{text: "   "},
			},
		}
	case "petals":
		return [][]noticeSpan{
			{{text: "      "}, {sgr: sgrHolidayWhite, text: "."}, {text: "      "}},
			{{text: "    "}, {sgr: sgrHolidayWhite, text: "\\"}, {text: " "}, {sgr: sgrHolidayMagenta, text: "|"}, {text: " "}, {sgr: sgrHolidayWhite, text: "/"}, {text: "    "}},
			{{text: "  "}, {sgr: sgrHolidayMagenta, text: "--"}, {text: " "}, {sgr: sgrHolidayWhite, text: "(*)"}, {text: " "}, {sgr: sgrHolidayMagenta, text: "--"}, {text: "  "}},
			{{text: "    "}, {sgr: sgrHolidayWhite, text: "/"}, {text: " "}, {sgr: sgrHolidayMagenta, text: "|"}, {text: " "}, {sgr: sgrHolidayWhite, text: "\\"}, {text: "    "}},
			{{text: "      "}, {sgr: sgrHolidayWhite, text: "'"}, {text: "      "}},
		}
	case "matrix":
		return [][]noticeSpan{
			{{sgr: sgrHolidayGreen, text: "  </>   01   "}},
			{{sgr: sgrHolidayGreen, text: "  01    10   "}},
			{{sgr: sgrHolidayGreen, text: "  </>  { }   "}},
			{{sgr: sgrHolidayGreen, text: "  10    01   "}},
			{{sgr: sgrHolidayGreen, text: "    </> 01   "}},
		}
	case "halloween":
		return [][]noticeSpan{
			{{sgr: sgrHolidayGreen, text: "      _      "}},
			{{sgr: sgrHolidayOrange, text: "    .-\"-.    "}},
			{
				{sgr: sgrHolidayOrange, text: "   / "},
				{sgr: sgrHolidayGold, text: "o"},
				{sgr: sgrHolidayOrange, text: " "},
				{sgr: sgrHolidayGold, text: "o"},
				{sgr: sgrHolidayOrange, text: " \\   "},
			},
			{
				{sgr: sgrHolidayOrange, text: "  |   "},
				{sgr: sgrHolidayGold, text: "^"},
				{sgr: sgrHolidayOrange, text: "   |  "},
			},
			{{sgr: sgrHolidayOrange, text: "   \\ ___ /   "}},
		}
	case "moonlight":
		return [][]noticeSpan{
			{
				{text: "   "},
				{sgr: sgrHolidayCyan, text: "*"},
				{text: "  "},
				{sgr: sgrHolidayGold, text: ".--."},
				{text: "   "},
			},
			{
				{text: "     "},
				{sgr: sgrHolidayGold, text: "/   )"},
				{text: "  "},
				{sgr: sgrHolidayCyan, text: "*"},
			},
			{
				{text: "  "},
				{sgr: sgrHolidayCyan, text: "*"},
				{text: " "},
				{sgr: sgrHolidayGold, text: "|   ("},
				{text: "    "},
			},
			{
				{text: "     "},
				{sgr: sgrHolidayGold, text: "\\   )"},
				{text: "   "},
			},
			{
				{text: "   "},
				{sgr: sgrHolidayCyan, text: "*"},
				{text: "  "},
				{sgr: sgrHolidayGold, text: "'--'"},
				{text: " "},
				{sgr: sgrHolidayCyan, text: "*"},
				{text: " "},
			},
		}
	default: // fireflies 及未知特效
		return [][]noticeSpan{
			{{text: "  "}, {sgr: sgrHolidayGold, text: "*"}, {text: "   "}, {sgr: sgrHolidayCyan, text: "."}, {text: "   "}, {sgr: sgrHolidayGold, text: "*"}, {text: "  "}},
			{{text: "    "}, {sgr: sgrHolidayCyan, text: "."}, {text: "  "}, {sgr: sgrHolidayGold, text: "*"}, {text: "  "}, {sgr: sgrHolidayCyan, text: "."}, {text: "  "}},
			{{text: "  "}, {sgr: sgrHolidayGold, text: "*"}, {text: "   "}, {sgr: sgrHolidayCyan, text: "."}, {text: "   "}, {sgr: sgrHolidayGold, text: "*"}, {text: "  "}},
			{{text: "    "}, {sgr: sgrHolidayCyan, text: "."}, {text: "  "}, {sgr: sgrHolidayGold, text: "*"}, {text: "  "}, {sgr: sgrHolidayCyan, text: "."}, {text: "  "}},
			{{text: "  "}, {sgr: sgrHolidayGold, text: "*"}, {text: "   "}, {sgr: sgrHolidayCyan, text: "."}, {text: "   "}, {sgr: sgrHolidayGold, text: "*"}, {text: "  "}},
		}
	}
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
		if span.divider {
			continue
		}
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
		if len(line) == 1 && line[0].divider {
			continue
		}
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
		if len(line) == 1 && line[0].divider {
			if color {
				paint(line[0].sgr, "┣"+strings.Repeat("━", innerWidth+2)+"┫")
			} else {
				paint("", "+"+strings.Repeat("=", innerWidth+2)+"+")
			}
			b.WriteByte('\n')
			continue
		}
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
