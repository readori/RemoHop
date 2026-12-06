package desktop

// privacyCoverText is what the privacy cover says (a title and a line
// under it), in Chinese or else in English, following the language of the
// host's system (docs/design/privacy-mode.md, rule 4).
func privacyCoverText(chinese bool) [2]string {
	if chinese {
		return [2]string{
			"这台电脑正在被远程控制",
			"RemoHop 隐私模式已开启：远程会话期间，屏幕被遮挡，本地键盘和鼠标暂停使用。会话结束后自动恢复。",
		}
	}
	return [2]string{
		"This computer is being controlled remotely",
		"RemoHop privacy mode is on: the screen is covered and the local keyboard and mouse are paused during the remote session. Everything comes back when it ends.",
	}
}
