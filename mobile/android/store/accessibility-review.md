# Google Play review: the accessibility service

What to give Google Play so that a reviewer finds RemoHop's prominent
disclosure for its use of the AccessibilityService API, and what to record
for the video Play asks for with every submission.

Background: Play rejected com.remohop.app three times with "Missing
prominent disclosure". The first two times (up to early December 2026) the
disclosure was a dialog deep in host mode. The third time (1.0.6, 1033,
rejected Dec 9) it was a full screen reachable from Settings and from host
mode, but Play's User Data policy wants it "in the normal usage of the app",
without going into a menu or settings. From 1.0.7 on:

- **The disclosure opens by itself the first time the app is opened**, full
  screen, before anything else, with **Agree** and **No thanks**. It comes
  up once (also once after updating from an older version, unless the owner
  already agreed or saw it when switching on host mode).
- **This device** (Settings → This device) starts with a card, "Let
  approved devices control this phone (uses an Accessibility service)",
  whether host mode is on or not, with its state and **Turn on**. The main
  Settings page also has a row, "Remote control (Accessibility service)",
  that opens the same page.
- **Turn on** opens a full-screen page titled "Accessibility service
  disclosure" with **Agree** and **No thanks**. Only Agree opens Android's
  accessibility settings. No thanks, Back and leaving the screen are a
  decline and change nothing.
- The disclosure also comes up by itself the first time host mode ("Allow
  remote connection") is switched on, from **Allow control** for a
  connected device, and from a request's **Turn on control**.
- No path in the app opens the accessibility settings to switch the service
  on without Agree (a unit test checks the sources).
- The time of Agree is kept on the phone only and shown on the card
  ("Agreed on …"), with **Turn off and withdraw consent**.
- A service switched on straight from Android's settings, without Agree, is
  not used: the app performs no input and shows the disclosure the next
  time it is opened.
- `isAccessibilityTool` is not set: RemoHop is not an accessibility tool.

## (a) App access instructions

Paste this into Play Console → App content → App access ("All or some
functionality is restricted" → Add instructions). No account or login is
needed.

> **Name:** Accessibility service disclosure (remote control)
>
> No login is needed. The in-app disclosure for the AccessibilityService
> API opens by itself, full screen, the first time RemoHop is opened after
> installing it: "Accessibility service disclosure", with "Agree" and
> "No thanks".
>
> To open it again later:
>
> 1. Open RemoHop.
> 2. Tap the gear icon (⚙, Settings) at the top right of the first screen.
> 3. In Settings, under "This device", tap "Remote control (Accessibility
>    service)" (or "Allow remote connection"). The "This device" page opens.
> 4. The first card on that page is "Let approved devices control this
>    phone (uses an Accessibility service)". Tap its "Turn on" button.
> 5. The full-screen "Accessibility service disclosure" opens. It explains
>    the use of the AccessibilityService API, what data the service
>    accesses and that none of it leaves the phone. "Agree" opens Android's
>    accessibility settings; "No thanks" (or Back) leaves the service off.
>
> It also appears automatically when the service is switched on from
> Android's settings without Agree.
>
> To see the service in use you need a second device with RemoHop (the
> desktop app from remohop.com, or RemoHop on another phone): after Agree,
> switch on "RemoHop remote control" in Android's accessibility settings,
> switch on "Allow remote connection", and connect from the second device
> with the ID and password shown; allow the request on the phone with
> "Also let them control this phone" ticked. The video linked in the
> Accessibility API declaration shows this.

If the app language is Chinese, the disclosure on first start is "无障碍服务使用说明"
with 同意 / 不同意, and the steps to open it again are: ⚙ → 本机 → "远程控制（无障碍服务）"
→ card "允许批准的设备控制这台手机（使用无障碍服务）" → 开启 → "无障碍服务使用说明" with
同意 / 不同意.

## (b) The video (under about 90 seconds)

Record on a real phone, in English, with the screen recorder (no sound
needed; add short captions if you can). Upload it to YouTube as unlisted
(not private) and paste the link in the declaration form. A new link is
needed with every submission, so record it on the build you submit.

The second device can be a computer running the RemoHop desktop app or the
browser console; record its screen too and show it side by side or cut
between the two, so that it is clear the input comes from it.

| Time | Shot | Caption |
| --- | --- | --- |
| 0:00–0:05 | Freshly installed: tap the RemoHop icon. The full-screen "Accessibility service disclosure" opens by itself, before anything else. | "First start: the disclosure comes first" |
| 0:05–0:25 | Scroll slowly through every section, top to bottom, so each can be read. | "Prominent disclosure: what it does, what data it accesses, how it is used" |
| 0:25–0:30 | Tap **No thanks**. The app opens; nothing was switched on. | "Declining leaves control off" |
| 0:30–0:35 | Tap ⚙ → "Remote control (Accessibility service) · Off". The card at the top of This device says "Off: devices you allow can only view this phone". | "Remote control uses an Accessibility service" |
| 0:35–0:45 | Tap **Turn on**: the same disclosure. The button reads **Read on** until the text has been scrolled to the end; scroll to the end, then tap **Agree**. | "Agree is the only way on, after reading" |
| 0:45–0:55 | Android's accessibility settings open. Open "RemoHop remote control" (under Downloaded apps or Installed apps), switch it on, confirm Android's own dialog. | "Enable the service in Android's settings" |
| 0:55–1:00 | Back in RemoHop: the card says "On" and "Agreed on …". Switch on "Allow remote connection"; the ID and password show. | "Consent is recorded on the phone" |
| 1:00–1:10 | On the second device, connect with the ID and password. On the phone the request dialog: tick "Also let them control this phone", tap Allow, then Android's screen sharing prompt: Start. | "The owner approves the session with Control" |
| 1:10–1:25 | From the second device: tap an app icon on the phone, swipe back, scroll a list, tap a text field and type a few words, press Back and Home. Show both screens. | "Core feature: an approved device controls this phone" |
| 1:25–1:30 | Disconnect. On the card tap **Turn off and withdraw consent**; it shows "Off". | "Turn it off and withdraw at any time" |

The control part (1:00–1:25) is required: Play asks for a video
"showcasing the core functionality feature that uses the
AccessibilityService API", and that feature is the approved device
controlling the phone. A video that stops at the settings toggle shows the
disclosure but not the use. The owner types the phone's connection
password on the second device (or pairs it first); whoever records does
not need to know it, and the password must not be visible in the video
(cover or crop that moment).

Before recording, remove any other app that shows an accessibility service
with the same name (an old test build), so that the list in Android's
settings has one "RemoHop remote control".

Do not show any real password, personal data or other apps' private
content in the video.

## (c) The Accessibility API declaration

Play Console → App content → Accessibility API. Suggested answers:

- **Is your app an accessibility tool (IsAccessibilityTool)?** No.
- **Core functionality that uses the API:** Remote control of this phone by
  a device the owner approves.
- **Description** (paste):

> RemoHop is a remote-control app. Its optional host mode lets a device
> that the phone's owner approves (the RemoHop desktop app, the browser
> console or another phone) view this phone and, if the owner allows it,
> control it, for example so that a family member can help with a setting.
> Controlling the phone is the core functionality that needs the
> AccessibilityService API: the service performs the approved device's
> input with dispatchGesture (taps, long presses, swipes, scrolling and
> pinch) and performGlobalAction (Back, Home, Recent apps, notifications,
> quick settings), and types the approved device's keys into the focused
> field: on Android 13 and later through the field's input connection
> (flagInputMethodEditor, alongside the owner's own keyboard, which it
> does not replace), otherwise with ACTION_SET_TEXT or, when that is not
> possible, by putting the text on the clipboard and ACTION_PASTE.
>
> It retrieves window content only to find the focused input field
> (findFocus) and read its current text, so it can add or delete
> characters. That text stays on the device: it is not collected, stored,
> logged or transmitted, and the service sends no data off the device. The
> picture the other device sees comes from MediaProjection screen sharing,
> which Android asks the owner to allow every time, and goes end-to-end
> encrypted only to the approved device.
>
> The service is off until the owner reads a full-screen prominent
> disclosure ("Accessibility service disclosure") and taps Agree. The
> disclosure opens by itself the first time the app is opened, and again
> from Turn on (Settings → This device) at any time; only then does the app open the system's accessibility
> settings. Declining, Back or leaving the screen is not consent. The app
> records the time of consent on the device and does not use the service
> without it. The service acts only during a session the owner approved
> with "control" ticked, and the owner can turn it off and withdraw consent
> on the app's This device page, or in Android's accessibility settings, at
> any time. The app does not set isAccessibilityTool.

