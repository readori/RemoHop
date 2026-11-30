package sysproxy

import (
	"golang.org/x/sys/windows/registry"
)

// The current user's Internet Options, where Windows keeps the proxy that
// browsers and most programs use, and where an organisation's group policy
// puts it.
const internetSettings = `Software\Microsoft\Windows\CurrentVersion\Internet Settings`

func init() {
	readSystem = func() (System, error) {
		k, err := registry.OpenKey(registry.CURRENT_USER, internetSettings, registry.QUERY_VALUE)
		if err != nil {
			return System{}, err
		}
		defer k.Close()
		enable, _, _ := k.GetIntegerValue("ProxyEnable")
		server, _, _ := k.GetStringValue("ProxyServer")
		override, _, _ := k.GetStringValue("ProxyOverride")
		pac, _, _ := k.GetStringValue("AutoConfigURL")
		return parseWindows(enable != 0, server, override, pac, false), nil
	}
}
