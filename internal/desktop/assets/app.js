// RemoHop desktop app page. It talks only to the app's own loopback server
// (see internal/localui for the security model) and, through postMessage,
// to the console of each host, which runs in an iframe of the in-process
// gateway (internal/web, embed mode). Text from other machines is only ever
// placed with textContent.
(function () {
  'use strict';
  const $ = id => document.getElementById(id);
  const motion = window.remohopMotion; // motion.js
  const base = location.pathname.replace(/[^/]*$/, '');

  // ---- language ----
  const T = {
    en: {
      'tab.connect': 'Connect', 'tab.computer': 'This computer', 'tab.settings': 'Settings',
      'tab.home': 'Home', 'tab.sessions': 'Sessions', 'nav.main': 'Main menu', 'nav.open': 'Open computers',
      'nav.collapse': 'Collapse the sidebar', 'nav.expand': 'Expand the sidebar',
      'me.title': 'This computer', 'me.off': 'Not reachable', 'me.on': 'Reachable', 'wiz.eyebrow': 'First start',
      'in.offnote': "Switch on to show this computer's ID and a password to give to whoever helps you.",
      'qc.title': 'Quick connect', 'qc.recent': 'Recently seen', 'qc.all': 'All saved computers', 'qc.none.t': 'No computers yet', 'qc.none': 'Type the ID that RemoHop shows on the other computer, then Connect. It is listed here afterwards.',
      'kpi.live': 'Connected now', 'kpi.live.s0': 'Nobody is connected', 'kpi.live.s': 'Control {c} · Files {f}',
      'kpi.queue': 'Needs you', 'kpi.queue.s0': 'Nobody is waiting', 'kpi.queue.s': 'Refused in {n} s without an answer',
      'kpi.saved': 'Saved computers', 'kpi.saved.s': '{n} online now', 'kpi.saved.s0': 'None saved yet',
      'link.sessions': 'Sessions', 'link.queue': 'Approval queue', 'link.connect': 'Address book',
      'act.title': 'Activity', 'act.ago': '60 min ago', 'act.now': 'now',
      'act.since': 'recorded since {t}', 'act.none': 'Nobody has connected in the last hour.', 'act.tip': '{t}: {n} connected', 'act.nodata': '{t}: not recorded',
      'act.peak': 'Peak {n}',
      'c.eyebrow': 'Address book', 'c.lead': 'Type an ID, a name you gave a computer, or host:port.',
      'f.all': 'All', 'c.search': 'Search saved computers', 'c.search.ph': 'Search', 'c.refresh': 'Check who is online', 'c.nomatch': 'No saved computer matches.',
      'col.name': 'Computer', 'col.platform': 'System', 'col.seen': 'Last seen online', 'col.id': 'ID', 'col.key': 'Key fingerprint',
      'lan.title': 'On this network', 'lan.looking': 'Looking for computers on this network…', 'lan.none': 'No computer on this network answered.',
      'lan.saved': 'Saved as {t}', 'lan.conflict': 'Key changed', 'lan.err': 'Could not look at this network: {m}',
      'lan.conflict.tip': 'Its key is not the one saved for {t}: it may be another computer pretending to be it.',
      'help.lan': 'Computers on this network running RemoHop with incoming connections on, found without a server. Connect uses their address; their key is checked when you connect, as always.',
      'help.lannone': 'A computer answers here when RemoHop runs on it with incoming connections on, and its firewall lets RemoHop through. On Windows that is the Allow you give when Windows asks, the first time incoming connections are switched on there; on a network Windows treats as public it may not answer at all. Connecting by its ID still works.',
      'sess.eyebrow': 'Sessions and approvals',
      'q.title': 'Needs you', 'q.none': 'Nothing needs you', 'q.open': 'Answer in the dialog', 'q.next': 'Waiting its turn',
      'sess.none': 'Nobody is connected to this computer.',
      'out.title': 'Computers open here', 'out.none': 'No computer is open.',
      'out.show': 'Show', 'out.connected': 'Connected', 'out.wait': 'Connecting…', 'out.closed': 'Not connected',
      'tr.none': 'No remembered devices.',
      'req.eyebrow': 'Connection request', 'set.eyebrow': 'Preferences',
      'wiz.title': 'Welcome to RemoHop', 'wiz.lead': 'Connect to your computers, or let someone help you.',
      'wiz.server': 'Rendezvous server', 'wiz.incoming': 'Let others connect to this computer now (each connection asks me)', 'next': 'Next', 'back': 'Back', 'done': 'Done', 'save': 'Save', 'cancel': 'Cancel',
      'auto': 'Auto', 'copy': 'Copy', 'copied': 'Copied', 'allow': 'Allow', 'deny': 'Deny', 'saved': 'Saved',
      'srv.official': 'Official server', 'srv.custom': 'My own server', 'srv.none': 'No server',
      'help.server': 'It introduces computers to each other by ID. The official server is run by RemoHop, with nothing to set up. Without a server, computers connect by address, on the same network. Connections are end-to-end encrypted; the server never sees them.',
      'tab.guide': 'Guide', 'guide.eyebrow': 'Help', 'guide.open': 'User guide', 'guide.toc': 'Contents', 'guide.search': 'Search the guide',
      'guide.more': 'More in the guide', 'guide.nomatch': 'Nothing in the guide matches.', 'pg.prev': 'Previous page', 'pg.next': 'Next page', 'set.g.help': 'Help and about', 'guide.err': 'The guide could not be loaded: {m}',
      'more': 'More about this', 'ff.about': 'About this download',
      'help.act': 'How many devices were connected to this computer during the last hour, in steps of two minutes. Dashed squares are minutes this window did not see.',
      'help.q': 'When someone asks to connect, the question comes in front of every window and waits here. A request nobody answers is refused after {n} s; Esc denies.',
      'help.live': 'Control and Files change what each device may do, at once. Disconnect everyone ends every connection; so does switching off Allow incoming connections.',
      'help.pw': 'A random password is made each time RemoHop starts, and New replaces it. Your own password stays until you change it: at least 8 characters, with letters and digits. Either way, every connection still asks you first.',
      'c.target': 'Computer ID or address', 'c.connect': 'Connect', 'c.saved': 'Saved computers', 'c.none': 'No saved computers yet.',
      'help.saved': "Computers you connected to or paired with, and your account's devices. A paired computer needs no password.",
      'p.online': 'Online', 'p.offline': 'Offline', 'p.unknown': 'Unknown', 'p.paired': 'Paired', 'p.account': 'Account', 'p.others': 'Other computers',
      'p.savedpw': 'Password saved', 'p.showpw': 'Show saved password', 'p.forgetpw': 'Delete saved password', 'p.pw.t': 'Saved password of {t}',
      'p.forgetpw.done': 'Saved password deleted', 'close': 'Close', 'pw.show': 'Show password', 'pw.hide': 'Hide password',
      'p.rename': 'Rename', 'p.wake': 'Wake up', 'p.mac': 'Wake-on-LAN address', 'p.forget': 'Forget', 'p.woke': 'Wake-up packet sent',
      'p.rename.t': 'Name for {t}', 'p.name': 'Name', 'p.mac.t': 'Wake-on-LAN for {t}', 'p.mac.l': 'MAC address (empty removes it)',
      'p.forget.q': 'Forget {t}? Its pairing is deleted.', 'p.more': 'More for {t}',
      'in.allow': 'Allow incoming connections', 'in.id': 'ID', 'in.pw': 'Temporary password', 'in.new': 'New', 'in.pwfixed': 'My own password', 'in.setpw': 'Password settings', 'pwm.title': 'Password for incoming connections', 'pwm.temp': 'A new random password', 'pwm.fixed': 'My own password', 'pwm.saved': 'Password settings saved',
      'in.off': 'Off: nobody can connect', 'in.starting': 'Connecting to the server…', 'in.ready': 'Ready: every connection asks you',
      'in.offline': 'Offline: trying again…', 'in.noserver': 'No server: reachable by address on this network',
      'in.unreach': "Can't reach {s}. Check the address in Settings › Connection › Rendezvous server.", 'in.official': 'the official server', 'in.fix': 'Rendezvous server settings',
      'in.elsewhere': 'Served by the RemoHop service (ID {id})', 'in.elsewhere.off': 'Served by the RemoHop service (ID {id}), not connected to its server',
      'in.front': 'Ready: a connection with this password asks you. The RemoHop service keeps this ID online.', 'in.front.off': 'The RemoHop service, which keeps this ID online, is not connected to its server',
      'in.svcnote': 'The unattended-access service is from an earlier version, so no temporary password is shown here. Update the service to have one again.', 'in.error': 'Could not start',
      'in.addr': 'Address: {a}', 'in.sessions': 'Connected now', 'in.discall': 'Disconnect everyone',
      'ff.missing': 'Screen sharing needs ffmpeg, which is not installed on this computer. Whoever connects can still use files and commands.',
      'ff.install': 'Install screen sharing component (ffmpeg, about {mb} MB)', 'ff.from': 'ffmpeg {v} from {s}. RemoHop checks the download against a fingerprint built into it before using it.',
      'ff.downloading': 'Downloading… {p}%', 'ff.verifying': 'Checking the download…', 'ff.installing': 'Installing…',
      'ff.failed': 'The install did not work: {m}', 'ff.off': 'Downloading it is switched off on this computer ({b}).',
      'ff.linux': "Install it with your system's package manager, for example: sudo apt install ffmpeg",
      'help.incoming': 'While this is on, someone with this ID and password can ask to connect. You decide each time what they may do.',
      's.view': 'View', 's.control': 'Control', 's.files': 'Files', 's.disc': 'Disconnect', 's.remembered': 'Remembered',
      'chat.title': 'Chat', 'chat.who': 'Conversation', 'chat.label': 'Message to the viewer', 'chat.send': 'Send',
      'chat.ph': 'Reply (Enter sends, Shift+Enter: new line)', 'chat.me': 'You', 'chat.ended': 'ended',
      'chat.closed': 'This viewer has no chat open right now.', 'chat.gone': 'This session has ended.',
      'chat.help': 'Messages from the people connected to this computer. They are kept only while the app runs, never saved.',
      'err.chat_closed': 'This viewer has no chat open right now.', 'err.chat_too_long': 'A message can be at most {n} characters.',
      'err.chat_empty': 'The message is empty.', 'err.chat_bad_utf8': 'The message is not valid text.',
      'un.title': 'Unattended access', 'un.creds': 'Unattended ID and password', 'un.credsoff': 'Unattended access is off. Turn it on from Home.', 'un.runok': 'Running', 'un.idl': 'Unattended ID', 'un.pwl': 'Unattended password', 'un.getid': 'Show ID', 'un.nopw': 'The service has no password set.', 'un.off': 'Off', 'un.on': 'On', 'un.running': 'Running · ID {id}', 'un.stopped': 'Installed, not running',
      'un.setup': 'Set up', 'un.disable': 'Turn off', 'un.busy': 'Working…', 'un.wait': 'Turning on… Windows asks for administrator permission first; then it takes a few seconds.', 'un.enable': 'Turn on',
      'un.lead': 'Choose a strong password. Anyone with this ID and password can connect without asking.',
      'un.pw': 'Password', 'un.pw2': 'Repeat', 'un.gen': 'Suggest a strong password', 'un.admin': 'Windows will ask for an administrator.',
      'un.mismatch': 'The passwords differ.', 'un.na': 'Not available on this system', 'un.other': 'The RemoHop background service on this computer uses other settings ({d}). This app leaves it alone.', 'un.offsub': 'Turn it on to reach this computer when nobody is at it.',
      'un.sessions': 'Connections', 'un.change': 'Change password', 'un.none': 'Nobody is connected through unattended access.',
      'un.pwdone': 'Password changed', 'un.newpw': 'New password',
      'un.cad': 'Allow Ctrl+Alt+Del', 'un.cad.help': 'Windows does not let the service send Ctrl+Alt+Del yet (a system policy). This allows it; Windows will ask for an administrator.', 'un.cad.ok': 'Ctrl+Alt+Del can be sent now',
      'help.un': 'Reach this computer when nobody is at it, from start-up, with a strong password you choose. It runs as a background service.',
      'tr.title': 'Remembered devices', 'tr.rename': 'Rename this device', 'about.h': 'About', 'about.privacy': 'Privacy policy', 'about.terms': 'Terms of use', 'about.licensing': 'Licenses', 'about.support': 'Help and support', 'about.telegram': 'Telegram: @remohop', 'tr.forget': 'Forget', 'tr.control': 'control', 'tr.files': 'files', 'tr.view': 'view only',
      'help.tr': 'These devices connect without asking, with the access you chose, while incoming connections are on. Tick "Remember this device" when you allow one to add it here.',
      'req.title': '{d} wants to connect', 'req.title.access': '{d} asks for more', 'req.new': 'New device', 'req.known': 'Connected before',
      'req.scam': 'Did someone call you saying they are from support, your bank or the police, and ask you to install this? Deny. That is a scam.',
      'req.may': 'They may see your screen, and also:', 'req.control': 'Control the mouse and keyboard', 'req.files': 'Transfer files and use the clipboard',
      'req.remember': 'Remember this device', 'req.left': 'Refused in {n} s', 'req.device': 'Device', 'req.key': 'Key', 'req.from': 'From',
      'req.asks': 'Asks to:', 'req.input': 'control the mouse and keyboard', 'req.file': 'transfer files', 'req.clip': 'use the clipboard',
      'req.unknown': 'Unnamed device', 'req.unnamed': 'Unnamed device {k}', 'req.title.action': '{d} asks to act under grant {g}', 'req.action': 'Wants to:',
      'set.lang': 'Language', 'set.theme': 'Theme', 'set.light': 'Light', 'set.dark': 'Dark', 'set.start': 'Start automatically',
      'about': '{v} · {e}', 'about.app': 'About RemoHop', 'set.g.conn': 'Connection', 'set.g.general': 'General', 'set.g.support': 'Support', 'upd.version': 'Version', 'browser': 'browser window',
      'upd.title': 'RemoHop {v} is available', 'upd.how.download': 'You have {c}. Download the new version and replace this copy.',
      'upd.how.cmd': 'You have {c}. Upgrade with:', 'upd.how.package': "You have {c}. Upgrade it with your system's package manager.",
      'upd.how.nix': 'You have {c}. Upgrade it through Nix.', 'upd.get': 'Download', 'upd.install': 'Upgrade now', 'upd.how.install': 'You have {c}. Upgrade in place: RemoHop restarts by itself.',
      'upd.st.verifying': 'Checking the release signature…', 'upd.st.downloading': 'Downloading… {p}', 'upd.st.installing': 'Installing…', 'upd.st.restarting': 'Restarting…',
      'upd.failed': 'The upgrade did not work: {m}', 'err.busy_sessions': 'Someone is connected to this computer. Disconnect them first, then upgrade.', 'upd.notes': "What's new", 'upd.skip': 'Skip this version',
      'upd.h': 'Updates', 'diag.h': 'Diagnostic logs', 'diag.label': 'Save a diagnostic report', 'diag.export': 'Export', 'diag.saved': 'Saved: {p}',
      'diag.title': 'Export a diagnostic report', 'diag.svc': 'Include the unattended-access service\'s log',
      'diag.help': 'A text file with the app\'s version, the system, its state and its recent log (and, if you choose, the unattended-access service\'s), to send to support when something does not work. Passwords, tokens and keys are removed; IDs, names and addresses stay. It is saved in your Downloads folder and goes nowhere unless you send it.', 'upd.auto': 'Check for updates automatically (once a day)', 'upd.now': 'Check now', 'upd.checking': 'Checking…',
      'upd.latest': 'Up to date ({v}) · checked {t}', 'upd.avail': '{v} is available · checked {t}', 'upd.never': 'Not checked yet',
      'upd.fail': 'Could not check (no connection to remohop.com?)', 'upd.managed': 'Switched off by the administrator ({e})',
      'upd.dev': 'Development build ({v}): not compared with releases',
      'upd.privacy': 'Only the latest version number is read from remohop.com; nothing about this computer is sent. A new version is installed only when you click Upgrade now, or when you turn on Install updates automatically.',
      'upd.ai': 'Install updates automatically', 'upd.always': 'Always install automatically', 'upd.restart': 'Restart now',
      'upd.ai.help': 'When a check finds a newer version, RemoHop downloads it and checks its signature at once. It installs it and restarts when nobody is connected to this computer and no computer is open here, or else when you quit RemoHop.',
      'upd.ai.managed': 'Updates on this computer are managed by its administrator ({e}).',
      'upd.ai.cmd': 'This copy was installed with a package manager. Update it there: {c}',
      'upd.ai.package': "This copy was installed with the system's package manager. Update it there.",
      'upd.ai.nix': 'This copy was installed through Nix. Update it there.', 'upd.ai.store': 'This copy came from the Microsoft Store, which updates it.',
      'upd.how.store': 'You have {c}. The Microsoft Store updates it.',
      'upd.ai.readonly': 'RemoHop cannot replace itself in the folder it runs from, because you cannot write there. Move it to a folder of your own, such as Downloads, or get new versions with Download.',
      'upd.ai.unsupported': 'This copy cannot replace itself. Get new versions with Download on remohop.com.',
      'upd.ai.keys': 'This build cannot check the signature of a new version, so it does not install one by itself. Get new versions with Download on remohop.com.',
      'upd.how.ready': 'Downloaded and verified. It is installed when RemoHop is not in use, or when you quit it.',
      'upd.ready': '{v} is downloaded · it is installed when RemoHop is not in use',
      'upd.autofail': 'The automatic update to {v} did not work ({m}); it is tried again at the next check',
      'upd.done': 'Updated to {v}', 'upd.svc': 'The unattended-access service still runs {v}.', 'upd.svc.old': 'The unattended-access service runs an older version, which this app cannot manage. Update it.',
      'err.service_outdated': 'The unattended-access service is running, but it is an older version that this app cannot talk to. Update the service (it asks for an administrator).', 'upd.svc.do': 'Update the unattended-access service too', 'un.upd': 'Update the service',
      'un.srv': 'Still uses the previous rendezvous server ({s}). Update the service to move it to the new one.', 'un.srv.ok': 'The unattended-access service uses the new server now',
      'srv.svc': 'Unattended access still uses the previous server ({s}) until the service is updated.',
      'un.srvkey': 'Still checks the previous key of the rendezvous server. Update the service to use the new one.', 'srv.svckey': 'Unattended access still checks the previous server key until the service is updated.',
      'upd.svc.ok': 'The unattended-access service runs this version now', 'err.auto_blocked': 'This copy cannot install updates by itself.',
      'h.closeq': 'Disconnect from {t}?', 'h.popout': 'Open in a window', 'h.moved': '{t}: place {n} of {m}', 'h.close': 'Disconnect and close',
      'err.no_server': 'Enter the server address.', 'err.bad_server': 'That is not a server address (like signal.example.com:21116).',
      'totp.row': 'Two-step check for password logins', 'totp.st.broken': 'On, but its secret cannot be read: password logins are refused. Turn it off, then on again.',
      'totp.help': 'Logins with this computer\'s password also need the 6-digit code of an authenticator app on your phone. Paired devices are not asked. If you lose the phone, turn this off here.',
      'totp.title': 'Turn on the two-step check',
      'totp.scan': 'Scan this code with an authenticator app (Google Authenticator, Microsoft Authenticator, 1Password…), then type the 6-digit code it shows. Keep the code to yourself: it is not shown again.',
      'totp.qr': 'QR code for the authenticator app', 'totp.bykey': 'Cannot scan? Enter this key in the app', 'totp.code': 'Code from the app',
      'totp.on': 'Turn on', 'totp.bad': 'A code is 6 digits.', 'totp.ond': 'Two-step check on', 'totp.offd': 'Two-step check off',
      'err.totp_bad_code': 'That code is not right. Check that the phone\'s clock is right, and type the code the app shows now.',
      'err.totp_no_setup': 'The setup has expired. Start again.',
      'err.totp_already_on': 'The two-step check is already on. To set up a new phone, turn it off first.',
      'totp.offq': 'Turn off the two-step check?', 'totp.off': 'Turn off',
      'totp.offwhy': 'Logins with this computer\'s password will need only the password again. The key in your authenticator app stops working; turning the check on again means scanning a new code.',
      'err.weak_password': 'Use at least 12 characters with three of: lower case, upper case, digits, symbols.', 'err.weak_own_password': 'Use at least 8 characters, with at least two of: letters, digits, other characters.', 'in.show': 'Show', 'in.hide': 'Hide',
      'err.elevation_cancelled': 'The administrator prompt was cancelled.', 'err.elevation': 'The administrator step did not complete. Try again.', 'err.bad_target': 'That is not an ID or an address.',
      'err.wake_name': 'Give this computer a short name first.', 'err.bad_mac': 'That is not a MAC address.',
      'err.gone': 'That is no longer there.', 'err.failed': 'Something went wrong: {m}', 'err.offline': 'The app is not answering.'
    },
    zh: {
      'tab.connect': '连接', 'tab.computer': '这台电脑', 'tab.settings': '设置',
      'tab.home': '首页', 'tab.sessions': '会话', 'nav.main': '主菜单', 'nav.open': '已打开的电脑',
      'nav.collapse': '收起侧栏', 'nav.expand': '展开侧栏',
      'me.title': '这台电脑', 'me.off': '不可连接', 'me.on': '可连接', 'wiz.eyebrow': '首次启动',
      'in.offnote': '打开后会显示这台电脑的 ID 和密码，把它们告诉帮你的人。',
      'qc.title': '快速连接', 'qc.recent': '最近在线', 'qc.all': '全部已保存的电脑', 'qc.none.t': '还没有电脑', 'qc.none': '输入对方电脑上 RemoHop 显示的 ID，点“连接”。连接过的电脑会列在这里。',
      'kpi.live': '当前连接', 'kpi.live.s0': '没有人连接', 'kpi.live.s': '控制 {c} · 文件 {f}',
      'kpi.queue': '待你处理', 'kpi.queue.s0': '没有人在等待', 'kpi.queue.s': '{n} 秒内不回应将自动拒绝',
      'kpi.saved': '已保存的电脑', 'kpi.saved.s': '{n} 台在线', 'kpi.saved.s0': '还没有保存',
      'link.sessions': '会话', 'link.queue': '审批队列', 'link.connect': '通讯录',
      'act.title': '活动', 'act.ago': '60 分钟前', 'act.now': '现在',
      'act.since': '自 {t} 起记录', 'act.none': '最近一小时没有人连接。', 'act.tip': '{t}：{n} 个连接', 'act.nodata': '{t}：未记录',
      'act.peak': '峰值 {n}',
      'c.eyebrow': '通讯录', 'c.lead': '输入 ID、你给电脑起的名字，或 主机:端口。',
      'f.all': '全部', 'c.search': '搜索已保存的电脑', 'c.search.ph': '搜索', 'c.refresh': '刷新在线状态', 'c.nomatch': '没有匹配的电脑。',
      'col.name': '电脑', 'col.platform': '系统', 'col.seen': '最近在线', 'col.id': 'ID', 'col.key': '密钥指纹',
      'lan.title': '本网络中的电脑', 'lan.looking': '正在查找本网络中的电脑…', 'lan.none': '本网络中没有电脑应答。',
      'lan.saved': '已保存为 {t}', 'lan.conflict': '密钥已变', 'lan.err': '无法查找本网络：{m}',
      'lan.conflict.tip': '它的密钥与为 {t} 保存的不同：可能是另一台电脑在冒充它。',
      'help.lan': '本网络中运行 RemoHop 并允许连接的电脑，无需服务器即可找到。“连接”使用它的地址；连接时照常核对它的密钥。',
      'help.lannone': '一台电脑要在这里应答，需要它正在运行 RemoHop、允许连接，并且防火墙放行 RemoHop。在 Windows 上，就是那台电脑第一次允许连接时，Windows 询问的那一次选“允许”；在 Windows 视为公用的网络中，它可能完全不应答。用 ID 连接仍然可以。',
      'sess.eyebrow': '会话与审批',
      'q.title': '待你处理', 'q.none': '没有待处理的请求', 'q.open': '请在对话框中回答', 'q.next': '排队中',
      'sess.none': '没有人连接这台电脑。',
      'out.title': '在这里打开的电脑', 'out.none': '没有打开的电脑。',
      'out.show': '显示', 'out.connected': '已连接', 'out.wait': '正在连接…', 'out.closed': '未连接',
      'tr.none': '没有已记住的设备。',
      'req.eyebrow': '连接请求', 'set.eyebrow': '偏好设置',
      'wiz.title': '欢迎使用 RemoHop', 'wiz.lead': '连接你的电脑，或者让别人帮你。',
      'wiz.server': '汇合服务器', 'wiz.incoming': '现在就允许别人连接这台电脑（每次连接都先问我）', 'next': '下一步', 'back': '上一步', 'done': '完成', 'save': '保存', 'cancel': '取消',
      'auto': '自动', 'copy': '复制', 'copied': '已复制', 'allow': '允许', 'deny': '拒绝', 'saved': '已保存',
      'srv.official': '官方服务器', 'srv.custom': '我自己的服务器', 'srv.none': '不用服务器',
      'help.server': '它按 ID 为电脑牵线。官方服务器由 RemoHop 运营，无需设置。不用服务器时，只能在同一网络中按地址连接。连接是端到端加密的，服务器看不到内容。',
      'tab.guide': '使用说明', 'guide.eyebrow': '帮助', 'guide.open': '使用说明', 'guide.toc': '目录', 'guide.search': '搜索使用说明',
      'guide.more': '在使用说明中查看', 'guide.nomatch': '使用说明中没有匹配的内容。', 'pg.prev': '上一页', 'pg.next': '下一页', 'set.g.help': '帮助与关于', 'guide.err': '无法载入使用说明：{m}',
      'more': '了解更多', 'ff.about': '关于这个下载',
      'help.act': '最近一小时内连接到这台电脑的设备数，每格两分钟。虚线方格是这个窗口没有看到的时间。',
      'help.q': '有人请求连接时，问题会出现在所有窗口最前面，并在这里排队。{n} 秒内没人回答的请求会被自动拒绝；按 Esc 拒绝。',
      'help.live': '“控制”和“文件”立即改变每台设备的权限。“全部断开”结束所有连接；关闭“允许别人连接”也一样。',
      'help.pw': '随机密码在每次启动 RemoHop 时生成，“换一个”可以立即更换。你自己的密码一直不变，直到你修改：至少 8 位，包含字母和数字。无论哪种，每次有人连接都会先问你。',
      'c.target': '电脑 ID 或地址', 'c.connect': '连接', 'c.saved': '已保存的电脑', 'c.none': '还没有保存的电脑。',
      'help.saved': '连接过或配对过的电脑，以及账号下的设备。已配对的电脑不用再输密码。',
      'p.online': '在线', 'p.offline': '离线', 'p.unknown': '未知', 'p.paired': '已配对', 'p.account': '账号', 'p.others': '其他电脑',
      'p.savedpw': '已保存密码', 'p.showpw': '查看保存的密码', 'p.forgetpw': '删除保存的密码', 'p.pw.t': '{t} 的保存密码',
      'p.forgetpw.done': '已删除保存的密码', 'close': '关闭', 'pw.show': '显示密码', 'pw.hide': '隐藏密码',
      'p.rename': '重命名', 'p.wake': '唤醒', 'p.mac': '网络唤醒地址', 'p.forget': '移除', 'p.woke': '已发送唤醒包',
      'p.rename.t': '为 {t} 命名', 'p.name': '名称', 'p.mac.t': '{t} 的网络唤醒', 'p.mac.l': 'MAC 地址（留空则删除）',
      'p.forget.q': '移除 {t}？它的配对会被删除。', 'p.more': '{t} 的更多操作',
      'in.allow': '允许别人连接', 'in.id': 'ID', 'in.pw': '临时密码', 'in.new': '换一个', 'in.pwfixed': '固定密码', 'in.setpw': '密码设置', 'pwm.title': '连接密码', 'pwm.temp': '随机密码', 'pwm.fixed': '我自己的固定密码', 'pwm.saved': '密码设置已保存',
      'in.off': '已关闭：谁都连不上', 'in.starting': '正在连接服务器…', 'in.ready': '已就绪：每次连接都会先问你',
      'in.offline': '离线：正在重试…', 'in.noserver': '没有服务器：同一网络内可按地址连接',
      'in.unreach': '无法连接 {s}。请在 设置 › 连接 › 汇合服务器 中检查地址。', 'in.official': '官方服务器', 'in.fix': '汇合服务器设置',
      'in.elsewhere': '由 RemoHop 服务提供（ID {id}）', 'in.elsewhere.off': '由 RemoHop 服务提供（ID {id}），服务未连上汇合服务器',
      'in.front': '已就绪：用这个密码连接都会先问你。这个 ID 由 RemoHop 服务保持在线。', 'in.front.off': '保持这个 ID 在线的 RemoHop 服务未连上汇合服务器',
      'in.svcnote': '无人值守访问服务还是旧版本，所以这里不显示临时密码。更新服务后即可恢复。', 'in.error': '无法启动',
      'in.addr': '地址：{a}', 'in.sessions': '当前连接', 'in.discall': '全部断开',
      'ff.missing': '屏幕共享需要 ffmpeg，但这台电脑上没有安装。连接进来的人仍然可以使用文件和命令。',
      'ff.install': '安装屏幕共享组件（ffmpeg，约 {mb} MB）', 'ff.from': 'ffmpeg {v}，来自 {s}。RemoHop 使用前会用内置的指纹校验下载的文件。',
      'ff.downloading': '正在下载… {p}%', 'ff.verifying': '正在校验下载的文件…', 'ff.installing': '正在安装…',
      'ff.failed': '安装没有成功：{m}', 'ff.off': '这台电脑禁止了下载（{b}）。',
      'ff.linux': '请用系统的包管理器安装，例如：sudo apt install ffmpeg',
      'help.incoming': '打开后，知道这个 ID 和密码的人可以请求连接。每次由你决定对方能做什么。',
      's.view': '查看', 's.control': '控制', 's.files': '文件', 's.disc': '断开', 's.remembered': '已记住',
      'chat.title': '聊天', 'chat.who': '对话', 'chat.label': '发给观看者的消息', 'chat.send': '发送',
      'chat.ph': '回复（Enter 发送，Shift+Enter 换行）', 'chat.me': '你', 'chat.ended': '已结束',
      'chat.closed': '这位观看者现在没有打开聊天。', 'chat.gone': '这个会话已结束。',
      'chat.help': '连接到这台电脑的人发来的消息。只在应用运行期间保留，从不保存。',
      'err.chat_closed': '这位观看者现在没有打开聊天。', 'err.chat_too_long': '一条消息最多 {n} 个字符。',
      'err.chat_empty': '消息是空的。', 'err.chat_bad_utf8': '消息不是有效的文本。',
      'un.title': '无人值守访问', 'un.creds': '无人值守 ID 与密码', 'un.credsoff': '无人值守访问未开启，请先在“首页”打开开关。', 'un.runok': '运行中', 'un.idl': '无人值守 ID', 'un.pwl': '无人值守密码', 'un.getid': '查看 ID', 'un.nopw': '服务还没有设置密码。', 'un.off': '未开启', 'un.on': '已开启', 'un.running': '运行中 · ID {id}', 'un.stopped': '已安装，未运行',
      'un.setup': '设置', 'un.disable': '关闭', 'un.busy': '处理中…', 'un.wait': '正在开启… Windows 会先请求管理员权限，确认后几秒内完成。', 'un.enable': '开启',
      'un.lead': '请设一个强密码。知道这个 ID 和密码的人无需你同意即可连接。',
      'un.pw': '密码', 'un.pw2': '再输一次', 'un.gen': '生成强密码', 'un.admin': 'Windows 会要求管理员授权。',
      'un.mismatch': '两次输入的密码不一致。', 'un.na': '此系统不支持', 'un.other': '这台电脑上的 RemoHop 后台服务使用另一套设置（{d}），本应用不会改动它。', 'un.offsub': '打开后，没有人在这台电脑前时也能连接它。',
      'un.sessions': '连接列表', 'un.change': '修改密码', 'un.none': '没有人通过无人值守访问连接。',
      'un.pwdone': '密码已修改', 'un.newpw': '新密码',
      'un.cad': '允许 Ctrl+Alt+Del', 'un.cad.help': 'Windows 还不允许服务发送 Ctrl+Alt+Del（系统策略）。点此允许，Windows 会要求管理员授权。', 'un.cad.ok': '现在可以发送 Ctrl+Alt+Del 了',
      'help.un': '没人在电脑前也能连上，开机即可用，使用你设定的强密码。它作为后台服务运行。',
      'tr.title': '已记住的设备', 'tr.rename': '重命名这台设备', 'about.h': '关于', 'about.privacy': '隐私政策', 'about.terms': '使用条款', 'about.licensing': '许可证', 'about.support': '帮助与支持', 'about.telegram': 'Telegram：@remohop', 'tr.forget': '移除', 'tr.control': '控制', 'tr.files': '文件', 'tr.view': '仅查看',
      'help.tr': '允许连接打开时，这些设备无需询问即可连接，权限为你当时的选择。允许连接时勾选“记住这台设备”，就会添加到这里。',
      'req.title': '{d} 请求连接', 'req.title.access': '{d} 请求更多权限', 'req.new': '新设备', 'req.known': '以前连接过',
      'req.scam': '是不是有人打电话自称客服、银行或警察，让你安装这个软件？请拒绝，这是诈骗。',
      'req.may': '对方可以看到你的屏幕，另外还可以：', 'req.control': '控制鼠标和键盘', 'req.files': '传输文件、使用剪贴板',
      'req.remember': '记住这台设备', 'req.left': '{n} 秒后自动拒绝', 'req.device': '设备', 'req.key': '密钥', 'req.from': '来自',
      'req.asks': '请求：', 'req.input': '控制鼠标和键盘', 'req.file': '传输文件', 'req.clip': '使用剪贴板',
      'req.unknown': '未命名设备', 'req.unnamed': '未命名设备 {k}', 'req.title.action': '{d} 请求在授权 {g} 下执行操作', 'req.action': '请求：',
      'set.lang': '语言', 'set.theme': '外观', 'set.light': '浅色', 'set.dark': '深色', 'set.start': '开机自动启动',
      'about': '{v} · {e}', 'about.app': '关于 RemoHop', 'set.g.conn': '连接', 'set.g.general': '通用', 'set.g.support': '支持', 'upd.version': '版本', 'browser': '浏览器窗口',
      'upd.title': 'RemoHop {v} 已发布', 'upd.how.download': '当前是 {c}。下载新版替换当前程序即可。',
      'upd.how.cmd': '当前是 {c}。用这条命令升级：', 'upd.how.package': '当前是 {c}。请用系统的包管理器升级。',
      'upd.how.nix': '当前是 {c}。请通过 Nix 升级。', 'upd.get': '下载', 'upd.install': '立即升级', 'upd.how.install': '当前是 {c}。可以直接升级，完成后 RemoHop 会自动重启。',
      'upd.st.verifying': '正在校验发布签名…', 'upd.st.downloading': '正在下载… {p}', 'upd.st.installing': '正在安装…', 'upd.st.restarting': '正在重启…',
      'upd.failed': '升级没有成功：{m}', 'err.busy_sessions': '有人正连接着这台电脑。请先断开，再升级。', 'upd.notes': '更新内容', 'upd.skip': '跳过这个版本',
      'upd.h': '更新', 'diag.h': '诊断日志', 'diag.label': '保存诊断报告', 'diag.export': '导出', 'diag.saved': '已保存：{p}',
      'diag.title': '导出诊断报告', 'diag.svc': '包含无人值守访问服务的日志',
      'diag.help': '一个文本文件，包含应用版本、系统、运行状态和最近的日志（也可以选择包含无人值守访问服务的日志），遇到问题时发给支持团队。密码、令牌和密钥会被去掉，ID、名称和地址会保留。文件保存在“下载”文件夹里，你不发送就不会离开这台电脑。', 'upd.auto': '自动检查更新（每天一次）', 'upd.now': '立即检查', 'upd.checking': '正在检查…',
      'upd.latest': '已是最新版本（{v}）· {t} 检查', 'upd.avail': '{v} 已发布 · {t} 检查', 'upd.never': '还没有检查过',
      'upd.fail': '检查失败（连不上 remohop.com？）', 'upd.managed': '已被管理员关闭（{e}）',
      'upd.dev': '开发版本（{v}），不与正式版比较',
      'upd.privacy': '只从 remohop.com 读取最新的版本号，不发送这台电脑的任何信息。只有你点了“立即升级”，或者打开了“自动安装更新”，才会安装新版本。',
      'upd.ai': '自动安装更新', 'upd.always': '以后自动安装', 'upd.restart': '立即重启',
      'upd.ai.help': '检查到新版本时，RemoHop 会立即下载并校验它的签名；等没有人连接这台电脑、这里也没有打开任何电脑时安装并自动重启，否则在你退出 RemoHop 时安装。',
      'upd.ai.managed': '这台电脑的更新由管理员统一管理（{e}）。',
      'upd.ai.cmd': '这个版本是用包管理器安装的，请用它升级：{c}',
      'upd.ai.package': '这个版本是用系统的包管理器安装的，请用它升级。',
      'upd.ai.nix': '这个版本是通过 Nix 安装的，请用 Nix 升级。', 'upd.ai.store': '这个版本来自 Microsoft Store，由它负责更新。',
      'upd.how.store': '当前是 {c}。Microsoft Store 会更新它。',
      'upd.ai.readonly': 'RemoHop 所在的文件夹你没有写权限，无法替换自己。请把它移到你自己的文件夹（比如“下载”），或者用“下载”获取新版本。',
      'upd.ai.unsupported': '这个版本无法替换自己。请在 remohop.com 下载新版本。',
      'upd.ai.keys': '这个版本无法校验新版本的签名，所以不会自动安装。请在 remohop.com 下载新版本。',
      'upd.how.ready': '已下载并校验。RemoHop 空闲时，或者你退出它时，会自动安装。',
      'upd.ready': '{v} 已下载 · RemoHop 空闲时自动安装',
      'upd.autofail': '自动更新到 {v} 没有成功（{m}），下次检查时会再试',
      'upd.done': '已更新到 {v}', 'upd.svc': '无人值守访问服务仍在运行 {v}。', 'upd.svc.old': '无人值守访问服务运行的是旧版本，这个应用无法管理它。请更新服务。',
      'err.service_outdated': '无人值守访问服务正在运行，但它是旧版本，这个应用无法与它通信。请更新服务（需要管理员权限）。', 'upd.svc.do': '同时更新无人值守访问服务', 'un.upd': '更新服务',
      'un.srv': '仍在使用之前的汇合服务器（{s}）。更新服务后改用新的服务器。', 'un.srv.ok': '无人值守访问服务已改用新的服务器',
      'srv.svc': '在更新服务之前，无人值守访问仍使用之前的服务器（{s}）。',
      'un.srvkey': '仍在校验汇合服务器之前的公钥。更新服务后改用新的公钥。', 'srv.svckey': '在更新服务之前，无人值守访问仍校验之前的服务器公钥。',
      'upd.svc.ok': '无人值守访问服务已是这个版本', 'err.auto_blocked': '这个版本无法自动安装更新。',
      'h.closeq': '断开与 {t} 的连接？', 'h.popout': '在新窗口中打开', 'h.moved': '{t}：第 {n} 个，共 {m} 个', 'h.close': '断开并关闭',
      'err.no_server': '请输入服务器地址。', 'err.bad_server': '这不是服务器地址（例如 signal.example.com:21116）。',
      'totp.row': '密码登录的两步验证', 'totp.st.broken': '已开启，但无法读取其密钥：密码登录都会被拒绝。请先关闭再重新开启。',
      'totp.help': '用这台电脑的密码登录时，还需要输入手机上身份验证器应用的 6 位验证码。已配对的设备不受影响。手机丢失时，在这里关闭即可。',
      'totp.title': '开启两步验证',
      'totp.scan': '用身份验证器应用（Google Authenticator、Microsoft Authenticator、1Password 等）扫描此二维码，然后输入它显示的 6 位验证码。请勿让他人看到此二维码：它不会再次显示。',
      'totp.qr': '身份验证器应用的二维码', 'totp.bykey': '无法扫描？在应用中输入此密钥', 'totp.code': '应用中的验证码',
      'totp.on': '开启', 'totp.bad': '验证码是 6 位数字。', 'totp.ond': '两步验证已开启', 'totp.offd': '两步验证已关闭',
      'err.totp_bad_code': '验证码不正确。请确认手机时间准确，并输入应用当前显示的验证码。',
      'err.totp_no_setup': '设置已过期，请重新开始。',
      'err.totp_already_on': '两步验证已经开启。要设置新手机，请先关闭它。',
      'totp.offq': '关闭两步验证？', 'totp.off': '关闭',
      'totp.offwhy': '用这台电脑的密码登录时将只需要密码。身份验证器应用中的密钥将失效；重新开启时需要扫描新的二维码。',
      'err.weak_password': '至少 12 个字符，并包含小写、大写、数字、符号中的三种。', 'err.weak_own_password': '至少 8 位，且包含字母、数字、其他字符中的两种。', 'in.show': '显示', 'in.hide': '隐藏',
      'err.elevation_cancelled': '管理员授权已取消。', 'err.elevation': '管理员步骤没有完成，请再试一次。', 'err.bad_target': '这不是 ID 或地址。',
      'err.wake_name': '请先给这台电脑起个短名称。', 'err.bad_mac': '这不是 MAC 地址。',
      'err.gone': '它已经不在了。', 'err.failed': '出错了：{m}', 'err.offline': '应用没有响应。'
    }
  };
  let lang = 'en';
  const sysLang = () => (navigator.language || 'en').toLowerCase().startsWith('zh') ? 'zh' : 'en';
  function t(k, v) {
    let s = (T[lang] && T[lang][k]) || T.en[k] || k;
    if (v) s = s.replace(/\{(\w+)\}/g, (m, n) => (v[n] !== undefined ? String(v[n]) : m));
    return s;
  }
  function applyLang(l) {
    lang = l || sysLang();
    document.documentElement.lang = lang === 'zh' ? 'zh-CN' : 'en';
    for (const el of document.querySelectorAll('[data-t]')) el.textContent = t(el.dataset.t);
    for (const el of document.querySelectorAll('[data-ta]')) { el.setAttribute('aria-label', t(el.dataset.ta)); el.title = t(el.dataset.ta); }
    for (const el of document.querySelectorAll('[data-tp]')) el.placeholder = t(el.dataset.tp);
    // Fixed places in the sidebar keep their name as a tooltip for the
    // icon rail.
    for (const el of document.querySelectorAll('.side .tab:not(.host)')) el.title = el.querySelector('.lbl').textContent;
    sideLabel();
    homeDate();
    if (S && S.setup) { renderPeers(); renderLAN(); renderOut(); renderActivity(); }
    if (renderSections.last) renderSections(renderSections.last);
    if (guide.lang && guide.lang !== lang) loadGuide();
  }

  // ---- API ----
  let csrf = '';
  async function api(path, body) {
    const r = await fetch(base + 'api/' + path, {method: 'POST', headers: {'Content-Type': 'application/json', 'X-RemoHop-CSRF': csrf},
      body: JSON.stringify(body || {})});
    const j = await r.json().catch(() => ({}));
    if (!r.ok) { const e = new Error((j.error && j.error.message) || r.statusText); e.code = j.error && j.error.code; throw e; }
    return j;
  }
  // svcOutdatedText says which older version the unattended-access service
  // runs; "?" is one that runs but does not answer this app.
  function svcOutdatedText(v) { return v === '?' ? t('upd.svc.old') : t('upd.svc', {v}); }
  function errText(e) {
    if (e && e.code && T.en['err.' + e.code]) return t('err.' + e.code);
    return t('err.failed', {m: (e && e.message) || '?'});
  }
  // copyText puts v on the clipboard, through a text box where the
  // clipboard API is refused, and says so (btn, if given, shows a tick).
  async function copyText(v, btn) {
    try { await navigator.clipboard.writeText(v); } catch (e) {
      const ta = document.createElement('textarea'); ta.value = v; document.body.append(ta); ta.select(); document.execCommand('copy'); ta.remove();
    }
    motion.done(btn);
    snack(t('copied'));
  }
  function snack(msg) {
    const s = $('snack'); s.textContent = msg; s.hidden = false;
    clearTimeout(snack.tm); snack.tm = setTimeout(() => { s.hidden = true; }, 2600);
  }

  // gone takes a dialog made for one use out of the page, once it has faded.
  function gone(d) { setTimeout(() => d.remove(), 200); }

  // ---- help (ⓘ) ----
  // An ⓘ opens its explanation in place; a "More in the guide" link in it
  // (and every [data-guide] element) opens that section of the guide.
  document.addEventListener('click', ev => {
    const g = ev.target.closest('[data-guide]');
    if (g) {
      ev.preventDefault();
      const d = g.closest('dialog'); if (d && d.id !== 'dlg-req') d.close();
      fit.closeHelp();
      openGuide(g.dataset.guide);
      return;
    }
    const b = ev.target.closest('[data-help]'); if (!b) return;
    ev.preventDefault();
    const h = $(b.dataset.help); h.hidden = !h.hidden; b.setAttribute('aria-expanded', String(!h.hidden));
    fit.help(h, b);
  });
  // F1 opens the guide.
  document.addEventListener('keydown', ev => {
    if (ev.key === 'F1' && S && S.setup && !document.querySelector('dialog[open]')) { ev.preventDefault(); openGuide(''); }
  });

  // ---- the guide ----
  // guide.en.md and guide.zh.md, one per language, rendered here from a
  // small Markdown subset (described at the top of guide.en.md) with
  // createElement and textContent only. Section ids are the same in both
  // languages, so an ⓘ opens the same place whatever the language.
  const guide = {lang: '', text: {}, loading: null, secs: [], cur: ''};
  const GUIDE_VIEWS = ['computer', 'connect', 'sessions', 'settings'];
  function guideInline(parent, s) {
    const re = /\*\*(.+?)\*\*|`([^`]+)`|\[([^\]]+)\]\(([^)\s]+)\)/g;
    let i = 0, m;
    while ((m = re.exec(s))) {
      if (m.index > i) parent.append(s.slice(i, m.index));
      if (m[1] !== undefined) { const b = document.createElement('strong'); guideInline(b, m[1]); parent.append(b); }
      else if (m[2] !== undefined) { const c = document.createElement('code'); c.textContent = m[2]; parent.append(c); }
      else {
        const a = document.createElement('button'); a.type = 'button'; a.className = 'link glink'; a.textContent = m[3];
        const to = m[4];
        if (to.startsWith('#')) a.dataset.guide = to.slice(1);
        else if (to.startsWith('app:') && GUIDE_VIEWS.includes(to.slice(4))) a.dataset.app = to.slice(4);
        else if (to.startsWith('web:')) a.dataset.web = to.slice(4);
        parent.append(a);
      }
      i = re.lastIndex;
    }
    if (i < s.length) parent.append(s.slice(i));
  }
  // guideRender turns the Markdown into the page: the title, a card per
  // "## " section and the contents beside them.
  function guideRender(md) {
    const body = $('guide-body'), toc = $('guide-toc-list');
    body.textContent = ''; toc.textContent = '';
    guide.secs = [];
    // box is where text goes: the part of the section under its title, or
    // under one of its "### " headings (the search shows or hides parts).
    let sec = null, box = null, para = [], list = null, note = null;
    const el = (tag, cls) => { const e = document.createElement(tag); if (cls) e.className = cls; return e; };
    const flush = () => {
      if (para.length && box) { const p = el('p'); guideInline(p, para.join(' ')); box.append(p); }
      para = []; list = null; note = null;
    };
    const head = (line, tag) => {
      const m = line.match(/^(.*?)\s*(?:\{#([a-z0-9-]+)\})?$/);
      const h = el(tag); h.textContent = m[1]; if (m[2]) h.id = 'g-' + m[2];
      h.tabIndex = -1;
      return [h, m[2] || '', m[1]];
    };
    const lines = md.replace(/<!--[\s\S]*?-->/g, '').split(/\r?\n/);
    for (const raw of lines) {
      const line = raw.trimEnd();
      let m;
      if (!line.trim()) { flush(); continue; }
      if (line.startsWith('# ')) { flush(); $('h-guide').textContent = line.slice(2).trim(); continue; }
      if (line.startsWith('## ')) {
        flush();
        const [h, id, title] = head(line.slice(3), 'h2');
        sec = el('section', 'card gsec'); sec.dataset.sec = id; sec.append(h); body.append(sec);
        box = el('div', 'gpart'); sec.append(box);
        const li = el('li'), b = el('button'); b.type = 'button'; b.dataset.guide = id; b.textContent = title; li.append(b); toc.append(li);
        guide.secs.push({id, el: sec, toc: li, title: title.toLowerCase(), parts: [box]});
        continue;
      }
      if (!sec) continue;
      if (line.startsWith('### ')) {
        flush();
        box = el('div', 'gpart'); box.append(head(line.slice(4), 'h3')[0]); sec.append(box);
        guide.secs[guide.secs.length - 1].parts.push(box);
        continue;
      }
      if ((m = line.match(/^(-|\d+\.) (.*)$/))) {
        const tag = m[1] === '-' ? 'ul' : 'ol';
        if (para.length || note) flush();
        if (!list || list.tagName.toLowerCase() !== tag) { list = el(tag); box.append(list); }
        const li = el('li'); guideInline(li, m[2]); list.append(li);
        continue;
      }
      if (line.startsWith('> ')) {
        if (!note) { flush(); note = el('p', 'gnote'); box.append(note); } else note.append(' ');
        guideInline(note, line.slice(2));
        continue;
      }
      list = null; note = null;
      para.push(line.trim());
    }
    flush();
    for (const x of guide.secs) x.texts = x.parts.map(p => p.textContent.toLowerCase());
    filterGuide();
  }
  async function loadGuide() {
    const l = lang;
    if (!guide.text[l]) {
      try {
        const r = await fetch(base + 'assets/guide.' + l + '.md', {cache: 'no-store'});
        if (!r.ok) throw new Error(r.statusText || String(r.status));
        guide.text[l] = await r.text();
      } catch (e) {
        $('guide-body').textContent = t('guide.err', {m: e.message || '?'});
        return;
      }
    }
    if (l !== lang) return; // the language changed meanwhile
    guideRender(guide.text[l]);
    guide.lang = l;
  }
  // openGuide shows the guide at a section, or a part of one (its id), or
  // at the top.
  async function openGuide(id) {
    if (!S || !S.setup) return;
    $('guide-q').value = '';
    show('guide');
    if (guide.lang !== lang) await loadGuide();
    filterGuide();
    const target = id && $('g-' + id);
    for (const x of document.querySelectorAll('#guide-body .hit')) x.classList.remove('hit');
    if (!target) { $('v-guide').scrollTop = 0; guideShow(guide.secs[0], 0); return; }
    const box = target.tagName === 'H2' ? target.parentElement : target;
    box.classList.add('hit');
    if (fit.on()) { // the section must show before its heading can take the focus
      const x = guide.secs.find(s => s.el.contains(target)); guideShow(x, guidePageOf(x, target));
      target.focus({preventScroll: true});
      return;
    }
    target.focus({preventScroll: true});
    target.scrollIntoView({block: 'start', behavior: reduceMotion() ? 'auto' : 'smooth'});
  }
  // The search box keeps the parts of the guide that contain every word
  // typed (all of a section whose title has them).
  function filterGuide() {
    const words = $('guide-q').value.toLowerCase().split(/\s+/).filter(Boolean);
    const has = s => words.every(w => s.includes(w));
    let shown = 0;
    for (const x of guide.secs) {
      const all = has(x.title);
      let any = false;
      x.parts.forEach((p, i) => { const ok = all || has(x.texts[i]); p.hidden = !ok; any = any || ok; });
      x.el.hidden = x.toc.hidden = !any;
      if (any) shown++;
    }
    $('guide-nomatch').hidden = shown > 0 || !guide.secs.length;
    $('guide-main').hidden = !shown;
    const cur = guide.secs.find(x => x.id === guide.cur && !x.el.hidden) || guide.secs.find(x => !x.el.hidden);
    if (cur) guideShow(cur, words.length ? 0 : guide.page || 0);
  }
  // In one screen the guide shows one section, in pages: its text flows
  // into columns as wide as the section, beside each other, and a page is
  // one of them. After a section's last page comes the next section.
  const guideBar = fit.bar(d => {
    const list = guide.secs.filter(x => !x.el.hidden), i = list.findIndex(x => x.id === guide.cur);
    const n = guide.page + d;
    if (n < 0) { if (i > 0) guideShow(list[i - 1], Infinity); } else if (n >= guide.pages) { if (i + 1 < list.length) guideShow(list[i + 1], 0); } else guideShow(list[i], n);
  });
  $('guide-main').append(guideBar.el);
  const guideStep = x => x.el.clientWidth + (parseFloat(getComputedStyle(x.el).columnGap) || 0);
  const guidePageOf = (x, el) => {
    guideShow(x, 0);
    return Math.max(0, Math.round((el.getBoundingClientRect().left - x.el.getBoundingClientRect().left) / guideStep(x)));
  };
  function guideShow(x, page) {
    if (!x) return;
    guide.cur = x.id;
    for (const s of guide.secs) { s.el.classList.toggle('on', s === x); if (s === x) s.toc.setAttribute('aria-current', 'true'); else s.toc.removeAttribute('aria-current'); }
    guideBar.el.hidden = !fit.on();
    if (!fit.on() || !x.el.offsetParent) { guide.page = 0; x.el.scrollLeft = 0; return; }
    x.el.scrollLeft = 0;
    const step = guideStep(x);
    guide.pages = Math.max(1, Math.round((x.el.scrollWidth + step - x.el.clientWidth) / step));
    guide.page = Math.min(Math.max(0, page), guide.pages - 1);
    x.el.scrollLeft = guide.page * step;
    const list = guide.secs.filter(s => !s.el.hidden);
    guideBar.set(guide.page, guide.pages, guide.page === 0 && list[0] === x, guide.page === guide.pages - 1 && list[list.length - 1] === x);
  }
  new ResizeObserver(() => guideShow(guide.secs.find(x => x.id === guide.cur), guide.page || 0)).observe($('guide-main'));
  $('guide-q').addEventListener('input', filterGuide);
  $('guide-q').addEventListener('keydown', ev => {
    if (ev.key === 'Escape' && $('guide-q').value) { ev.preventDefault(); $('guide-q').value = ''; filterGuide(); }
    if (ev.key === 'Enter') { const x = guide.secs.find(s => !s.el.hidden); if (x) { ev.preventDefault(); x.el.querySelector('h2').focus({preventScroll: true}); if (fit.on()) guideShow(x, 0); else x.el.scrollIntoView({block: 'start'}); } }
  });
  // Links inside the guide to a page of the app or of remohop.com.
  $('guide-body').addEventListener('click', ev => {
    const a = ev.target.closest('[data-app], [data-web]'); if (!a) return;
    if (a.dataset.app) show(a.dataset.app);
    else api('open-page', {target: a.dataset.web, lang}).catch(e => snack(errText(e)));
  });

  // ---- views and the sidebar ----
  // "computer" is Home: this computer's ID and password, its sessions in
  // short, quick connect and the activity of the last hour.
  let view = 'computer';
  const hosts = new Map(); // target -> {tab, viewEl, iframe, origin, title}
  function show(v) {
    view = v; fit.closeHelp();
    for (const el of document.querySelectorAll('#main > .view')) el.hidden = el.id !== 'v-' + v;
    for (const h of hosts.values()) h.viewEl.hidden = v !== 'host:' + h.target;
    for (const b of document.querySelectorAll('.side .tab')) {
      if (b.dataset.view === v) b.setAttribute('aria-current', 'page'); else b.removeAttribute('aria-current');
    }
    document.body.classList.toggle('on-host', v.startsWith('host:'));
    if (S && S.update) renderUpdate(S.update);
    if (v === 'connect' || v === 'computer') loadPeers(false);
    if (v === 'connect') loadLAN();
    if (v === 'settings') loadSections();
    if (v === 'guide' && guide.lang !== lang) loadGuide();
    if (v === 'sessions' && S) chatSeen(chatThread(S.chat));
    const h = v.startsWith('host:') && hosts.get(v.slice(5));
    if (h) h.tab.scrollIntoView({block: 'nearest', inline: 'nearest'});
    else { const el = $('v-' + v); if (el) el.scrollTop = 0; }
  }
  for (const b of document.querySelectorAll('[data-view]')) b.addEventListener('click', () => show(b.dataset.view));

  // The sidebar folds into an icon rail: by choice (remembered on this
  // computer), and always in narrow windows (style.css).
  let railed = false;
  try { railed = localStorage.getItem('remohop.rail') === '1'; } catch (e) { /* no storage */ }
  function sideLabel() {
    const b = $('side-toggle'); if (!b) return;
    document.body.classList.toggle('rail', railed);
    b.setAttribute('aria-pressed', String(railed));
    const k = railed ? 'nav.expand' : 'nav.collapse';
    b.setAttribute('aria-label', t(k)); b.title = t(k);
  }
  $('side-toggle').addEventListener('click', () => {
    motion.widen($('bar'), document.querySelector('.col'), () => { railed = !railed; sideLabel(); });
    try { localStorage.setItem('remohop.rail', railed ? '1' : '0'); } catch (e) { /* no storage */ }
  });
  // Home's date line.
  function homeDate() {
    const d = new Date();
    $('home-date').textContent = d.toLocaleDateString(lang === 'zh' ? 'zh-CN' : 'en', {weekday: 'long', month: 'long', day: 'numeric'}) +
      ' · ' + d.toLocaleTimeString(lang === 'zh' ? 'zh-CN' : 'en', {hour: '2-digit', minute: '2-digit'});
  }
  setInterval(() => { homeDate(); if (S && S.setup) { sampleActivity(); renderActivity(); renderPeerTimes(); if (view === 'settings') loadSections(); } }, 30000);
  // Settings show one group at a time, chosen in the index beside it.
  let setCur = 'sp-gen';
  function setTab(id) {
    if (!$(id)) id = 'sp-gen';
    // Drawing the added sections again shows the same tab: what is being
    // read there stays open.
    if (id !== setCur) fit.closeHelp();
    setCur = id;
    for (const p of document.querySelectorAll('.set-p')) p.classList.toggle('on', p.id === id);
    for (const b of document.querySelectorAll('#set-index [data-sec]')) if (b.dataset.sec === id) b.setAttribute('aria-current', 'true'); else b.removeAttribute('aria-current');
  }
  $('set-index').addEventListener('click', ev => { const b = ev.target.closest('[data-sec]'); if (b) setTab(b.dataset.sec); });
  const reduceMotion = () => window.matchMedia && window.matchMedia('(prefers-reduced-motion: reduce)').matches;

  // ---- sections other packages add to Settings (desktop.RegisterSection) ----
  // Each says what it shows (lines, then buttons) in each language; an
  // action with fields asks for them in a dialog first.
  const tx = x => x ? (lang === 'zh' && x.zh ? x.zh : x.en) : '';
  let sectionsBusy = false;
  const sectionMsg = {};
  async function loadSections() {
    if (sectionsBusy || !S || !S.setup) return;
    sectionsBusy = true;
    try { renderSections((await api('sections')).sections || []); }
    catch (e) { /* keep what is shown */ } finally { sectionsBusy = false; }
  }
  function renderSections(list) {
    renderSections.last = list; // drawn again in another language
    const box = $('ext-sections'); box.textContent = '';
    for (const b of document.querySelectorAll('#set-index [data-ext]')) b.remove();
    const before = document.querySelector('#set-index [data-sec="sp-help"]');
    for (const s of list) {
      const hid = 'sg-x-' + s.id;
      const nb = document.createElement('button'); nb.dataset.sec = hid; nb.dataset.ext = s.id; nb.textContent = tx(s.title);
      before.before(nb);
      const h = document.createElement('h3'); h.className = 'gh'; h.textContent = tx(s.title);
      const g = document.createElement('div'); g.className = 'group ext';
      for (const l of s.lines) {
        const it = document.createElement('div'); it.className = 'item';
        const lb = document.createElement('span'); lb.className = 'lbl' + (l.warn ? ' bad-t' : ''); lb.textContent = tx(l.label); it.append(lb);
        if (l.value) { const v = document.createElement('span'); v.className = 'val'; v.textContent = l.value; v.title = l.value; it.append(v); }
        if (l.copy) {
          const cp = document.createElement('button'); cp.type = 'button'; cp.className = 'btn sm tonal'; cp.textContent = t('copy');
          cp.addEventListener('click', () => copyText(l.copy));
          it.append(cp);
        }
        g.append(it);
      }
      if (s.actions.length) {
        const it = document.createElement('div'); it.className = 'item sec-acts';
        for (const a of s.actions) {
          const b = document.createElement('button'); b.className = 'btn sm ' + (a.danger ? 'danger' : 'tonal'); b.textContent = tx(a.label);
          b.addEventListener('click', () => runSection(s, a));
          it.append(b);
        }
        g.append(it);
      }
      if (sectionMsg[s.id]) { const m = document.createElement('p'); m.className = 'help in sec-msg'; m.textContent = tx(sectionMsg[s.id]); g.append(m); }
      const p = document.createElement('div'); p.className = 'set-p'; p.id = hid; p.append(h, g);
      box.append(p);
    }
    setTab(setCur);
  }
  async function runSection(s, a) {
    let values = {};
    if (a.fields && a.fields.length) {
      values = await sectionDialog(s, a);
      if (!values) return;
    } else if (a.confirm) {
      const ok = await sheet(tx(a.confirm), [{id: 'ok', label: tx(a.label), kind: a.danger ? 'danger' : 'primary'}]);
      if (ok !== 'ok') return;
    }
    try { await sectionRun(s, a, values); }
    catch (e) { snack(errText(e)); }
  }
  async function sectionRun(s, a, values) {
    const r = await api('section/run', {section: s.id, action: a.id, values});
    sectionMsg[s.id] = r && r.message ? r.message : null;
    await loadSections();
    loadPeers(true);
  }
  // sectionDialog asks for an action's fields; it runs the action itself,
  // so that a failure shows in the dialog, and resolves to null after.
  function sectionDialog(s, a) {
    const d = document.createElement('dialog');
    const f = document.createElement('form'); f.method = 'dialog'; f.className = 'dlg';
    const h = document.createElement('h2'); h.textContent = tx(a.label); f.append(h);
    const inputs = [];
    for (const fd of a.fields) {
      const lab = document.createElement('label');
      const inp = document.createElement('input'); inp.name = fd.name;
      if (fd.kind === 'check') {
        lab.className = 'opt'; inp.type = 'checkbox'; inp.checked = fd.default === 'true';
        const sp = document.createElement('span'); sp.className = 'grow';
        const st = document.createElement('span'); st.className = 't'; st.textContent = tx(fd.label); sp.append(st);
        lab.append(inp, sp);
      } else {
        lab.className = 'field mt8'; inp.value = fd.default || ''; inp.placeholder = fd.placeholder || '';
        inp.autocomplete = 'off'; inp.spellcheck = false; inp.setAttribute('autocapitalize', 'off');
        const sp = document.createElement('span'); sp.className = 'lbl-sm'; sp.textContent = tx(fd.label);
        lab.append(sp, inp);
      }
      inputs.push(inp); f.append(lab);
      if (fd.help) { const hb = document.createElement('div'); hb.className = 'help'; hb.textContent = tx(fd.help); f.append(hb); }
    }
    const err = document.createElement('p'); err.className = 'err'; f.append(err);
    const acts = document.createElement('div'); acts.className = 'acts';
    const c = document.createElement('button'); c.className = 'btn text'; c.value = 'cancel'; c.textContent = t('cancel');
    const ok = document.createElement('button'); ok.className = 'btn'; ok.value = 'ok'; ok.textContent = tx(a.label);
    acts.append(c, ok); f.append(acts);
    d.append(f); document.body.append(d);
    return new Promise(res => {
      ok.addEventListener('click', async ev => {
        ev.preventDefault();
        const values = {};
        for (const i of inputs) values[i.name] = i.type === 'checkbox' ? String(i.checked) : i.value.trim();
        ok.disabled = true; err.textContent = '';
        try { await sectionRun(s, a, values); d.close(); }
        catch (e) { err.textContent = errText(e); }
        finally { ok.disabled = false; }
      });
      d.addEventListener('close', () => { gone(d); res(null); }, {once: true});
      d.showModal(); if (inputs[0] && inputs[0].type !== 'checkbox') inputs[0].focus();
    });
  }

  // reportLater reports an error like an uncaught one, without stopping
  // the caller.
  const reportLater = e => { if (window.reportError) window.reportError(e); else setTimeout(() => { throw e; }); };

  // ---- chat with the viewers (docs/design/session-chat.md) ----
  // A card in Sessions: the conversation with one viewer at a time (a
  // picker when there are several), and a text box. The state carries the
  // threads; the list is redrawn only when its messages change, so what
  // is being typed stays. What a viewer wrote is marked read once it shows
  // in a visible window.
  // The state carries summaries only; the shown thread's messages are
  // fetched (chat/messages) when its summary's last number moves past
  // what the page has. pickKey: the picker as last built.
  const chatUI = {id: 0, readN: 0, sending: false, max: 2000, session: 0, msgs: [], have: 0, fetching: false, pickKey: ''};
  function chatThread(c) {
    const ts = (c && c.threads) || [];
    let th = ts.find(x => x.session === chatUI.id);
    if (!th) {
      // The newest conversation that is still going, else the newest.
      const live = ts.filter(x => !x.ended);
      th = (live.length ? live : ts)[(live.length ? live : ts).length - 1];
    }
    return th || null;
  }
  function renderChat(c) {
    const ts = (c && c.threads) || [];
    chatUI.max = (c && c.max) || 2000;
    $('chat-card').hidden = !ts.length;
    const unread = ts.reduce((n, x) => n + (x.unread || 0), 0);
    $('nav-chat').hidden = !unread; $('nav-chat').textContent = unread;
    if (!ts.length) { chatUI.id = 0; chatSwitch(0); return; }
    const th = chatThread(c);
    chatUI.id = th.session;
    if (th.session !== chatUI.session) chatSwitch(th.session);
    // The picker: one entry per conversation, with its unread count. Built
    // again only when one of those changes: the state comes every second,
    // and rebuilding would close a picker the user has open.
    const sel = $('chat-who');
    sel.hidden = ts.length < 2;
    const key = lang + '|' + th.session + '|' + ts.map(x => [x.session, x.name, x.ended, x.unread].join('\x1f')).join('\x1e');
    if (key !== chatUI.pickKey) {
      chatUI.pickKey = key;
      sel.textContent = '';
      for (const x of ts) {
        const o = document.createElement('option'); o.value = String(x.session);
        o.textContent = x.name + (x.ended ? ' · ' + t('chat.ended') : '') + (x.unread ? ' (' + x.unread + ')' : '');
        o.selected = x.session === th.session;
        sel.append(o);
      }
    }
    $('chat-with').textContent = ts.length < 2 ? th.name : '';
    if ((th.last || 0) > chatUI.have) chatFetch(th);
    const canSend = th.open && !th.ended;
    $('chat-note').hidden = canSend;
    $('chat-note').textContent = th.ended ? t('chat.gone') : t('chat.closed');
    $('chat-in').disabled = !canSend; $('chat-send').disabled = !canSend || chatUI.sending;
    chatSeen(th);
  }
  // chatSwitch starts over for another thread.
  function chatSwitch(session) {
    chatUI.msgs = []; chatUI.have = 0; chatUI.readN = 0;
    $('chat-list').textContent = '';
    chatUI.session = session;
  }
  // chatFetch fetches the shown thread's messages after those the page has,
  // and draws them.
  async function chatFetch(th) {
    if (chatUI.fetching) return;
    chatUI.fetching = true;
    const session = th.session;
    try {
      const r = await api('chat/messages', {id: session, after: chatUI.have});
      if (session !== chatUI.session) return;
      const ms = (r.messages || []).filter(m => m.n > chatUI.have);
      if (!ms.length) return;
      chatUI.have = ms[ms.length - 1].n;
      chatUI.msgs = chatUI.msgs.concat(ms).slice(-100);
      chatDraw(th.name);
    } catch (e) {
      /* the thread went: the next state says so */
    } finally {
      chatUI.fetching = false;
      // More may have come meanwhile; and mark read now that they show.
      if (S) { const cur = chatThread(S.chat); if (cur && cur.session === session && (cur.last || 0) > chatUI.have) chatFetch(cur); else chatSeen(cur); }
    }
  }
  function chatDraw(name) {
    const ol = $('chat-list'); ol.textContent = '';
    for (const m of chatUI.msgs) {
      const li = document.createElement('li'); li.className = m.from === 'host' ? 'cmine' : 'ctheirs';
      const who = document.createElement('span'); who.className = 'who';
      who.textContent = m.from === 'host' ? t('chat.me') : name;
      const when = document.createElement('span'); when.className = 'muted small';
      when.textContent = ' ' + new Date(m.at).toLocaleTimeString(lang === 'zh' ? 'zh-CN' : 'en', {hour: '2-digit', minute: '2-digit'});
      const tx = document.createElement('div'); tx.className = 'ctext'; tx.textContent = m.text;
      li.append(who, when, tx); ol.append(li);
    }
    ol.scrollTop = ol.scrollHeight;
  }
  // chatSeen marks th read when its messages are in front of the user.
  function chatSeen(th) {
    if (!th || !th.unread || view !== 'sessions' || document.hidden) return;
    const n = th.last || 0;
    if (chatUI.have < n || chatUI.readN === n) return;
    chatUI.readN = n;
    api('chat/read', {id: th.session}).catch(() => { chatUI.readN = 0; });
  }
  document.addEventListener('visibilitychange', () => { if (S) chatSeen(chatThread(S.chat)); });
  $('chat-who').addEventListener('change', () => {
    chatUI.id = Number($('chat-who').value);
    if (S) renderChat(S.chat);
  });
  async function chatSend() {
    const text = $('chat-in').value.trim();
    if (!text || chatUI.sending || !chatUI.id) return;
    if ([...text].length > chatUI.max) { snack(t('err.chat_too_long', {n: chatUI.max})); return; }
    chatUI.sending = true; $('chat-send').disabled = true;
    try {
      await api('chat/send', {id: chatUI.id, text});
      $('chat-in').value = '';
    } catch (e) {
      snack(errText(e));
    } finally {
      chatUI.sending = false;
      if (S) renderChat(S.chat);
      $('chat-in').focus();
    }
  }
  $('chat-form').addEventListener('submit', ev => { ev.preventDefault(); chatSend(); });
  // Enter sends, Shift+Enter is a new line; not while an input method is
  // composing.
  $('chat-in').addEventListener('keydown', ev => {
    if (ev.key === 'Enter' && !ev.shiftKey && !ev.isComposing && ev.keyCode !== 229) { ev.preventDefault(); chatSend(); }
  });

  // ---- state ----
  let S = null, S0theme;
  function render(s) {
    const first = !S;
    S = s;
    document.documentElement.toggleAttribute('data-theme', !!s.theme);
    if (s.theme) document.documentElement.dataset.theme = s.theme;
    // The computers' tabs follow the app's theme too.
    if (!first && s.theme !== S0theme) for (const h of hosts.values()) {
      try { h.iframe.contentWindow.postMessage({type: 'remohop-theme', theme: s.theme || ''}, h.origin); } catch (e) { /* not loaded yet */ }
    }
    S0theme = s.theme;
    // During the wizard the language is the one picked there: it is saved
    // only with Done, and a state sent before that must not undo it.
    const want = !s.setup && wizLang !== null ? wizLang : s.lang;
    if ((want || sysLang()) !== lang || first) applyLang(want);
    $('bar').hidden = !s.setup;
    if (!s.setup) { for (const el of document.querySelectorAll('#main > .view')) el.hidden = el.id !== 'v-wizard'; renderWizard(); if (first) motion.words(document.querySelector('.wizard h1')); return; }
    // The app opens on Home, which has this computer's ID and password for
    // someone who is here to be helped and quick connect for everyone
    // else; right after the first-run wizard it opens where that left off.
    if (first || !$('v-wizard').hidden) show(view);
    // Each part on its own: a part that fails must not keep the others,
    // above all a connection request's dialog, from showing. The error is
    // reported like any other script error.
    for (const part of [renderComputer, renderSettings, renderRequests, renderQueue, () => { sampleActivity(); renderActivity(); }]) {
      try { part(s); } catch (e) { reportLater(e); }
    }
    if (s.smoke && s.smoke !== lastSmoke) { lastSmoke = s.smoke; smokeView(s.smoke); }
  }
  let lastSmoke = '';
  function smokeView(v) {
    if (v.startsWith('open:')) openHost(v.slice(5)); else show(v);
  }

  // ---- wizard ----
  let wizLang = null;
  function renderWizard() {
    if (wizLang === null) {
      wizLang = S.lang || '';
      // A choice made before (in quick support, which shares it) is preselected.
      if (S.server.chosen) {
        const v = S.server.mode === 'none' ? '' : S.server.mode;
        for (const r of document.querySelectorAll('input[name=wsrv]')) r.checked = r.value === v;
        if (S.server.mode === 'custom') $('wiz-addr').value = S.server.addr;
      }
    }
    for (const b of $('wiz-lang').children) b.setAttribute('aria-pressed', String(b.dataset.lang === wizLang));
    $('wiz-lang').children[0].textContent = t('auto');
  }
  $('wiz-lang').addEventListener('click', ev => {
    const b = ev.target.closest('button'); if (!b) return;
    wizLang = b.dataset.lang; applyLang(wizLang); renderWizard();
  });
  $('wiz-next').addEventListener('click', () => { $('wiz-1').hidden = true; $('wiz-2').hidden = false; $('wiz-s2').className = 'on'; motion.enter($('wiz-2'), 20); });
  $('wiz-back').addEventListener('click', () => { $('wiz-1').hidden = false; $('wiz-2').hidden = true; $('wiz-s2').className = ''; motion.enter($('wiz-1'), -20); });
  $('wiz-addr').addEventListener('focus', () => { document.querySelector('input[name=wsrv][value=custom]').checked = true; });
  // Done answers at once: it is disabled and says it is working until the
  // choices are saved, and the app opens as soon as they are. Switching
  // incoming connections on starts the host, which can take a while the
  // first time (a key to make, the firewall asking): it goes on after the
  // wizard has closed, and nothing waits for the state to come back first.
  $('wiz-done').addEventListener('click', async () => {
    const done = $('wiz-done');
    if (done.disabled) return;
    const mode = document.querySelector('input[name=wsrv]:checked').value;
    const incoming = $('wiz-incoming').checked;
    $('wiz-err').textContent = '';
    done.disabled = $('wiz-back').disabled = true; done.setAttribute('aria-busy', 'true'); done.textContent = t('un.busy');
    try {
      await api('setup', {mode, addr: $('wiz-addr').value, lang: wizLang});
    } catch (e) {
      $('wiz-err').textContent = errText(e);
      return;
    } finally {
      done.disabled = $('wiz-back').disabled = false; done.removeAttribute('aria-busy'); done.textContent = t('done');
    }
    view = incoming ? 'computer' : 'connect';
    if (incoming) api('incoming', {on: true}).catch(e => snack(errText(e)));
    if (!S.setup) render(Object.assign({}, S, {setup: true, lang: wizLang}));
    else show(view);
  });

  // ---- connect ----
  let peers = [];
  let peersBusy = false;
  async function loadPeers(refresh) {
    if (peersBusy || !S || !S.setup) return;
    peersBusy = true;
    try { const j = await api('peers', {refresh}); peers = j.peers || []; renderPeers(); }
    catch (e) { /* keep the old list */ } finally { peersBusy = false; }
  }
  setInterval(() => { if (view === 'connect' || view === 'computer') loadPeers(false); }, 30000);
  function peerTitle(p) { return p.alias || p.name || p.target; }
  // An ID is shown in groups of three, as this computer's own.
  const fmtID = s => /^\d{9}$/.test(s || '') ? s.replace(/(\d{3})(?=\d)/g, '$1 ') : (s || '');
  const PLATFORMS = {windows: 'Windows', darwin: 'macOS', macos: 'macOS', linux: 'Linux', android: 'Android', ios: 'iOS', freebsd: 'FreeBSD'};
  const platformName = p => p ? (PLATFORMS[String(p).toLowerCase().split('/')[0]] || p) : '—';
  function ago(iso) {
    if (!iso) return '—';
    const d = new Date(iso); if (isNaN(d)) return '—';
    const s = Math.round((d.getTime() - Date.now()) / 1000);
    try {
      const rtf = new Intl.RelativeTimeFormat(lang === 'zh' ? 'zh-CN' : 'en', {numeric: 'auto'});
      const a = Math.abs(s);
      if (a < 60) return rtf.format(0, 'second');
      if (a < 3600) return rtf.format(Math.round(s / 60), 'minute');
      if (a < 86400) return rtf.format(Math.round(s / 3600), 'hour');
      if (a < 86400 * 45) return rtf.format(Math.round(s / 86400), 'day');
    } catch (e) { /* old engine: a date */ }
    return d.toLocaleDateString(lang === 'zh' ? 'zh-CN' : 'en', {dateStyle: 'medium'});
  }
  // avatar is a computer's initial with its presence dot.
  // initial is the first letter or digit of a name ("[fe80::1]:21118"
  // starts with a bracket).
  const initial = s => ((String(s || '').match(/[\p{L}\p{N}]/u) || ['?'])[0]).toUpperCase();
  function avatar(title, online) {
    const av = document.createElement('div'); av.className = 'avatar'; av.textContent = initial(title);
    const pr = document.createElement('span'); pr.className = 'pres' + (online ? ' online' : ''); av.append(pr);
    return av;
  }
  function icon(name) {
    const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg'); svg.setAttribute('class', 'i');
    const use = document.createElementNS('http://www.w3.org/2000/svg', 'use'); use.setAttribute('href', '#' + name);
    svg.append(use); return svg;
  }
  let peerFilter = '';
  function peerMatches(p) {
    if (peerFilter === 'online' && p.presence !== 'online') return false;
    if (peerFilter === 'paired' && p.login !== 'pairing') return false;
    const q = $('peer-q').value.trim().toLowerCase().replace(/\s+/g, '');
    if (!q) return true;
    return [p.alias, p.name, p.target, p.group, p.note].some(x => x && x.toLowerCase().replace(/\s+/g, '').includes(q));
  }
  function renderPeers() {
    const box = $('peers'); box.textContent = '';
    $('peers-empty').hidden = peers.length > 0;
    const shown = peers.filter(peerMatches);
    $('peers-nomatch').hidden = !peers.length || shown.length > 0;
    $('peers-head').hidden = !shown.length;
    // Hosts a program saved under a group (RemoHop Teams: a team's
    // devices, under the team's name) are listed under its heading, after
    // the others; without groups there are no headings.
    const groups = [...new Set(shown.map(p => p.group || ''))].sort((x, y) => x === '' ? -1 : y === '' ? 1 : x.localeCompare(y));
    const headed = groups.some(g => g !== '');
    const rows = groups.flatMap(g => [...(headed ? [{heading: g}] : []), ...shown.filter(p => (p.group || '') === g)]);
    for (const p of rows) {
      if ('heading' in p) {
        const h = document.createElement('div'); h.className = 'peer-group'; h.setAttribute('role', 'heading'); h.setAttribute('aria-level', '3');
        h.textContent = p.heading || t('p.others'); box.append(h);
        continue;
      }
      const el = document.createElement('div'); el.className = 'peer';
      const av = avatar(peerTitle(p), p.presence === 'online');
      const txt = document.createElement('div'); txt.className = 'grow';
      const a = document.createElement('div'); a.className = 't'; a.textContent = peerTitle(p);
      const b = document.createElement('div'); b.className = 's';
      const bits = [];
      if (p.alias || p.name) bits.push(fmtID(p.target));
      bits.push(t(p.presence === 'online' ? 'p.online' : p.presence === 'offline' ? 'p.offline' : 'p.unknown'));
      if (p.login === 'pairing') bits.push(t('p.paired'));
      if (p.login === 'saved_password') bits.push(t('p.savedpw'));
      if (p.account) bits.push(t('p.account'));
      if (p.note) bits.push(p.note);
      b.textContent = bits.join(' · '); if (p.note) b.title = b.textContent;
      txt.append(a, b);
      const name = document.createElement('div'); name.className = 'pc-name'; name.append(av, txt);
      const plat = document.createElement('div'); plat.className = 'pc-col'; plat.textContent = platformName(p.platform);
      const seen = document.createElement('div'); seen.className = 'pc-col seen'; seen.dataset.at = p.last_seen || '';
      seen.textContent = p.presence === 'online' ? t('p.online') : ago(p.last_seen);
      const acts = document.createElement('div'); acts.className = 'pc-acts';
      const go = document.createElement('button'); go.className = 'btn tonal sm'; go.textContent = t('c.connect');
      go.addEventListener('click', () => openHost(p.target, peerTitle(p)));
      const more = document.createElement('button'); more.className = 'icon-btn'; more.setAttribute('aria-label', t('p.more', {t: peerTitle(p)})); more.title = '…';
      more.append(icon('i-more'));
      more.addEventListener('click', () => peerMenu(p));
      acts.append(go, more);
      el.append(name, plat, seen, acts);
      box.append(el);
    }
    // counts: the sidebar, the section, Home
    const online = peers.filter(p => p.presence === 'online').length;
    $('nav-peers').hidden = !peers.length; $('nav-peers').textContent = peers.length;
    $('peers-count').hidden = !peers.length; $('peers-count').textContent = peers.length;
    motion.number($('k-saved'), peers.length);
    $('k-saved-s').textContent = peers.length ? t('kpi.saved.s', {n: online}) : t('kpi.saved.s0');
    // Home: the computers seen most recently, online ones first.
    const rec = $('recent'); rec.textContent = '';
    const order = [...peers].sort((x, y) => (y.presence === 'online') - (x.presence === 'online') ||
      (Date.parse(y.last_seen || 0) || 0) - (Date.parse(x.last_seen || 0) || 0));
    $('recent-empty').hidden = peers.length > 0; $('recent-l').hidden = !peers.length;
    for (const p of order.slice(0, 4)) {
      const r = document.createElement('button'); r.type = 'button'; r.className = 'rec';
      const txt = document.createElement('span'); txt.className = 'grow';
      const a = document.createElement('span'); a.className = 't'; a.textContent = peerTitle(p);
      const b = document.createElement('span'); b.className = 's mono'; b.textContent = fmtID(p.target);
      txt.append(a, b);
      const st = document.createElement('span'); st.className = 'rec-st'; st.textContent = p.presence === 'online' ? t('p.online') : ago(p.last_seen);
      r.append(avatar(peerTitle(p), p.presence === 'online'), txt, st, icon('i-chev'));
      r.title = t('c.connect') + ' · ' + peerTitle(p) + (peerTitle(p) === p.target ? '' : ' · ' + fmtID(p.target)); // whole, also when the row cuts it
      r.addEventListener('click', () => openHost(p.target, peerTitle(p)));
      rec.append(r);
    }
  }
  // The "last seen" times age without a new list.
  function renderPeerTimes() {
    for (const el of document.querySelectorAll('#peers .seen[data-at]')) if (el.dataset.at && el.textContent !== t('p.online')) el.textContent = ago(el.dataset.at);
  }
  $('peer-filter').addEventListener('click', ev => {
    const b = ev.target.closest('button'); if (!b) return;
    peerFilter = b.dataset.f;
    for (const x of $('peer-filter').children) x.setAttribute('aria-pressed', String(x === b));
    renderPeers();
  });
  $('peer-q').addEventListener('input', renderPeers);
  $('peers-refresh').addEventListener('click', () => loadPeers(true));
  async function ask(title, label, value) {
    $('ask-title').textContent = title; $('ask-label').textContent = label; $('ask-input').value = value || ''; $('ask-err').textContent = '';
    const d = $('dlg-ask'); d.returnValue = ''; d.showModal(); $('ask-input').focus();
    return new Promise(res => d.addEventListener('close', () => res(d.returnValue === 'ok' ? $('ask-input').value : null), {once: true}));
  }
  // sheet asks title and resolves to the id of the item chosen, or '' for
  // Cancel. Items are a menu of choices, or, with kind 'danger' or
  // 'primary', the answer to a question: a button beside Cancel, red for
  // what cannot be undone (as other dialogs' confirm buttons).
  function sheet(title, items) {
    const d = document.createElement('dialog');
    const f = document.createElement('form'); f.method = 'dialog'; f.className = 'dlg';
    const h = document.createElement('h2'); h.textContent = title; f.append(h);
    const acts = document.createElement('div'); acts.className = 'acts';
    const c = document.createElement('button'); c.value = ''; c.textContent = t('cancel'); acts.append(c);
    let answer = false;
    for (const it of items) {
      const b = document.createElement('button'); b.value = it.id; b.textContent = it.label;
      if (it.kind) { b.className = 'btn' + (it.kind === 'danger' ? ' danger' : ''); acts.append(b); answer = true; } else { b.className = 'btn text block'; f.append(b); }
    }
    c.className = answer ? 'btn text' : 'btn outline';
    f.append(acts);
    d.append(f); document.body.append(d); d.showModal();
    return new Promise(res => d.addEventListener('close', () => { res(d.returnValue); gone(d); }, {once: true}));
  }
  // A saved password, shown so the user can check it, with Copy.
  function showSecret(title, value) {
    const d = document.createElement('dialog');
    const f = document.createElement('form'); f.method = 'dialog'; f.className = 'dlg';
    const h = document.createElement('h2'); h.textContent = title;
    const v = document.createElement('div'); v.className = 'secret mono'; v.textContent = value;
    const acts = document.createElement('div'); acts.className = 'acts';
    const cp = document.createElement('button'); cp.type = 'button'; cp.className = 'btn tonal'; cp.textContent = t('copy');
    cp.addEventListener('click', async () => {
      try { await navigator.clipboard.writeText(value); } catch (e) { /* shown anyway */ }
      snack(t('copied'));
    });
    const c = document.createElement('button'); c.className = 'btn'; c.value = ''; c.textContent = t('close');
    acts.append(cp, c); f.append(h, v, acts); d.append(f); document.body.append(d); d.showModal();
    return new Promise(res => d.addEventListener('close', () => { gone(d); res(); }, {once: true}));
  }
  async function peerMenu(p) {
    const items = [{id: 'rename', label: t('p.rename')}];
    if (p.wake) items.push({id: 'wake', label: t('p.wake')});
    if (p.login === 'saved_password') items.push({id: 'showpw', label: t('p.showpw')}, {id: 'forgetpw', label: t('p.forgetpw')});
    items.push({id: 'mac', label: t('p.mac')}, {id: 'forget', label: t('p.forget')});
    const a = await sheet(peerTitle(p), items);
    try {
      if (a === 'rename') { const v = await ask(t('p.rename.t', {t: p.target}), t('p.name'), p.alias); if (v !== null) await api('peer/alias', {target: p.target, alias: v}); }
      if (a === 'wake') { await api('peer/wake', {target: p.target}); snack(t('p.woke')); }
      if (a === 'mac') { const v = await ask(t('p.mac.t', {t: peerTitle(p)}), t('p.mac.l'), ''); if (v !== null) { await api('peer/mac', {target: p.target, mac: v}); snack(t('saved')); } }
      if (a === 'showpw') { const r = await api('peer/password', {target: p.target}); await showSecret(t('p.pw.t', {t: peerTitle(p)}), r.password); return; }
      if (a === 'forgetpw') { await api('peer/password/forget', {target: p.target}); snack(t('p.forgetpw.done')); }
      if (a === 'forget') { const ok = await sheet(t('p.forget.q', {t: peerTitle(p)}), [{id: 'yes', label: t('p.forget'), kind: 'danger'}]); if (ok === 'yes') await api('peer/forget', {target: p.target}); }
      if (a) loadPeers(true);
    } catch (e) { snack(errText(e)); }
  }
  // ---- on this network ----
  // The computers that answered discovery on the local network, looked
  // for every few seconds while Connect is shown (and not when the window
  // is hidden). Connect uses the address; what a computer says about
  // itself is only a hint, its key is checked when connecting.
  let lanHosts = null, lanErr = '', lanBusy = false;
  async function loadLAN() {
    if (lanBusy || !S || !S.setup || view !== 'connect' || document.hidden) return;
    lanBusy = true;
    try { const j = await api('lan', {}); lanHosts = j.hosts || []; lanErr = j.error || ''; renderLAN(); }
    catch (e) { /* keep the old list */ } finally { lanBusy = false; }
  }
  setInterval(loadLAN, 4000);
  document.addEventListener('visibilitychange', loadLAN);
  function renderLAN() {
    const box = $('lan'); box.textContent = '';
    const list = lanHosts || [];
    $('lan-count').hidden = !list.length; $('lan-count').textContent = list.length;
    $('lan-head').hidden = !list.length;
    $('lan-empty').hidden = list.length > 0;
    $('lan-empty-t').textContent = lanErr ? t('lan.err', {m: lanErr}) : t(lanHosts === null ? 'lan.looking' : 'lan.none');
    $('lan-empty-t').classList.toggle('bad', !!lanErr);
    // Nothing answered: ⓘ says why that may be (a firewall).
    const none = !list.length && lanHosts !== null && !lanErr;
    $('lan-why').hidden = !none;
    if (!none) { $('h-lan-none').hidden = true; $('lan-why').setAttribute('aria-expanded', 'false'); }
    for (const h of list) {
      const title = h.name || h.addr;
      const el = document.createElement('div'); el.className = 'peer';
      const txt = document.createElement('div'); txt.className = 'grow';
      const a = document.createElement('div'); a.className = 't'; a.textContent = title;
      const b = document.createElement('div'); b.className = 's';
      const bits = [h.addr];
      if (h.saved) bits.push(t('lan.saved', {t: fmtID(h.saved)}));
      if (h.paired) bits.push(t('p.paired'));
      b.textContent = bits.join(' · ');
      txt.append(a, b);
      const name = document.createElement('div'); name.className = 'pc-name'; name.append(avatar(title, true), txt);
      const id = document.createElement('div'); id.className = 'pc-col mono'; id.textContent = h.id ? fmtID(h.id) : '—';
      const key = document.createElement('div'); key.className = 'pc-col mono';
      if (h.conflict) {
        const c = document.createElement('span'); c.className = 'chip bad'; c.textContent = t('lan.conflict');
        c.title = t('lan.conflict.tip', {t: fmtID(h.conflict)});
        key.append(c);
      } else { key.textContent = h.fingerprint; key.title = h.fingerprint; }
      const acts = document.createElement('div'); acts.className = 'pc-acts';
      const go = document.createElement('button'); go.className = 'btn tonal sm'; go.textContent = t('c.connect');
      go.setAttribute('aria-label', t('c.connect') + ' · ' + title);
      go.addEventListener('click', () => openHost(h.addr, title));
      acts.append(go);
      el.append(name, id, key, acts);
      box.append(el);
    }
  }

  // Connect (and Home's quick connect): an ID, a saved name or host:port.
  function connectTo(input) {
    const v = input.value.trim(); if (!v) return;
    $('c-err').textContent = '';
    const p = peers.find(x => x.target === v.replace(/\s+/g, '') || x.alias === v);
    openHost(p ? p.target : v, p ? peerTitle(p) : v);
  }
  $('connect-form').addEventListener('submit', ev => { ev.preventDefault(); connectTo($('target')); });
  $('qc-form').addEventListener('submit', ev => { ev.preventDefault(); connectTo($('qc-target')); });

  // ---- host tabs ----
  // The computers in the sidebar are put in order by dragging, or with
  // Alt+Up and Alt+Down. Only the rows move: a frame that is moved in the
  // document loads again, which would end its connection.
  const tabOrder = motion.sortable($('host-tabs'), '.tab.host', (tabs, moved) => {
    const all = new Map(hosts); hosts.clear();
    for (const tab of tabs) { const k = tab.dataset.view.slice(5); hosts.set(k, all.get(k)); }
    renderOut();
    if (moved) $('said').textContent = t('h.moved', {t: moved.title, n: tabs.indexOf(moved) + 1, m: tabs.length});
  });
  motion.track($('host-tabs'))();
  fit.start(t, ['peers', 'lan', 'queue', 'sessions', 'out-list', 'trusted', 'svc-list'].map($));
  async function openHost(target, title) {
    target = target.trim();
    if (/^[\d\s]+$/.test(target)) target = target.replace(/\s+/g, '');
    if (hosts.has(target)) { show('host:' + target); return; }
    let url;
    try { url = (await api('console', {target})).url; } catch (e) { $('c-err').textContent = errText(e); show('connect'); return; }
    const h = {target, title: fmtID(title || target), origin: new URL(url).origin, state: 'wait'};
    // A computer open in this window: a closable row of the sidebar (an
    // avatar with its connection dot in the icon rail).
    const tab = document.createElement('div'); tab.className = 'tab host'; tab.setAttribute('role', 'button'); tab.dataset.view = tab.dataset.key = 'host:' + target;
    tab.tabIndex = 0;
    const hav = document.createElement('span'); hav.className = 'hav';
    const letter = document.createElement('span'); letter.className = 'hav-l'; letter.textContent = initial(h.title);
    const dot = document.createElement('span'); dot.className = 'dot wait';
    hav.append(letter, dot);
    const name = document.createElement('span'); name.className = 'name lbl'; name.textContent = h.title;
    const pop = document.createElement('button'); pop.className = 'x pop'; pop.title = t('h.popout'); pop.setAttribute('aria-label', t('h.popout'));
    pop.append(icon('i-popout'));
    const x = document.createElement('button'); x.className = 'x close'; x.title = t('h.close'); x.setAttribute('aria-label', t('h.close'));
    x.append(icon('i-close'));
    tab.append(hav, name, pop, x);
    tab.title = h.title;
    tab.addEventListener('click', ev => { if (!ev.target.closest('.x')) show('host:' + target); });
    tab.addEventListener('keydown', ev => { if (ev.target === tab && (ev.key === 'Enter' || ev.key === ' ')) { ev.preventDefault(); show('host:' + target); } });
    x.addEventListener('click', () => closeHost(target, true));
    pop.addEventListener('click', () => popOut(target));
    tab.setAttribute('aria-keyshortcuts', 'Alt+ArrowUp Alt+ArrowDown');
    $('host-tabs').append(tab);
    motion.enter(tab, -12);
    const v = document.createElement('section'); v.className = 'view host'; v.setAttribute('aria-label', h.title);
    const f = document.createElement('iframe');
    f.title = h.title; f.allow = 'fullscreen; clipboard-read; clipboard-write; autoplay; microphone';
    f.src = url;
    v.append(f); $('hostviews').append(v);
    Object.assign(h, {tab, dot, name, letter, viewEl: v, iframe: f});
    hosts.set(target, h);
    renderOut();
    show('host:' + target);
  }
  function closeHost(target, disconnect) {
    const h = hosts.get(target); if (!h) return;
    if (disconnect) {
      try { h.iframe.contentWindow.postMessage({type: 'remohop-disconnect'}, h.origin); } catch (e) { /* gone */ }
      api('console/close', {target}).catch(() => {});
    }
    tabOrder.dropped();
    const drawn = motion.track($('host-tabs'));
    h.tab.remove(); h.viewEl.remove(); hosts.delete(target);
    drawn();
    renderOut();
    if (view === 'host:' + target) show(hosts.size ? 'host:' + [...hosts.keys()].pop() : 'connect');
  }
  // A computer's picture in full screen (its Full screen button or F11, in
  // the host's frame): the keyboard lock, which gives the page Esc so that
  // one press reaches the remote computer and holding it leaves full
  // screen, can only be taken by the top-level page (in the frame,
  // navigator.keyboard.lock rejects), so this page takes it for the frame
  // and lets it go when full screen ends. A pop-out window is top-level and
  // takes its own (desktop.js).
  document.addEventListener('fullscreenchange', () => {
    const kb = navigator.keyboard, f = document.fullscreenElement;
    if (!kb || !kb.lock) return;
    if (f && [...hosts.values()].some(h => h.iframe === f)) kb.lock().catch(() => {});
    else if (kb.unlock) kb.unlock();
  });
  // The computers open in this window, on the Sessions page.
  function renderOut() {
    // The app installs a downloaded update only while no computer is
    // open here.
    if (renderOut.n !== hosts.size) { renderOut.n = hosts.size; api('tabs', {count: hosts.size}).catch(() => {}); }
    $('host-sec').hidden = !hosts.size;
    $('out-count').hidden = !hosts.size; $('out-count').textContent = hosts.size;
    $('out-empty').hidden = hosts.size > 0;
    const box = $('out-list'), drawn = motion.track(box); box.textContent = '';
    for (const h of hosts.values()) {
      const r = document.createElement('div'); r.className = 'list-row'; r.dataset.key = h.target;
      const av = avatar(h.title, h.state === 'connected');
      const g = document.createElement('div'); g.className = 'grow';
      const a = document.createElement('div'); a.className = 't'; a.textContent = h.title;
      const b = document.createElement('div'); b.className = 'muted small';
      b.textContent = [fmtID(h.target) !== h.title ? fmtID(h.target) : '', t(h.state === 'connected' ? 'out.connected' : h.state === 'closed' ? 'out.closed' : 'out.wait')].filter(Boolean).join(' · ');
      g.append(a, b);
      const sh = document.createElement('button'); sh.type = 'button'; sh.className = 'btn tonal sm'; sh.textContent = t('out.show');
      sh.addEventListener('click', () => show('host:' + h.target));
      const pop = document.createElement('button'); pop.type = 'button'; pop.className = 'icon-btn'; pop.title = t('h.popout'); pop.setAttribute('aria-label', t('h.popout'));
      pop.append(icon('i-popout')); pop.addEventListener('click', () => popOut(h.target));
      const x = document.createElement('button'); x.type = 'button'; x.className = 'btn text sm'; x.textContent = t('s.disc');
      x.addEventListener('click', () => closeHost(h.target, true));
      // The buttons stay together; in a narrow window they move under the name.
      const acts = document.createElement('div'); acts.className = 'tr-acts'; acts.append(sh, pop, x);
      r.append(av, g, acts); box.append(r);
    }
    drawn();
  }
  // Popping out moves the host into a window of its own: the window joins
  // this page's gateway session (the console hands over its session id),
  // so the connection is not made again.
  const pendingPop = new Map();
  function popOut(target) {
    const h = hosts.get(target); if (!h) return;
    pendingPop.set(target, true);
    h.iframe.contentWindow.postMessage({type: 'remohop-sid-request'}, h.origin);
  }
  window.addEventListener('message', async ev => {
    const h = [...hosts.values()].find(x => x.iframe.contentWindow === ev.source);
    if (!h || ev.origin !== h.origin || !ev.data || typeof ev.data !== 'object') return;
    const m = ev.data;
    if (m.type === 'remohop-session') {
      // A page that loaded while the theme changed gets it now.
      if (h.theme !== (S && S.theme || '')) { h.theme = S && S.theme || ''; h.iframe.contentWindow.postMessage({type: 'remohop-theme', theme: h.theme}, h.origin); }
      h.dot.className = 'dot' + (m.state === 'connected' ? ' on' : m.state === 'closed' ? '' : ' wait');
      h.state = m.state === 'connected' ? 'connected' : m.state === 'closed' ? 'closed' : 'wait';
      if (m.title && typeof m.title === 'string') {
        h.title = fmtID(m.title.slice(0, 80)); h.name.textContent = h.title; h.tab.title = h.title;
        h.letter.textContent = initial(h.title); h.viewEl.setAttribute('aria-label', h.title);
      }
      renderOut();
    } else if (m.type === 'remohop-closed') {
      closeHost(h.target, false);
    } else if (m.type === 'remohop-sid' && pendingPop.get(h.target) && typeof m.sid === 'string') {
      pendingPop.delete(h.target);
      try { await api('popout', {target: h.target, title: h.title, sid: m.sid}); closeHost(h.target, false); }
      catch (e) { snack(errText(e)); }
    }
  });

  // ---- this computer ----
  // Screen sharing without ffmpeg: say so while others may connect, and
  // offer to install it where RemoHop can (Windows, macOS).
  function renderFFmpeg(ff, on) {
    $('ff').hidden = !(on && ff.missing) && !ff.stage;
    const btn = $('ff-install');
    btn.hidden = !ff.can_install; btn.disabled = !!ff.stage;
    $('ff-install-t').textContent = t('ff.install', {mb: ff.size_mb});
    let st = '';
    if (ff.stage) st = t('ff.' + ff.stage, {p: ff.percent});
    else if (ff.error) st = t('ff.failed', {m: ff.error});
    $('ff-status').textContent = st;
    $('ff-row').hidden = btn.hidden && !st;
    // Where the download comes from is behind ⓘ; what to do instead of
    // installing it here is said plainly.
    $('ff-info').hidden = !ff.can_install;
    $('ff-src').textContent = ff.can_install ? t('ff.from', {v: ff.version, s: ff.source}) : '';
    if (!ff.can_install) { $('h-ff').hidden = true; $('ff-info').setAttribute('aria-expanded', 'false'); }
    let note = '';
    if (ff.disabled) note = t('ff.off', {b: ff.disabled});
    else if (!ff.can_install && S && S.ui && S.ui.platform === 'linux') note = t('ff.linux');
    $('ff-note').textContent = note; $('ff-note').hidden = !note;
  }
  $('ff-install').addEventListener('click', () => api('ffmpeg/install').catch(e => snack(errText(e))));

  function renderComputer(s) {
    const i = s.incoming;
    $('incoming').checked = i.on;
    // Another host (the RemoHop service) serves this computer, and it
    // accepts the app's password on its ID: the ID and the password are
    // shown as when the app serves the computer itself.
    const front = i.on && i.phase === 'elsewhere' && !!i.front;
    const myID = front ? i.other_id : i.id;
    let cls = '', txt = '';
    switch (i.phase) {
      case 'off': txt = t('in.off'); break;
      case 'starting': cls = 'wait'; txt = t('in.starting'); break;
      case 'ready': cls = i.online ? 'ok' : 'wait'; txt = t(i.online ? 'in.ready' : 'in.offline'); break;
      case 'no_server': cls = 'ok'; txt = t('in.noserver'); break;
      case 'elsewhere': cls = i.other_offline ? 'wait' : 'ok';
        txt = front ? t(i.other_offline ? 'in.front.off' : 'in.front') : t(i.other_offline ? 'in.elsewhere.off' : 'in.elsewhere', {id: i.other_id || '?'}); break;
      case 'error': cls = 'bad'; txt = t('in.error'); break;
    }
    // A server that does not answer within about 10 s is likely a wrong
    // address: say so, and lead to the setting.
    const unreach = i.on && i.phase === 'starting' && i.waited >= 10 && s.server.mode !== 'none';
    if (unreach) { cls = 'bad'; txt = t('in.unreach', {s: s.server.mode === 'custom' ? s.server.addr : t('in.official')}); }
    $('in-fix').hidden = !unreach;
    $('in-status').className = 'status ' + cls; $('in-status-t').textContent = txt;
    const showCreds = i.on && (i.phase === 'ready' || i.phase === 'starting' || i.phase === 'no_server' || front);
    $('creds').hidden = !showCreds;
    $('in-offnote').hidden = i.on;
    // A service older than the app cannot take the app's password: say
    // why Home shows none, and offer the way out.
    $('in-svcnote').hidden = !(i.on && i.phase === 'elsewhere' && !front && s.unattended && s.unattended.outdated);
    // The sidebar's foot: this computer, reachable or not, and its ID.
    $('me-pres').className = 'pres' + (cls === 'ok' ? ' online' : cls === 'wait' ? ' wait' : cls === 'bad' ? ' bad' : '');
    // Served by the service: its ID (on Windows another than the app's).
    $('me-s').textContent = showCreds && myID ? myID : i.on && i.phase === 'elsewhere' && i.other_id ? i.other_id : t(i.on && cls !== 'bad' ? 'me.on' : 'me.off');
    $('me').title = t('me.title') + ' · ' + txt;
    const id = $('in-id');
    id.textContent = myID || (i.phase === 'no_server' ? '—' : '…'); id.classList.toggle('pending', !myID);
    const fixed = i.password_mode === 'fixed';
    $('in-pw-l').textContent = t(fixed ? 'in.pwfixed' : 'in.pw');
    $('in-pw').dataset.value = i.password || '';
    $('in-pw').textContent = !i.password ? '…' : fixed && !pwShown ? '••••••••' : i.password;
    $('regen').hidden = fixed; $('pw-reveal').hidden = !fixed;
    $('pw-reveal').setAttribute('aria-pressed', String(pwShown));
    $('pw-reveal').querySelector('span').textContent = t(pwShown ? 'in.hide' : 'in.show');
    $('in-addr').hidden = !(i.addresses && i.addresses.length);
    if (i.addresses) $('in-addr').textContent = t('in.addr', {a: i.addresses.slice(0, 3).join(', ')});
    $('in-err').textContent = i.phase === 'error' ? (i.error || '') : '';
    renderFFmpeg(s.ffmpeg || {}, i.on);
    // sessions
    const box = $('sessions'), drawn = motion.track(box); box.textContent = '';
    $('sessions-box').hidden = !i.sessions.length;
    $('sessions-empty').hidden = i.sessions.length > 0;
    $('badge').hidden = !i.sessions.length;
    $('live-count').hidden = !i.sessions.length; $('live-count').textContent = i.sessions.length;
    motion.number($('k-live'), i.sessions.length);
    $('k-live-s').textContent = i.sessions.length ? t('kpi.live.s', {c: i.sessions.filter(x => x.control).length, f: i.sessions.filter(x => x.files).length}) : t('kpi.live.s0');
    $('k-live-dot').classList.toggle('on', i.sessions.length > 0);
    for (const x of i.sessions) {
      const el = document.createElement('div'); el.className = 'sess'; el.dataset.key = x.id;
      el.append(avatar(x.label || '?', true));
      const g = document.createElement('div'); g.className = 'grow';
      const a = document.createElement('div'); a.className = 't'; a.textContent = x.label;
      const b = document.createElement('div'); b.className = 'muted small';
      b.textContent = [x.from, fmtDur(x.seconds), x.trusted ? t('s.remembered') : ''].filter(Boolean).join(' · ');
      g.append(a, b);
      const chips = document.createElement('div'); chips.className = 'chips';
      const view = document.createElement('span'); view.className = 'chip'; view.setAttribute('aria-pressed', 'true'); view.textContent = t('s.view');
      chips.append(view);
      for (const [k, on] of [['control', x.control], ['files', x.files]]) {
        const c = document.createElement('button'); c.className = 'chip'; c.setAttribute('aria-pressed', String(on)); c.textContent = t('s.' + k);
        c.addEventListener('click', () => api('session', {id: x.id, control: k === 'control' ? !x.control : x.control, files: k === 'files' ? !x.files : x.files}).catch(e => snack(errText(e))));
        chips.append(c);
      }
      const d = document.createElement('button'); d.className = 'btn danger sm'; d.textContent = t('s.disc');
      d.addEventListener('click', () => api('disconnect', {id: x.id}).catch(e => snack(errText(e))));
      el.append(g, chips, d); box.append(el);
    }
    drawn();
    renderChat(s.chat);
    // unattended
    const u = s.unattended;
    let us = t('un.off'), sub = t('un.offsub'), ucls = 'bad';
    if (!u.available) { sub = u.other ? t('un.other', {d: u.other}) : t('un.na'); ucls = ''; }
    if (u.installed) { us = t('un.on'); sub = u.running ? t('un.runok') : t('un.stopped'); ucls = u.running ? 'ok' : 'wait'; }
    // The Windows service still runs an older copy of the program (the app
    // was upgraded): said here too, with its button, where it stays (the
    // banner can be dismissed, and gives way to an app update). An old
    // service may lack what the app's version fixed, ffmpeg of its own
    // for screen sharing among them.
    // The Windows service keeps the rendezvous server it was given until
    // it is updated (the same button).
    if (u.installed && u.server_changed) { sub = u.pin_changed ? t('un.srvkey') : t('un.srv', {s: u.old_server || t('srv.none')}); ucls = 'wait'; }
    if (u.installed && u.outdated) { sub = svcOutdatedText(u.outdated); ucls = 'wait'; }
    if (u.busy) { sub = t('un.busy'); ucls = 'wait'; }
    $('un-status').className = 'status ' + ucls;
    $('un-state').textContent = us; $('un-sub').textContent = u.error ? errText({message: u.error}) : sub;
    $('un-sub').classList.toggle('bad', !!u.error);
    $('un-switch').checked = !!u.installed; $('un-switch').disabled = !u.available || !!u.busy;
    $('un-open-st').className = 'status ' + ucls; $('un-open-t').textContent = us;
    $('un-manage').hidden = !u.installed || !!u.busy;
    // Windows: the policy that lets the service send Ctrl+Alt+Del is off
    // (a service set up before the app turned it on with it).
    $('un-cad').hidden = !(u.installed && u.needs_admin && !u.ctrl_alt_del);
    $('un-cad').title = t('un.cad.help');
    $('un-upd').hidden = !u.outdated && !u.server_changed;
    $('svc-row').hidden = !u.installed;
    // Buttons that make Windows ask for an administrator carry its shield,
    // and say so when hovered (no fine print under them).
    document.documentElement.classList.toggle('needs-admin', !!u.needs_admin);
    for (const id of ['un-sess', 'un-pw', 'un-upd', 'un-ok', 'un-idget', 'un-reveal', 'srv-svc-upd', 'in-svcupd']) $(id).title = u.needs_admin ? t('un.admin') : '';
    // The service's own ID and password (another ID than this app's on
    // Windows). The password shows only when asked for, and hides again.
    $('un-creds').hidden = !u.installed; $('un-creds-off').hidden = !!u.installed;
    if (!u.installed) unPw = null;
    $('un-id').textContent = u.id || '—'; $('un-id').dataset.value = u.id || '';
    $('un-idcopy').hidden = !u.id; $('un-idget').hidden = !!u.id;
    $('un-pwv').textContent = unPw === null ? '••••••••' : unPw; $('un-pwv').dataset.value = unPw || '';
    $('un-pwcopy').hidden = !unPw;
    $('un-reveal').setAttribute('aria-pressed', String(unPw !== null));
    $('un-reveal').querySelector('span').textContent = t(unPw !== null ? 'in.hide' : 'in.show');
    // trusted
    const tr = $('trusted'), trDrawn = motion.track(tr); tr.textContent = '';
    $('trusted-box').hidden = !s.trusted.length;
    $('trusted-empty').hidden = s.trusted.length > 0;
    for (const d of s.trusted) {
      const r = document.createElement('div'); r.className = 'item'; r.dataset.key = d.identity;
      r.append(tile('', 'i-device'));
      const g = document.createElement('div'); g.className = 'lbl';
      const a = document.createElement('div'); a.className = 't'; a.textContent = d.name || t('req.unknown');
      const b = document.createElement('div'); b.className = 'muted small mono';
      b.textContent = keyText(d.identity);
      g.append(a, b);
      // The access it gets next time: the same chips as Connected now.
      const chips = document.createElement('div'); chips.className = 'chips';
      const view = document.createElement('span'); view.className = 'chip'; view.setAttribute('aria-pressed', 'true'); view.textContent = t('s.view');
      chips.append(view);
      for (const [k, on] of [['control', d.control], ['files', d.files]]) {
        const c = document.createElement('button'); c.className = 'chip'; c.setAttribute('aria-pressed', String(on)); c.textContent = t('s.' + k);
        c.addEventListener('click', () => api('edit-device', {identity: d.identity, alias: d.name || '', control: k === 'control' ? !d.control : d.control, files: k === 'files' ? !d.files : d.files}).catch(e => snack(errText(e))));
        chips.append(c);
      }
      const rn = document.createElement('button'); rn.className = 'btn text sm'; rn.textContent = t('p.rename');
      rn.addEventListener('click', async () => {
        const v = await ask(t('tr.rename'), t('p.name'), d.name || '');
        if (v !== null && v.trim()) api('edit-device', {identity: d.identity, alias: v.trim(), control: d.control, files: d.files}).catch(e => snack(errText(e)));
      });
      const f = document.createElement('button'); f.className = 'btn text sm'; f.textContent = t('tr.forget');
      f.addEventListener('click', () => api('forget-device', {identity: d.identity}).catch(e => snack(errText(e))));
      const acts = document.createElement('div'); acts.className = 'tr-acts'; acts.append(chips, rn, f);
      r.append(g, acts); tr.append(r);
    }
    trDrawn();
  }
  // tile is a list row's coloured icon (style.css .tile).
  function tile(colour, name) {
    const sp = document.createElement('span'); sp.className = ('tile ' + colour).trim();
    sp.append(icon(name)); return sp;
  }
  function fmtDur(s) { const m = Math.floor(s / 60); return m < 60 ? m + ':' + String(s % 60).padStart(2, '0') : Math.floor(m / 60) + 'h' + String(m % 60).padStart(2, '0'); }
  // A key fingerprint is short enough to show whole; cutting it would
  // leave half a group that matches nothing the other side reads out.
  function keyText(k) { return k || ''; }
  $('incoming').addEventListener('change', ev => api('incoming', {on: ev.target.checked}).catch(e => { snack(errText(e)); }));
  $('regen').addEventListener('click', () => api('regenerate').catch(e => snack(errText(e))));
  // The user's own password shows as dots until "Show password".
  let pwShown = false;
  let unPw = null, unPwTimer = 0; // the unattended password, while shown
  $('pw-reveal').addEventListener('click', () => { pwShown = !pwShown; if (S) render(S); });
  $('pw-set').addEventListener('click', () => {
    const fixed = S.incoming.password_mode === 'fixed';
    for (const r of document.querySelectorAll('input[name=pwmode]')) r.checked = r.value === (fixed ? 'fixed' : 'temporary');
    $('pw-1').value = $('pw-2').value = ''; $('pw-err').textContent = '';
    $('dlg-pw').showModal();
  });
  for (const id of ['pw-1', 'pw-2']) $(id).addEventListener('focus', () => { document.querySelector('input[name=pwmode][value=fixed]').checked = true; });
  $('pw-form').addEventListener('submit', async ev => {
    if (ev.submitter && ev.submitter.value !== 'ok') return;
    ev.preventDefault();
    const fixed = document.querySelector('input[name=pwmode]:checked').value === 'fixed';
    if (fixed && $('pw-1').value !== $('pw-2').value) { $('pw-err').textContent = t('un.mismatch'); return; }
    if (fixed && !$('pw-1').value && S.incoming.password_mode === 'fixed') { $('dlg-pw').close(); return; } // unchanged
    try { await api('own-password', {password: fixed ? $('pw-1').value : ''}); $('dlg-pw').close(); pwShown = false; snack(t('pwm.saved')); }
    catch (e) { $('pw-err').textContent = errText(e); }
  });
  $('disc-all').addEventListener('click', () => api('disconnect', {id: 0}).catch(e => snack(errText(e))));
  for (const b of document.querySelectorAll('[data-copy]')) b.addEventListener('click', () => {
    const src = $(b.dataset.copy);
    copyText((src.dataset.value || src.textContent).trim(), b);
  });

  // unattended ID and password
  $('un-reveal').addEventListener('click', async () => {
    clearTimeout(unPwTimer);
    if (unPw !== null) { unPw = null; render(S); return; }
    try {
      const r = await api('unattended/reveal');
      unPw = (r && r.password) || '';
      if (!unPw) snack(t('un.nopw'));
      unPwTimer = setTimeout(() => { unPw = null; if (S) render(S); }, 60000);
    } catch (e) { snack(errText(e)); }
    if (S) render(S);
  });
  $('un-idget').addEventListener('click', async () => {
    try { await api('unattended/sessions'); } catch (e) { snack(errText(e)); }
  });
  // unattended dialog
  $('un-open').addEventListener('click', () => $('dlg-uncreds').showModal());
  $('dlg-uncreds').addEventListener('close', () => { clearTimeout(unPwTimer); unPw = null; if (S) render(S); });
  // The switch shows the service's state; flipping it asks for that state,
  // and the next render shows what came of it.
  $('un-switch').addEventListener('change', async ev => {
    const on = ev.target.checked;
    ev.target.checked = !on;
    if (!on) {
      try { await api('unattended/disable'); } catch (e) { snack(errText(e)); }
      return;
    }
    pwMode = 'enable';
    $('un-pw1').value = $('un-pw2').value = ''; $('un-err').textContent = '';
    $('un-ok-t').textContent = t('un.enable');
    $('dlg-un').showModal();
  });
  let pwMode = 'enable';
  $('un-gen').addEventListener('click', () => {
    const a = 'ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789';
    const r = crypto.getRandomValues(new Uint8Array(16));
    let p = ''; for (const x of r) p += a[x % a.length];
    p = p.slice(0, 4) + '-' + p.slice(4, 8) + '-' + p.slice(8, 12) + '-' + p.slice(12) + '7';
    $('un-pw1').type = $('un-pw2').type = 'text';
    $('un-pw1').value = $('un-pw2').value = p;
  });
  $('un-form').addEventListener('submit', async ev => {
    if (ev.submitter && ev.submitter.value !== 'ok') return;
    ev.preventDefault();
    if ($('un-pw1').value !== $('un-pw2').value) { $('un-err').textContent = t('un.mismatch'); return; }
    $('un-ok').disabled = true; $('un-ok').setAttribute('aria-busy', 'true'); $('un-err').textContent = ''; $('un-wait').hidden = false;
    const label = $('un-ok-t').textContent; $('un-ok-t').textContent = t('un.busy');
    try {
      await api(pwMode === 'change' ? 'unattended/password' : 'unattended/enable', {password: $('un-pw1').value});
      $('dlg-un').close();
      if (pwMode === 'change') snack(t('un.pwdone'));
    }
    catch (e) { $('un-err').textContent = errText(e); } finally { $('un-ok').disabled = false; $('un-ok').removeAttribute('aria-busy'); $('un-ok-t').textContent = label; $('un-wait').hidden = true; }
  });

  // The service's connections: on Windows each look and each change is an
  // administrator step (the service's state is administrators' only).
  async function loadSvc() {
    $('svc-err').textContent = '';
    const box = $('svc-list'); box.textContent = '…';
    try {
      const ss = (await api('unattended/sessions')).sessions || [];
      box.textContent = '';
      if (!ss.length) { const p = document.createElement('p'); p.className = 'muted'; p.textContent = t('un.none'); box.append(p); }
      for (const x of ss) {
        const r = document.createElement('div'); r.className = 'list-row';
        const g = document.createElement('div'); g.className = 'grow';
        const a = document.createElement('div'); a.className = 't'; a.textContent = x.device || x.peer;
        const b = document.createElement('div'); b.className = 'muted small'; b.textContent = [x.from, x.path].filter(Boolean).join(' · ');
        g.append(a, b);
        const d = document.createElement('button'); d.type = 'button'; d.className = 'btn text sm'; d.textContent = t('s.disc');
        d.addEventListener('click', async () => { try { await api('unattended/disconnect', {id: x.id}); loadSvc(); } catch (e) { $('svc-err').textContent = errText(e); } });
        r.append(g, d); box.append(r);
      }
      $('svc-all').hidden = !ss.length;
    } catch (e) { box.textContent = ''; $('svc-err').textContent = errText(e); }
  }
  for (const id of ['un-sess', 'un-sess2']) $(id).addEventListener('click', () => { $('dlg-svc').showModal(); loadSvc(); });
  $('svc-all').addEventListener('click', async () => { try { await api('unattended/disconnect', {id: 0}); loadSvc(); } catch (e) { $('svc-err').textContent = errText(e); } });
  $('un-pw').addEventListener('click', () => {
    pwMode = 'change';
    $('un-pw1').value = $('un-pw2').value = ''; $('un-err').textContent = '';
    $('un-ok-t').textContent = t('un.change');
    $('dlg-un').showModal();
  });

  // ---- connection requests ----
  // reqShown is the request in the dialog. An answer is sent the moment it
  // is given (Allow, Deny or Esc), for that request, and the request is
  // kept out of the dialog and the queue from then on: the host lists it
  // until its login has taken the answer, and a state sent before the
  // answer may still arrive after it.
  let reqShown = 0;
  const answered = new Set();
  function waiting(s) {
    const all = s.incoming.requests;
    for (const n of answered) if (!all.some(r => r.n === n)) answered.delete(n);
    return all.filter(r => !answered.has(r.n));
  }
  function answer(allow) {
    const n = reqShown, d = $('dlg-req');
    if (!n) return;
    reqShown = 0;
    answered.add(n);
    const body = {n, allow, control: $('req-control').checked, files: $('req-files').checked, remember: $('req-remember').checked};
    if (d.open) d.close();
    api('decide', body).catch(e => {
      if (e.code === 'gone') return;
      answered.delete(n); // still waiting: ask again
      snack(errText(e));
      if (S) render(S);
    });
    // The next request, if one waits, comes up now.
    if (S) { renderRequests(S); renderQueue(S); }
  }
  function renderRequests(s) {
    const list = waiting(s);
    const d = $('dlg-req');
    const cur = list.find(r => r.n === reqShown);
    if (cur) { updateLeft(cur); return; }
    if (reqShown && d.open) d.close();
    reqShown = 0;
    if (!list.length) return;
    const r = list[0];
    reqShown = r.n;
    const who = whoAsks(r);
    // An action of a session on a grant is answered like a request for
    // more access: allow or deny, nothing to choose.
    const access = (r.access && r.access.length) || r.action;
    const more = r.access && r.access.length;
    $('req-title').textContent = !more && r.action ? t('req.title.action', {d: who, g: r.grant}) : t(access ? 'req.title.access' : 'req.title', {d: who});
    const chips = $('req-chips'); chips.textContent = '';
    if (!access) {
      const c = document.createElement('span'); c.className = 'chip ' + (r.first_seen ? 'bad' : 'ok'); c.textContent = t(r.first_seen ? 'req.new' : 'req.known'); chips.append(c);
    }
    $('req-warn').hidden = !!access || !r.first_seen;
    const kv = $('req-kv'); kv.textContent = '';
    // Labels as the table's other labels: without the colon the string has
    // where it stands alone.
    const add = (k, v) => { if (!v) return; const dt = document.createElement('dt'); dt.textContent = t(k).replace(/[:：]\s*$/, ''); const dd = document.createElement('dd'); dd.textContent = v; kv.append(dt, dd); };
    add('req.device', who); add('req.key', keyText(r.identity)); add('req.from', r.from);
    if (more) add('req.asks', r.access.map(f => t('req.' + f)).filter(Boolean).join(', '));
    else if (r.action) add('req.action', r.action);
    $('req-choice').hidden = !!access; $('req-remember-row').hidden = !!access;
    // An unknown device gets view only unless the user ticks more.
    $('req-control').checked = false; $('req-files').checked = false; $('req-remember').checked = false;
    updateLeft(r);
    if (!d.open) d.showModal();
    $('req-deny').focus();
  }
  // whoAsks names a device that asks: the name it gave itself, or else the
  // start of its key, which tells two nameless devices apart (older phone
  // apps send no name).
  function whoAsks(r) {
    return r.device || r.name || (r.identity ? t('req.unnamed', {k: r.identity.split(':').slice(0, 2).join(':')}) : t('req.unknown'));
  }
  function updateLeft(r) { $('req-left').textContent = t('req.left', {n: r.left}); }

  // ---- the approval queue (Sessions) ----
  // Every request waiting for an answer, the first one also in the dialog,
  // with the time it has left as a bar of cells.
  function renderQueue(s) {
    const list = waiting(s), total = s.ask_timeout || 60;
    for (const id of ['q-count', 'nav-queue']) { $(id).hidden = !list.length; $(id).textContent = list.length; }
    $('queue-empty').hidden = list.length > 0;
    motion.number($('k-queue'), list.length);
    $('k-queue-dot').classList.toggle('on', list.length > 0);
    $('k-queue-s').textContent = list.length ? t('kpi.queue.s', {n: Math.min(...list.map(r => r.left))}) : t('kpi.queue.s0');
    $('h-q-t').textContent = t('help.q', {n: total});
    const box = $('queue'), drawn = motion.track(box); box.textContent = '';
    list.forEach((r, k) => {
      const who = whoAsks(r);
      const access = (r.access && r.access.length) || r.action;
      const c = document.createElement('article'); c.className = 'qcard' + (k === 0 ? ' first' : ''); c.dataset.key = r.n;
      const top = document.createElement('div'); top.className = 'qtop mono';
      const n = document.createElement('span'); n.textContent = 'REQ-' + String(r.n).padStart(3, '0');
      const chip = document.createElement('span');
      chip.className = 'chip ' + (access ? 'warn' : r.first_seen ? 'bad' : 'ok');
      chip.textContent = access ? t('req.asks').replace(/[:：]\s*$/, '') : t(r.first_seen ? 'req.new' : 'req.known');
      const left = document.createElement('span'); left.className = 'qleft'; left.textContent = r.left + ' s';
      top.append(n, chip, left);
      const h = document.createElement('div'); h.className = 'qt';
      const more = r.access && r.access.length;
      h.textContent = !more && r.action ? t('req.title.action', {d: who, g: r.grant}) : t(access ? 'req.title.access' : 'req.title', {d: who});
      const sub = document.createElement('div'); sub.className = 'muted small';
      sub.textContent = more ? r.access.map(f => t('req.' + f)).filter(Boolean).join(', ') : r.action ? r.action : [r.from, keyText(r.identity)].filter(Boolean).join(' · ');
      const bar = document.createElement('div'); bar.className = 'runbar'; bar.setAttribute('aria-hidden', 'true');
      const cells = 24, on = Math.max(0, Math.min(cells, Math.round(r.left / total * cells)));
      for (let j = 0; j < cells; j++) { const i = document.createElement('i'); if (j < on) i.className = r.left <= 10 ? 'on low' : 'on'; bar.append(i); }
      const foot = document.createElement('div'); foot.className = 'qfoot small';
      foot.textContent = t(k === 0 ? 'q.open' : 'q.next');
      c.append(top, h, sub, bar, foot);
      box.append(c);
    });
    drawn();
  }

  // ---- activity: devices connected to this computer, last hour ----
  // Only what this window saw (from when it opened) or can tell from the
  // sessions that are still open (each knows how long it has lasted): a
  // minute before that is drawn as "not recorded", never as zero.
  // Kept per minute, drawn as 30 columns of two minutes each.
  const ACT_MIN = 60, ACT_COLS = 30, ACT_ROWS = 5;
  const act = new Map(); // minute number -> most devices connected in it
  let actFrom = Math.floor(Date.now() / 60000);
  function sampleActivity() {
    if (!S || !S.incoming) return;
    const now = Math.floor(Date.now() / 60000);
    const ss = (S.incoming.sessions || []).concat(S.incoming.service_sessions || []);
    act.set(now, Math.max(act.get(now) || 0, ss.length));
    for (const x of ss) {
      const from = Math.max(now - ACT_MIN + 1, Math.floor((Date.now() - (x.seconds || 0) * 1000) / 60000));
      if (from < actFrom) actFrom = from;
    }
    // Minutes since a still-open session began had at least the sessions
    // that were open then.
    for (let m = now - ACT_MIN + 1; m < now; m++) {
      const n = ss.filter(x => Date.now() - (x.seconds || 0) * 1000 <= (m + 1) * 60000).length;
      if (n) act.set(m, Math.max(act.get(m) || 0, n));
    }
    for (const m of act.keys()) if (m <= now - ACT_MIN) act.delete(m);
  }
  function renderActivity() {
    const box = $('act-chart'); if (!box) return;
    const now = Math.floor(Date.now() / 60000), rows = ACT_ROWS, step = 12, r = 4.6, per = ACT_MIN / ACT_COLS;
    const ns = 'http://www.w3.org/2000/svg';
    const svg = document.createElementNS(ns, 'svg');
    svg.setAttribute('class', 'dm'); svg.setAttribute('viewBox', `0 0 ${ACT_COLS * step} ${rows * step}`);
    svg.setAttribute('role', 'img');
    const hm = m => new Date(m * 60000).toLocaleTimeString(lang === 'zh' ? 'zh-CN' : 'en', {hour: '2-digit', minute: '2-digit'});
    let peak = 0, any = false;
    for (let c = 0; c < ACT_COLS; c++) {
      const m0 = now - ACT_MIN + 1 + c * per, m1 = m0 + per - 1;
      const known = m1 >= actFrom;
      let n = 0; for (let m = m0; m <= m1; m++) n = Math.max(n, act.get(m) || 0);
      peak = Math.max(peak, n); if (n) any = true;
      const g = document.createElementNS(ns, 'g');
      const tip = document.createElementNS(ns, 'title');
      const when = hm(m0) + '–' + hm(m1 + 1);
      tip.textContent = known ? t('act.tip', {t: when, n}) : t('act.nodata', {t: when});
      g.append(tip);
      for (let k = 0; k < rows; k++) {
        const rect = document.createElementNS(ns, 'rect');
        const level = rows - k; // rows from the top: 5 ... 1
        rect.setAttribute('x', c * step + (step - 2 * r) / 2); rect.setAttribute('y', k * step + (step - 2 * r) / 2);
        rect.setAttribute('width', 2 * r); rect.setAttribute('height', 2 * r); rect.setAttribute('rx', 2);
        rect.setAttribute('class', !known ? 'nd' : n >= level ? 'v' + Math.min(n, 4) : 'z');
        g.append(rect);
      }
      svg.append(g);
    }
    const label = t('act.title') + ': ' + (any ? t('act.peak', {n: peak}) : t('act.none'));
    svg.setAttribute('aria-label', label);
    box.textContent = ''; box.append(svg);
    $('act-none').hidden = any;
    $('act-peak').hidden = !any; $('act-peak').textContent = t('act.peak', {n: peak});
    $('act-since').textContent = actFrom > now - ACT_MIN + 1 ? t('act.since', {t: hm(actFrom)}) : '';
  }
  // Allow and Deny answer the request shown; so does Esc (deny). Closing the
  // dialog for any other reason (the request went away) answers nothing.
  $('req-form').addEventListener('submit', ev => { ev.preventDefault(); answer(!!ev.submitter && ev.submitter.value === 'allow'); });
  $('dlg-req').addEventListener('cancel', ev => { ev.preventDefault(); answer(false); });

  // ---- settings ----
  let srvEdited = false;
  function renderSettings(s) {
    if (!srvEdited) {
      for (const r of document.querySelectorAll('input[name=srv]')) r.checked = r.value === s.server.mode;
      $('srv-addr').value = s.server.mode === 'custom' ? s.server.addr : '';
    }
    $('srv-val').textContent = s.server.mode === 'custom' ? s.server.addr : s.server.mode === 'none' ? t('srv.none') : t('srv.official');
    const u = s.unattended || {};
    $('srv-svc').hidden = !(u.installed && u.server_changed);
    $('srv-svc-t').textContent = u.pin_changed ? t('srv.svckey') : t('srv.svc', {s: u.old_server || t('srv.none')});
    $('srv-svc-upd').disabled = !!u.busy;
    for (const b of $('set-lang').children) b.setAttribute('aria-pressed', String(b.dataset.lang === (s.lang || '')));
    for (const b of $('set-theme').children) b.setAttribute('aria-pressed', String(b.dataset.theme === (s.theme || '')));
    $('autostart-box').hidden = !s.autostart.available;
    $('autostart').checked = s.autostart.on;
    $('about').textContent = t('about', {v: s.version, e: s.ui.native ? s.ui.engine : t('browser')});
    renderUpdate(s.update);
    renderTOTP(s);
  }

  // ---- the two-step check of password logins ----
  // On shows a QR code made by the app and turns on only once a code from
  // the phone is right; the secret is in the dialog only while it is open.
  function renderTOTP(s) {
    const st = (s.incoming && s.incoming.totp) || 'off';
    if (!$('dlg-totp').open) $('totp-sw').checked = st !== 'off';
    $('totp-broken').hidden = st !== 'broken';
  }
  function drawQR(c, rows) {
    const n = rows.length, total = n + 8, scale = Math.max(1, Math.floor(246 / total));
    c.width = c.height = total * scale;
    const g = c.getContext('2d');
    g.fillStyle = '#fff'; g.fillRect(0, 0, c.width, c.height);
    g.fillStyle = '#000';
    for (let y = 0; y < n; y++) for (let x = 0; x < n; x++) if (rows[y][x] === '1') g.fillRect((x + 4) * scale, (y + 4) * scale, scale, scale);
  }
  $('totp-sw').addEventListener('change', async ev => {
    if (!ev.target.checked) {
      // Asked first: it removes the protection, and the key in the app.
      ev.target.checked = true;
      const d = $('dlg-totpoff'); d.returnValue = ''; d.showModal();
      return;
    }
    ev.target.checked = false; // on once a code from the app is right
    try {
      const s = await api('totp/start');
      drawQR($('totp-qr'), s.qr);
      $('totp-secret').textContent = s.secret;
      $('totp-code').value = ''; $('totp-err').textContent = '';
      $('dlg-totp').returnValue = '';
      $('dlg-totp').showModal(); $('totp-code').focus();
    } catch (e) { snack(errText(e)); }
  });
  $('dlg-totpoff').addEventListener('close', async () => {
    if ($('dlg-totpoff').returnValue !== 'ok') return;
    try { await api('totp/off'); $('totp-sw').checked = false; snack(t('totp.offd')); } catch (e) { snack(errText(e)); }
  });
  $('totp-cancel').addEventListener('click', () => $('dlg-totp').close('cancel'));
  $('totp-form').addEventListener('submit', async ev => {
    ev.preventDefault();
    const code = $('totp-code').value.replace(/[\s-]/g, '');
    if (!/^[0-9]{6}$/.test(code)) { $('totp-err').textContent = t('totp.bad'); $('totp-code').focus(); return; }
    $('totp-ok').disabled = true;
    try { await api('totp/confirm', {code}); $('dlg-totp').close('ok'); snack(t('totp.ond')); }
    catch (e) { $('totp-err').textContent = errText(e); $('totp-code').select(); }
    finally { $('totp-ok').disabled = false; }
  });
  $('dlg-totp').addEventListener('close', () => {
    // The secret leaves the page with the dialog.
    const c = $('totp-qr'); c.getContext('2d').clearRect(0, 0, c.width, c.height);
    $('totp-secret').textContent = ''; $('totp-code').value = '';
    if ($('dlg-totp').returnValue !== 'ok') api('totp/cancel').catch(() => {});
    if (S) renderTOTP(S);
  });

  // ---- updates ----
  let svcDismissed = false; // the service notice, put away for this run
  const isRelease = v => /^v\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$/.test(v || '');
  function renderUpdate(u) {
    if (!u) return;
    const when = u.checked ? new Date(u.checked).toLocaleString(lang === 'zh' ? 'zh-CN' : 'en', {dateStyle: 'medium', timeStyle: 'short'}) : '';
    let st;
    if (u.managed) st = t('upd.managed', {e: 'REMOHOP_NO_UPDATE_CHECK'});
    else if (u.checking) st = t('upd.checking');
    else if (!isRelease(u.current)) st = t('upd.dev', {v: u.current});
    else if (u.error) st = t('upd.fail');
    else if (!u.checked) st = t('upd.never');
    else if (u.ready) st = t('upd.ready', {v: u.ready});
    else if (u.auto_error && u.available) st = t('upd.autofail', {v: u.latest, m: u.auto_error});
    else st = u.available ? t('upd.avail', {v: u.latest, t: when}) : t('upd.latest', {v: u.current, t: when});
    $('upd-status').textContent = st;
    $('upd-auto').checked = u.auto && !u.managed; $('upd-auto').disabled = u.managed;
    $('upd-now').disabled = u.checking;
    const m = u.method || {kind: 'download'};
    // Install updates automatically: off where this copy cannot replace
    // itself, and its ⓘ says why and what to do instead.
    $('upd-ai').checked = !!u.auto_install; $('upd-ai').disabled = !!u.auto_block;
    $('upd-ai-row').classList.toggle('off', !!u.auto_block);
    const block = u.auto_block === 'package' ? (m.command ? 'cmd' : m.kind === 'nix' || m.kind === 'store' ? m.kind : 'package') : u.auto_block;
    $('upd-ai-why').textContent = block ? t('upd.ai.' + block, {e: 'REMOHOP_NO_UPDATE_CHECK', c: m.command || ''}) : t('upd.ai.help');
    // The new version says once that it is the new version.
    if (u.updated && !document.hidden && !renderUpdate.told) {
      renderUpdate.told = true;
      snack(t('upd.done', {v: u.updated}));
      api('update/seen').catch(() => {});
    }
    // After an upgrade, the Windows service may still run its older copy.
    // "?" is a service that runs but does not answer this app.
    const svc = S && S.unattended && S.unattended.outdated && !u.available && !svcDismissed ? S.unattended.outdated : '';
    const show = (u.available && !u.skipped) || !!svc;
    $('upd').hidden = !show || view.startsWith('host:');
    if (!show) return;
    $('upd-svc').hidden = !svc;
    $('upd-svc').disabled = !!(S.unattended && S.unattended.busy);
    $('upd-svc').title = S.unattended && S.unattended.needs_admin ? t('un.admin') : '';
    if (svc) {
      $('upd-title').textContent = svcOutdatedText(svc); $('upd-how').textContent = '';
      for (const id of ['upd-cmd', 'upd-copy', 'upd-install', 'upd-always', 'upd-get', 'upd-notes']) $(id).hidden = true;
      $('upd-skip').disabled = false;
      return;
    }
    $('upd-notes').hidden = false;
    $('upd-title').textContent = t('upd.title', {v: u.latest});
    const how = m.command ? 'cmd' : (m.kind === 'package' || m.kind === 'nix' || m.kind === 'store') ? m.kind : u.can_install ? 'install' : 'download';
    const ready = u.ready && u.ready === u.latest;
    if (u.stage) $('upd-how').textContent = t('upd.st.' + u.stage, {p: u.percent >= 0 ? u.percent + '%' : ''});
    else if (u.install_error) $('upd-how').textContent = t('upd.failed', {m: u.install_error});
    else if (ready) $('upd-how').textContent = t('upd.how.ready');
    else $('upd-how').textContent = t('upd.how.' + how, {c: u.current});
    $('upd-cmd').hidden = $('upd-copy').hidden = !m.command;
    $('upd-cmd').textContent = m.command || '';
    $('upd-install').hidden = !u.can_install;
    $('upd-install').disabled = !!u.stage;
    $('upd-install').textContent = t(ready ? 'upd.restart' : 'upd.install');
    // Where the user meets an update, they can also have the next ones
    // installed by themselves.
    $('upd-always').hidden = !u.can_install || !!u.auto_install || !!u.auto_block || !!u.stage;
    $('upd-get').hidden = how !== 'download' && how !== 'install';
    $('upd-get').className = u.can_install ? 'btn sm text' : 'btn sm';
    $('upd-skip').disabled = !!u.stage;
  }
  document.addEventListener('visibilitychange', () => { if (S && S.update) renderUpdate(S.update); });
  // With unattended access on, the report can also have the service's
  // log: a dialog asks (on Windows reading it asks for an administrator).
  async function exportDiag(service) {
    $('diag-export').disabled = true;
    try { const r = await api('diagnostics/export', {service}); snack(t('diag.saved', {p: r.path})); }
    catch (e) { snack(errText(e)); } finally { $('diag-export').disabled = false; }
  }
  $('diag-export').addEventListener('click', () => {
    if (!(S && S.unattended && S.unattended.installed)) { exportDiag(false); return; }
    $('diag-svc').checked = true;
    $('diag-svc-l').title = S.unattended.needs_admin ? t('un.admin') : '';
    $('dlg-diag').returnValue = '';
    $('dlg-diag').showModal();
  });
  $('dlg-diag').addEventListener('close', () => { if ($('dlg-diag').returnValue === 'ok') exportDiag($('diag-svc').checked); });
  for (const b of document.querySelectorAll('[data-page]')) b.addEventListener('click', () => api('open-page', {target: b.dataset.page, lang}).catch(e => snack(errText(e))));
  $('upd-auto').addEventListener('change', ev => api('update/auto', {on: ev.target.checked}).catch(e => snack(errText(e))));
  $('upd-ai').addEventListener('change', ev => api('update/auto-install', {on: ev.target.checked}).catch(e => { ev.target.checked = !ev.target.checked; snack(errText(e)); }));
  $('upd-always').addEventListener('click', () => api('update/auto-install', {on: true}).catch(e => snack(errText(e))));
  $('un-cad').addEventListener('click', () => api('unattended/sas').then(() => snack(t('un.cad.ok'))).catch(e => snack(errText(e))));
  for (const id of ['upd-svc', 'un-upd', 'srv-svc-upd', 'in-svcupd']) $(id).addEventListener('click', () => {
    // Only the server to change: say that, not "this version".
    const srv = S && S.unattended && S.unattended.server_changed && !S.unattended.outdated;
    api('update/service').then(() => snack(t(srv ? 'un.srv.ok' : 'upd.svc.ok'))).catch(e => snack(errText(e)));
  });
  $('upd-now').addEventListener('click', () => api('update/check').catch(e => snack(errText(e))));
  $('upd-install').addEventListener('click', () => api('update/install').catch(e => snack(errText(e))));
  $('upd-get').addEventListener('click', () => api('update/open', {target: 'download', lang}).catch(e => snack(errText(e))));
  $('upd-notes').addEventListener('click', () => api('update/open', {target: 'notes', lang}).catch(e => snack(errText(e))));
  $('upd-skip').addEventListener('click', () => {
    if (!S.update.available && S.unattended && S.unattended.outdated) { svcDismissed = true; renderUpdate(S.update); return; }
    api('update/skip', {version: S.update.latest}).catch(e => snack(errText(e)));
  });
  for (const el of document.querySelectorAll('input[name=srv], #srv-addr')) el.addEventListener('input', () => { srvEdited = true; });
  $('srv-addr').addEventListener('focus', () => { document.querySelector('input[name=srv][value=custom]').checked = true; srvEdited = true; });
  $('in-fix').addEventListener('click', () => {
    show('settings'); setTab('sp-conn');
    $('srv-panel').hidden = false; $('srv-row').setAttribute('aria-expanded', 'true');
    const custom = document.querySelector('input[name=srv][value=custom]');
    (custom && custom.checked ? $('srv-addr') : $('srv-row')).focus();
  });
  $('srv-row').addEventListener('click', () => {
    const open = $('srv-panel').hidden;
    $('srv-panel').hidden = !open; $('srv-row').setAttribute('aria-expanded', String(open));
  });
  $('srv-save').addEventListener('click', async () => {
    $('srv-err').textContent = '';
    try { await api('server', {mode: document.querySelector('input[name=srv]:checked').value, addr: $('srv-addr').value}); srvEdited = false; snack(t('saved')); $('srv-panel').hidden = true; $('srv-row').setAttribute('aria-expanded', 'false'); }
    catch (e) { $('srv-err').textContent = errText(e); }
  });
  $('set-lang').addEventListener('click', ev => { const b = ev.target.closest('button'); if (b) api('lang', {lang: b.dataset.lang}).catch(e => snack(errText(e))); });
  $('set-theme').addEventListener('click', ev => { const b = ev.target.closest('button'); if (b) api('theme', {theme: b.dataset.theme}).catch(e => snack(errText(e))); });
  $('autostart').addEventListener('change', ev => api('autostart', {on: ev.target.checked}).catch(e => snack(errText(e))));

  // ---- show password ----
  // Each password field has an eye button to show what was typed.
  function addEye(input) {
    const wrap = document.createElement('span'); wrap.className = 'pwwrap';
    input.parentNode.insertBefore(wrap, input); wrap.append(input);
    const b = document.createElement('button'); b.type = 'button'; b.className = 'icon-btn pweye';
    const set = shown => {
      input.type = shown ? 'text' : 'password';
      b.textContent = ''; b.append(icon(shown ? 'i-eye-off' : 'i-eye'));
      b.setAttribute('aria-pressed', String(shown));
      b.setAttribute('aria-label', t(shown ? 'pw.hide' : 'pw.show')); b.title = t(shown ? 'pw.hide' : 'pw.show');
    };
    b.addEventListener('click', () => { set(input.type === 'password'); input.focus(); });
    wrap.append(b); set(false);
    return set;
  }
  const eyes = [...document.querySelectorAll('input[type=password]')].map(addEye);
  // A dialog that closes leaves no password shown.
  for (const d of document.querySelectorAll('dialog')) d.addEventListener('close', () => eyes.forEach(set => set(false)));

  // ---- start ----
  async function start() {
    applyLang('');
    try {
      const r = await fetch(base + 'api/hello', {method: 'POST', headers: {'Content-Type': 'application/json'}, body: '{}'});
      const j = await r.json(); csrf = j.csrf; render(j.state);
    } catch (e) { snack(t('err.offline')); setTimeout(start, 2000); return; }
    const es = new EventSource(base + 'api/events');
    es.onmessage = ev => { let s; try { s = JSON.parse(ev.data); } catch (e) { return; } render(s); };
    loadPeers(false);
  }
  start();
})();
