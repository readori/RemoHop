package unattended

import (
	"errors"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	sasDLL      = windows.NewLazySystemDLL("sas.dll")
	procSendSAS = sasDLL.NewProc("SendSAS")
)

func sasPolicy() (uint32, bool) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, sasKey, registry.QUERY_VALUE)
	if err != nil {
		return 0, false
	}
	defer k.Close()
	v, _, err := k.GetIntegerValue("SoftwareSASGeneration")
	if err != nil {
		return 0, false
	}
	return uint32(v), true
}

// SASPolicyAllows reports whether the SoftwareSASGeneration policy lets
// services raise Ctrl+Alt+Del.
func SASPolicyAllows() bool { return sasAllowed(sasPolicy()) }

// SASAvailable reports whether this process can raise Ctrl+Alt+Del, and if
// not, why.
func SASAvailable() (bool, string) {
	if !Active() {
		return false, "only the RemoHop service with unattended access can send Ctrl+Alt+Del (remohop service install --unattended)"
	}
	if err := procSendSAS.Find(); err != nil {
		return false, "sas.dll is not available on this edition of Windows"
	}
	if !sasAllowed(sasPolicy()) {
		return false, SASPolicyHint
	}
	return true, ""
}

// SendSAS raises the secure attention sequence (Ctrl+Alt+Del) on the console
// session. Windows does it for a service only when the SoftwareSASGeneration
// policy allows services; SendSAS itself reports nothing.
func SendSAS() error {
	if ok, why := SASAvailable(); !ok {
		return errors.New(why)
	}
	procSendSAS.Call(0) // AsUser = FALSE: the caller is a service
	return nil
}

const sasKey = `SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System`

// AllowSAS lets services raise Ctrl+Alt+Del (the SoftwareSASGeneration
// policy), so that the service with unattended access can send it. It
// needs an administrator. changed is false when the policy already allowed
// it. A policy set by a domain's Group Policy may be written back by it.
func AllowSAS() (c SASChange, changed bool, err error) {
	prev, had := sasPolicy()
	if sasAllowed(prev, had) {
		return SASChange{}, false, nil
	}
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, sasKey, registry.SET_VALUE|registry.QUERY_VALUE)
	if err != nil {
		return SASChange{}, false, err
	}
	defer k.Close()
	c = SASChange{Prev: prev, HadPrev: had, Set: sasAllowValue(prev, had)}
	if err := k.SetDWordValue("SoftwareSASGeneration", c.Set); err != nil {
		return SASChange{}, false, err
	}
	return c, true, nil
}

// RestoreSAS puts back what AllowSAS changed, unless the policy has been
// changed since. It needs an administrator.
func RestoreSAS(c SASChange) error {
	cur, had := sasPolicy()
	if !sasRestore(c, cur, had) {
		return nil
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, sasKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if c.HadPrev {
		return k.SetDWordValue("SoftwareSASGeneration", c.Prev)
	}
	return k.DeleteValue("SoftwareSASGeneration")
}