- **Video link:** the unlisted YouTube link from (b).

The store listing's full description now has an "ACCESSIBILITY SERVICE"
section (en-US and zh-CN) that documents the same use, as the policy
requires.

## (d) Checklist before sending for review

1. [ ] Build a new release (a higher versionCode) from this change and
       upload it to the track under review.
2. [ ] Update the store listing's full description from
       `mobile/android/store/listing/en-US/full_description.txt` and
       `zh-CN/full_description.txt` (both under 4000 characters).
3. [ ] Record the video from (b) on that build, upload it unlisted, and put
       the new link in the Accessibility API declaration (c).
4. [ ] Update the Accessibility API declaration text from (c).
5. [ ] Update App access with the instructions from (a).
6. [ ] Check that the privacy policy at remohop.com/privacy is deployed
       with the corrected accessibility service paragraph.
7. [ ] Send for review. In the reply to the rejection (Policy status →
       Appeal or the Help Center form), say where the disclosure is: it
       opens by itself on the app's first start, and from Settings → This
       device → Turn on.

---

## 中文摘要

Google Play 三次以“缺少显著披露”拒绝了 com.remohop.app。前两次披露藏在被控模式深处；第三次（1.0.6，12-09）已经能从设置和被控模式打开，但政策要求披露出现在应用的正常使用中，不能要用户进菜单或设置去找。从 1.0.7 起：

- **第一次打开应用时，整页的“无障碍服务使用说明”会自己弹出**，在其他内容之前，带“同意”和“不同意”。只弹一次（从旧版本升级后也弹一次，除非之前已经同意过或已经看过）。
- **本机** 页最上方总有一张卡片“允许批准的设备控制这台手机（使用无障碍服务）”，显示状态和 **开启** 按钮；设置首页也有一行“远程控制（无障碍服务）”。
- **开启** 会打开同一份说明，只有点 **同意** 才会打开系统无障碍设置；点“不同意”、返回或离开页面都算拒绝。如果首次启动时没有显示过，第一次打开“允许远程连接”时也会自动显示。
- 应用在手机上记录同意的时间（“已于 … 同意”），并可“关闭并撤回同意”。没有同意就在系统设置里开启的服务不会被使用，下次打开应用时会显示说明。
- 不设置 isAccessibilityTool。

提交前：(a) 把上面的步骤贴到 Play 管理中心的“应用访问权限”；(b) 按镜头表录一段 90 秒以内的新视频（新装后首次打开就弹出说明页、同意、在系统设置里开启、第二台设备控制手机、拒绝时控制保持关闭），以不公开方式上传到 YouTube；(c) 用上面的文字填写无障碍 API 声明，并附上视频链接；(d) 构建新版本、更新商店描述、确认隐私政策已部署，然后提交审核。
