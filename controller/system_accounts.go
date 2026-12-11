package main

import "strings"

// 计算节点上的系统账号（守护进程）不是平台用户：不计费、不自动建 users 积分行、
// 不下发限速、GPU 限制或清理进程。新版 agent 已不上报真实 UID < 1000 的进程；
// 这里按常见守护进程账号名兜底，覆盖旧版 agent 的上报和补报。
var knownSystemAccountNames = map[string]struct{}{
	"root": {}, "daemon": {}, "bin": {}, "sys": {}, "sync": {}, "games": {}, "man": {}, "lp": {},
	"mail": {}, "news": {}, "uucp": {}, "proxy": {}, "www-data": {}, "backup": {}, "list": {},
	"irc": {}, "gnats": {}, "nobody": {}, "nfsnobody": {},
	"messagebus": {}, "dbus": {}, "syslog": {}, "uuidd": {}, "tcpdump": {}, "tss": {}, "sshd": {},
	"landscape": {}, "pollinate": {}, "fwupd-refresh": {}, "usbmux": {}, "dnsmasq": {},
	"avahi": {}, "avahi-autoipd": {}, "rtkit": {}, "kernoops": {}, "whoopsie": {}, "colord": {},
	"geoclue": {}, "pulse": {}, "saned": {}, "hplip": {}, "speech-dispatcher": {},
	"cups-pk-helper": {}, "cups-browsed": {}, "gnome-initial-setup": {}, "gdm": {}, "gdm3": {},
	"lightdm": {}, "sddm": {}, "nm-openvpn": {}, "nm-openconnect": {}, "polkitd": {}, "statd": {},
	"rpc": {}, "rpcuser": {}, "sssd": {}, "lxd": {}, "dhcpcd": {}, "chrony": {}, "ntp": {}, "ntpsec": {},
	"postfix": {}, "mysql": {}, "postgres": {}, "redis": {}, "mongodb": {}, "clamav": {},
	"munge": {}, "slurm": {}, "netdata": {}, "nvidia-persistenced": {}, "ollama": {}, "xrdp": {},
	"nx": {}, "libvirt-qemu": {}, "libvirt-dnsmasq": {},
}

// isSystemAccountName 只看账号名：已知守护进程账号，以及 systemd-*、_*、Debian-* 这类系统账号命名。
func isSystemAccountName(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	if _, ok := knownSystemAccountNames[strings.ToLower(name)]; ok {
		return true
	}
	return strings.HasPrefix(name, "systemd-") || strings.HasPrefix(name, "_") || strings.HasPrefix(name, "Debian-")
}

// reportedRegularAccounts 是节点上报的普通账号（agent 只上报 UID >= 1000、家目录在 /home 且可登录的账号）。
// 与系统账号同名的普通账号以节点上报为准，不当作系统账号。
func reportedRegularAccounts(locals []NodeLocalUser) map[string]struct{} {
	out := make(map[string]struct{}, len(locals))
	for _, u := range locals {
		name := strings.TrimSpace(u.LocalUsername)
		if name == "" || (u.UID != nil && *u.UID > 0 && *u.UID < 1000) {
			continue
		}
		out[name] = struct{}{}
	}
	return out
}

func isNodeSystemAccount(name string, regular map[string]struct{}) bool {
	if !isSystemAccountName(name) {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(name), "root") {
		return true
	}
	_, isRegular := regular[strings.TrimSpace(name)]
	return !isRegular
}
