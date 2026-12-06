package webview

// Notifications on macOS: UNUserNotificationCenter. It only works for a
// program that runs from its application bundle (an unbundled one makes
// the framework raise), and the first notification asks the user for
// permission; until it is given, or if it is refused, nothing shows.

import (
	"strconv"
	"sync"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

var (
	notifyOnce   sync.Once
	notifyCenter objc.ID
	notifySeq    int
)

const (
	unAuthSound = 1 << 1
	unAuthAlert = 1 << 2
	// UNNotificationPresentationOptions: sound, list and banner (macOS
	// 11 and later; alert before that).
	unPresentSound  = 1 << 1
	unPresentAlert  = 1 << 2
	unPresentList   = 1 << 3
	unPresentBanner = 1 << 4
)

// notificationCenter is the user notification center, set up once with a
// delegate (notifications show while the app is in front, and a click on
// one shows the app), or 0 where notifications cannot be used.
func notificationCenter() objc.ID {
	notifyOnce.Do(func() {
		if _, err := purego.Dlopen("/System/Library/Frameworks/UserNotifications.framework/UserNotifications", purego.RTLD_NOW|purego.RTLD_GLOBAL); err != nil {
			return
		}
		b := cls("NSBundle").Send(sel("mainBundle"))
		if b == 0 || b.Send(sel("bundleIdentifier")) == 0 {
			return // not run from the app bundle
		}
		if objc.GetClass("UNUserNotificationCenter") == 0 {
			return
		}
		present := uint(unPresentSound | unPresentAlert)
		if macOSVersion().Major >= 11 {
			present = unPresentSound | unPresentList | unPresentBanner
		}
		if _, err := objc.RegisterClass("RemoHopNotificationDelegate", objc.GetClass("NSObject"),
			[]*objc.Protocol{objc.GetProtocol("UNUserNotificationCenterDelegate")}, nil, []objc.MethodDef{
				{Cmd: sel("userNotificationCenter:willPresentNotification:withCompletionHandler:"),
					Fn: func(self objc.ID, _ objc.SEL, center, note objc.ID, done objc.Block) {
						callBlock(done, uintptr(present))
					}},
				{Cmd: sel("userNotificationCenter:didReceiveNotificationResponse:withCompletionHandler:"),
					Fn: func(self objc.ID, _ objc.SEL, center, resp objc.ID, done objc.Block) {
						if a := theApp; a != nil && a.cfg.OnReopen != nil {
							a.cfg.OnReopen()
						}
						callBlock(done, 0)
					}},
			}); err != nil {
			return
		}
		center := cls("UNUserNotificationCenter").Send(sel("currentNotificationCenter"))
		if center == 0 {
			return
		}
		center.Send(sel("setDelegate:"), alloc("RemoHopNotificationDelegate").Send(sel("init")))
		// Kept for the life of the process: the center may call it later.
		asked := objc.NewBlock(func(_ objc.Block, granted bool, err objc.ID) {})
		center.Send(sel("requestAuthorizationWithOptions:completionHandler:"), uint(unAuthAlert|unAuthSound), asked)
		notifyCenter = center
	})
	return notifyCenter
}

// Notify shows a notification. Called on the main thread (the shell
// dispatches it there).
func (a *macApp) Notify(title, text string) {
	center := notificationCenter()
	if center == 0 {
		return
	}
	pool := alloc("NSAutoreleasePool").Send(sel("init"))
	defer pool.Send(sel("drain"))
	content := alloc("UNMutableNotificationContent").Send(sel("init"))
	content.Send(sel("setTitle:"), nsStr(title))
	content.Send(sel("setBody:"), nsStr(text))
	content.Send(sel("setSound:"), cls("UNNotificationSound").Send(sel("defaultSound")))
	notifySeq++
	id := nsStr("remohop-" + strconv.Itoa(notifySeq))
	req := cls("UNNotificationRequest").Send(sel("requestWithIdentifier:content:trigger:"), id, content, objc.ID(0))
	center.Send(sel("addNotificationRequest:withCompletionHandler:"), req, objc.ID(0))
	content.Send(sel("release"))
}
