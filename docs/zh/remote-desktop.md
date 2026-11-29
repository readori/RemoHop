# 屏幕与远程桌面

[English](../en/remote-desktop.md)

远程命令的格式都是 `remohop <ID> <command>`。本页的例子用 `dev` 作为别名，它来自 `remohop <ID> pair --name dev`（见[快速开始](quick-start.md)）。每个命令的完整语法用 `remohop help <command>` 查看。

截取整个显示器或其中一块区域：

```bash
remohop dev screenshot -o /tmp/screen.png
remohop dev screenshot --max-width 1280 --format jpeg --json
remohop dev screenshot -R 0,0,800,600 -o /tmp/corner.png
```

在浏览器标签页中查看并控制远程屏幕：

```bash
remohop dev desktop
remohop dev desktop --max-height 1080 --fps 30
remohop dev desktop --codec h264 --record meeting.mp4
remohop dev desktop --codec hevc --10bit
remohop dev desktop --audio --display all
remohop dev desktop --bench --bench-duration 20s
remohop dev desktop --transport stream
```

- **编码。** 页面先通过 WebCodecs 询问浏览器能解码哪些编码，被控机在其中挑选自己能编码的最佳一种：被控机有 GPU AV1 编码器时用 AV1；其次，有 GPU HEVC 编码器（NVENC、Quick Sync、VAAPI、AMF、VideoToolbox）时用 HEVC（H.265），同样码率下比 H.264 更清晰；否则用低延迟的 H.264，能硬件编码就硬件编码，不能则用 libx264。在只有 CPU 的主机上，H.264 的延迟约为软件 AV1 的一半或更低，libx265 在 1080p 下还要更慢（见“性能数据”），所以软件 AV1 和 HEVC 只用于什么别的都解码不了的浏览器。`--codec av1`、`--codec hevc` 或 `--codec h264` 强制使用某种编码，`--encoder` 强制使用某个 ffmpeg 编码器。HEVC 需要被控机上的 ffmpeg 为 6.1 或更新版本（它通过增强型 FLV 传输），还需要能解码它的浏览器，而大多数浏览器只有在有硬件 HEVC 解码器时才能解码（Safari 和 macOS 应用可以；Chrome 和 Edge 在电脑有硬件解码器时可以，近几年的大多数 Windows 电脑和 Mac 都有）；无头 Chromium 不能。不认识 HEVC 的旧版客户端和被控机之间、以及它们与新版之间，照旧使用 AV1 和 H.264。手机应用自己的屏幕共享仍然只用 H.264。
- **10 位色彩。** 画质菜单里的“10 位色彩”（命令行用 `--10bit`）请求每个采样 10 位而不是 8 位，能消除渐变中的色带（深色壁纸、照片、阴影）。它默认关闭，选择记在本设备上；只有被控机的编码器有 10 位模式、且浏览器能解码时才可选：上面那些 GPU 编码器输出的 HEVC Main 10 或 10 位 AV1，或者本来就在用的 libx265 和 SVT-AV1（H.264 不支持）。色彩仍是 SDR BT.709，和 8 位时完全一样：这不是 HDR。10 位画面由 CPU 从采集到的屏幕转换而来，所以在 Windows 上 10 位会话不走零拷贝的 GPU 路径，分辨率高时会多占 CPU；macOS 被控机采集的是 8 位 4:2:0（共享采集），在那里 10 位只能去掉编码器自己带来的色带。统计信息会在编码名称旁显示“10-bit”。已在 Linux 上用 libx265 和 SVT-AV1 验证，并在无头 Chromium 中验证了 10 位 AV1（颜色与屏幕相差不超过 2 级）；GPU 编码器的 10 位模式尚未测试。
- **浏览器解码不了时。** 浏览器可能声称能解码某种编码，实际却失败（硬件解码器拒绝某个分辨率或配置）。这时页面会请被控机换一种编码，而不是显示黑屏：10 位视频先退回 8 位；否则被控机在本次会话剩余时间里不再使用这种编码，改用浏览器能解码的下一种并重启编码器。之后页面才会请求更小的分辨率，全都不行时才提示无法解码。旧版被控机不能换编码，页面会像以前一样直接请求更小的分辨率。
- **关键帧。** 查看端需要关键帧时（解码器启动或恢复，或被控机在慢速链路上丢了帧），被控机让正在运行的编码器直接出一个关键帧，而不是另起一个编码器：ffmpeg 的 `zmq` 滤镜通过私有临时目录里的 Unix 套接字接收请求，下一帧即编码为关键帧。在 Linux 上用 libx264 实测（请求随机落在帧周期内，命令 `REMOHOP_KEYFRAME_REPORT=1 go test ./internal/svc/desktop -run TestKeyframeReportXvfb -v`），从请求到收到关键帧的等待：30 fps 时由中位数 120 ms（p95 143 ms）降到 19 ms（p95 34 ms），60 fps 时由 89 ms（95 ms）降到 11 ms（19 ms），编码器 CPU 占用没有增加；紧接着的第二次请求最多等半秒，而不是重启编码器时的两秒间隔。这需要带 `zmq` 滤镜的 ffmpeg（`ffmpeg -hide_banner -filters | grep zmq`；它依赖 libzmq，Ubuntu 的 ffmpeg 自带）。没有该滤镜、编码器忽略强制关键帧（实测 ffmpeg 6.1 下的 SVT-AV1 1.7；Media Foundation 和 AMF 可能也是），或在被控机上设置了 `REMOHOP_FORCE_KEYFRAMES=0` 时，关键帧仍像以前一样靠重启编码器获得。更改分辨率、帧率、码率或显示器始终会重启编码器。目前只验证了 libx264 和 libaom（Linux）；GPU 编码器、macOS 和 Windows 尚未测试。
- **实时视频。** 在丢包的链路上，视频改用带纠错的 QUIC 数据报传输，丢一个包不会卡住后面的帧；见[实时模式](#实时模式)。
- **局域网。** 查看端和被控机在同一局域网时（私有地址，或往返时延不超过 3 ms，且几乎不丢包），被控机允许码率高得多：每像素每帧 0.3 比特，1080p60 约 37 Mbit/s，最高 150 Mbit/s，是其他快速路径的两倍半。文字从第一帧起就清晰，静止的屏幕一直保持清晰，所用码率并不比以前多。链路承载不了时，被控机照旧降低码率。

  <details><summary>测量方法，以及局域网上的其他变化</summary>

  屏幕先显示 3 秒文字，滚动 2 秒，再静止 4 秒，1920x1080、60 fps、libx264；每一帧都解码后与屏幕比较（`REMOHOP_SHARP_REPORT=/tmp/sharp go test ./internal/svc/desktop -run TestSharpnessReportXvfb -v`）。数值为亮度 PSNR，越高越清晰；高于约 50 dB 时文字看起来和屏幕一样：

  | 路径 | 目标码率 | 第一帧 | 0.5 秒后 | 静止屏幕上的最低值 | 静止时的视频码率 |
  |---|---|---|---|---|---|
  | 互联网 | 7.5 Mbit/s | 26 dB | 41 dB | 34 dB | 4.4 Mbit/s |
  | 快速路径（以前局域网也是这一档） | 14.9 Mbit/s | 35 dB | 53 dB | 40 dB | 6.5 Mbit/s |
  | 局域网 | 37.3 Mbit/s | 47 dB | 60 dB | 60 dB | 1.1 Mbit/s |

  最低值来自编码器每 2 秒自己插入的关键帧，每一个都会让静止的屏幕模糊一下。在局域网上 libx264 改为每 10 秒一个，和 GPU 编码器一直以来一样（需要关键帧的查看端会主动请求）。链路拥塞过后，码率每 5 秒回升一次，而不是每 15 秒。互联网和其他快速路径不变。
  </details>
- **编码器没有输出时。** 采集或编码器可能启动后什么也不输出（在 Windows 上，桌面复制要等屏幕有变化才给第一帧，或者显示器已关闭）。重启后的新编码器卡住时，被控端最多等 8 秒就放弃它，期间旧编码器继续出画面；然后先停掉旧编码器再重启，回到上次能出画面的设置，再逐一尝试：用 CPU 代替 GPU 处理链、用 GDI 采集代替桌面复制（Windows）、不用按需关键帧、把指针画进视频、换下一个编码器，并在“统计”里说明换成了什么。只有全部失败才结束会话，错误信息会列出试过的办法（见[故障排查](../troubleshooting.md#ffmpeg-and-encoders)，英文）。
- **查看器。** 页面上有按钮可以发送浏览器自己会拦截的组合键（Ctrl+Alt+Del、Alt+Tab、Windows 键），还可以输入任意 Unicode 文本、切换画质预设（原始分辨率，或最高 2160p 到 480p）、选择帧率、切换显示器、锁定远程屏幕、传输剪贴板、上传文件、音频和录制。帧率可选“自动”、30、60、90、120 或 144 fps；“自动”在显示器刷新率达到 90 Hz 及以上时按刷新率请求（最高 120），否则用 60，选择立即生效并记在本设备上。**统计**按钮会在画面上叠加分辨率、编码格式（AV1、HEVC 或 H.264，以及是否 10 位）和编码器（GPU 或 CPU）、码率、延迟和往返时间、被控端帧率、被控端采集和编码一帧各用多少时间，以及被控端丢帧和本端跳过的帧数（累计和近 10 秒）。
- **鼠标指针。** 页面自己绘制远程鼠标指针，作为画面上的光标，因此它按本机鼠标自身的速率跟手移动，而不是随下一帧视频才到达。被控机在视频中不画指针，而是在指针形状变化时发送形状（带热点的图像，只发送一次，之后用 ID 指代），在位置或显隐变化时发送位置和显隐；页面按画面在屏幕上的大小缩放形状，在高像素密度屏幕上也保持清晰。当被控机上的程序自己移动了指针、鼠标在画面之外、或者会话是只读的时候，页面还会在被控机报告的位置画出指针；它从不移动你自己的指针。远程程序隐藏的指针（游戏、视频播放器）在画面上也会隐藏。Windows 被控机（GetCursorInfo；会反色屏幕的单色指针，例如文本输入的 I 形光标，画成带白色轮廓的黑色）、Linux X11 被控机（XFixes）和 macOS 被控机（位置来自 Quartz 事件，形状来自 NSCursor 的当前系统指针并按显示器的 Retina 缩放比例生成，采集时关闭 AVFoundation 的 `capture_cursor`；需要屏幕录制权限，采集本来就需要它）支持这一功能。macOS 没有公开的方法判断程序是否隐藏了指针，所以在 Mac 上被游戏隐藏的指针可能仍会画出来；这时请改用鼠标锁定。同一台 Mac 的两个查看端共用一个采集：只要其中一个需要视频里有指针（旧版查看端、录制中），两者的视频里都会有指针，另一个页面则隐藏自己画的指针。macOS 部分在 Linux 上编译并做了单元测试，尚未在真实 Mac 上运行。桌面应用的“桌面”标签页和浏览器客户端（`remohop web`）也以同样方式绘制指针。Windows 服务的控制台采集（登录和锁屏界面、UAC 提示）以及旧版被控机仍把指针画在视频里；被控机读不到指针时（两秒后回退）以及录制期间的视频也是如此。Windows 部分在 Linux 上交叉编译并做了单元测试，尚未在真实 Windows 机器上运行；那里的指针图像大小与 Windows 按指针大小设置和显示缩放生成的一致。
- **鼠标锁定。** 用于游戏和 3D 程序：**Lock mouse**（或 Ctrl+Alt+Shift+M，页面自己处理、不传给远程机器）用浏览器的 Pointer Lock 把鼠标锁定在画面上，发送鼠标的移动量而不是位置；按 Esc 或再按一次快捷键解除。浏览器支持时（Chromium 的 `unadjustedMovement`），页面请求原始移动量，这样本机的指针加速（尤其是 macOS 的）不会叠加到被控机的加速上。远程程序隐藏指针时页面会建议锁定；打开 **Auto lock** 后，在画面上的下一次点击会锁定鼠标（这次点击不会传给远程）。被控机像真实鼠标一样注入相对移动：Windows 上用不带绝对坐标的 SendInput（Windows 会应用其指针速度设置；读取原始输入的游戏收到的就是发送的移动量），X11 上用 XTEST 相对移动，macOS 上用带增量字段的 Quartz 事件（未在 Mac 上验证）。相对移动与其他输入一样：需要被控机的 `input` 功能，只读会话中会被拒绝。桌面应用的“桌面”标签页和 `remohop web` 也有同样的“锁定鼠标”和“自动锁定”按钮及快捷键（触摸屏上不显示）；在那里，网关只在会话不是只读时才转发相对移动。
- **录制。** `--record FILE.mp4`（或页面上的录制按钮）把收到的视频流写成本机上的分片 MP4，不重新编码。
- **音频。** `--audio`（或页面上的“Audio”按钮；“Mute”只静音、不停止传输）转发被控机正在播放的声音：被控机用 ffmpeg 采集系统输出，编码为 Opus（libopus，低延迟模式，20 ms 帧，96 kbit/s），在视频旁边的独立流上发送，所以视频帧晚到不会拖慢声音。页面用 WebCodecs 解码，通过 Web Audio 配合抖动缓冲播放，每个包按其采集时间和视频自身的延迟来安排播放，使画面与声音保持同步。音频默认关闭、需要主动请求；它属于被控机的 `screen` 功能（`screen` 关闭的主机不提供音频），也可以在被控机上用 `REMOHOP_DESKTOP_AUDIO=off` 单独关闭；只会采集机器的输出，绝不采集麦克风。被控机无法采集时，`--audio` 会停止并说明原因和需要安装什么，页面上的按钮也会显示同样的信息。桌面应用的“桌面”标签页和 `remohop web` 也有同样的“声音”和“静音”按钮；没有 WebCodecs 音频解码器的网页引擎会直接提示（桌面应用在 Linux 上使用的 WebKitGTK 可能没有）。被控机的要求：

  | 被控机 | 如何采集输出 |
  |---|---|
  | Linux | 运行 `remohop` 的进程能连上 PulseAudio，或带 `pipewire-pulse` 的 PipeWire（录制默认输出的 monitor），且 ffmpeg 带 libpulse 与 libopus。已在 PulseAudio null sink 上测试。 |
  | Windows | 无需安装任何东西，也不需要“立体声混音”：`remohop` 自己用 WASAPI loopback 录制默认输出，再把声音通过管道交给 ffmpeg（需带 libopus）。没有声音播放时发送静音，流不会中断；默认输出改变（插上耳机、选了别的设备）或有应用以独占模式占用设备时，会自动重新打开新的默认输出，期间发送静音。只有 WASAPI 失败时才尝试 DirectShow 回环设备（`virtual-audio-capturer` 或已启用的“立体声混音”）。声音处理部分已在 Linux 上做单元测试；WASAPI 调用本身尚未在真实 Windows 机器上运行过，无人值守服务（会话 0）中的采集也未验证。 |
  | macOS | macOS 无法录制自身的输出：需安装 BlackHole 之类的回环驱动，在“音频 MIDI 设置”中创建包含扬声器和 BlackHole 的“多输出设备”并设为输出，还要给 `remohop` 麦克风权限。没有这类设备时 `--audio` 会如实说明；绝不会自动选用麦克风。未在真实 Mac 上验证。 |

  被控机上的 `REMOHOP_DESKTOP_AUDIO_SOURCE` 可指定其他音源（PulseAudio 源、DirectShow 设备、AVFoundation 设备名或序号）。
- **显示器。** 页面的显示器菜单可在会话进行中切换：单个显示器，或**全部显示器**（整个虚拟桌面合成一幅画面，显示器大小和位置不同也可以，空隙为黑色）。指针输入会映射到当前显示的区域。`--display all` 或 `--display N` 指定起始画面；命令会列出被控机的显示器。Linux 上“全部显示器”就是整个 X11 根窗口；Windows 上是用 GDI 采集虚拟桌面的外接矩形（Desktop Duplication 一次只处理一个显示器，所以这个视图更耗 CPU；未在多显示器的 Windows 机器上验证）。macOS 没有“全部显示器”：AVFoundation 一次只采集一个显示器，被控机会如实报告而不是假装提供。
- **文件。** 把文件从文件管理器拖到页面上，或用页面的 Upload 按钮，即可复制到被控机用户的下载目录（`--upload-dir DIR` 可指定被控机上的其他目录），每个文件有一行进度。它走被控机的文件服务，因此需要 `file` 功能；绝不覆盖（已存在的名字会加 ` (1)`）；只读会话中会被拒绝。限制：只支持文件（不支持文件夹，请先压缩）；不支持文件的复制粘贴。页面把 Ctrl+V 交给远程机器，远程剪贴板只能承载文本和图片、没有文件列表，而浏览器只通过粘贴事件暴露粘贴的文件，这个事件会被远程键盘捕获取消。请先拖放或上传，再在远程的文件管理器中粘贴文件路径。
- **性能数据。** `remohop <ID> desktop --bench`（可加 `--bench-duration 20s`、`--audio`、`--json`）不开浏览器，直接打开一个会话，报告帧率、视频码率和采集到接收的延迟（被控机时钟到到达时刻，使用会话的时钟偏移估计），以及被控机自身的流水线延迟（被控机的 ffmpeg 为 6.1 或更新时，分为采集（到编码器之前）和编码两部分）和丢帧。在一个 Linux 容器中的实测（4 vCPU，ffmpeg 6.1.1，Xvfb 1280x720 且画面持续变化，两端之间是回环 QUIC，命令 `REMOHOP_BENCH_REPORT=1 go test ./internal/svc/desktop -run TestBenchReportXvfb -v`）：

  | 流 | 帧率 | 视频码率 | 采集到接收（均值，p95） |
  |---|---|---|---|
  | H.264 libx264，60 fps | 60.0 | 2.4 Mbit/s | 5.9 ms，8.5 ms |
  | H.264 libx264，30 fps | 30.0 | 1.5 Mbit/s | 6.7 ms，9.0 ms |
  | AV1 SVT-AV1（软件），30 fps | 30.0 | 1.7 Mbit/s | 70.0 ms，72.1 ms |
  | AV1 SVT-AV1（软件），10 位，30 fps | 30.0 | 3.4 Mbit/s | 75.2 ms，84.1 ms |
  | HEVC libx265，30 fps | 29.9 | 3.2 Mbit/s | 57.3 ms，133.2 ms |
  | HEVC libx265，10 位，30 fps | 29.4 | 3.1 Mbit/s | 134.9 ms，193.0 ms |
  | HEVC libx265，60 fps | 31.4 | 3.1 Mbit/s | 100.4 ms，180.9 ms |

  HEVC 和 10 位的几行是之后在同一容器中测得的，当时还有其他任务共用 CPU（同一时间 libx264 在 30 fps 下为 14.9 ms，p95 25.0）；libx265 对此很敏感：在空闲时 720p30 为 25 ms（p95 32 ms），1080p30 为 141 ms，而同条件下 libx264 为 25 ms、SVT-AV1 为 87 ms。它在 4 核上跟不上 720p 的 60 fps，被控机会降低帧率。因此软件 HEVC 的优先级排在 libx264 和 SVT-AV1 之后；HEVC 主要面向 GPU 编码器，而这里没有 GPU。

  这些数字止于帧到达查看器进程的时刻，而 x11grab 在抓取时才给帧打时间戳，比屏幕变化最多晚一个帧周期。从屏幕变化到画面出现的真实数字在无头 Chromium 157 中测得（H.264，800x300，30 fps；测试让远程屏幕上的一块区域闪烁，页面里的 `requestAnimationFrame` 循环记录画布何时显示出来，所以包含最多 33 ms 的抓取等待和最多 16 ms 的检测误差）：40 次闪烁的中位数 31 ms，p95 为 47 ms（`go test ./internal/svc/desktop -run TestViewerPageXvfb -v`）。96 kbit/s 的音频每秒增加 50 个包；它的采集时间是根据包的到达时间估计的（被控机假定采集加编码流水线为 37 ms），所以采集到接收均值 47 ms 主要就是这个假设，并非独立测量。真实链路还要加上自己的往返时间，GPU 编码器会改变编码部分的数字。

查看器只监听 `127.0.0.1`，地址中带有随机路径，按 Ctrl-C 结束。被控机需要带 H.264、HEVC 或 AV1 编码器的 ffmpeg（见 [屏幕共享与 ffmpeg](#屏幕共享与-ffmpeg) 和 [troubleshooting.md](../troubleshooting.md#ffmpeg-and-encoders)）。

macOS 被控端采集需要“屏幕录制”权限，输入需要“辅助功能”权限。macOS 同一时间只把屏幕交给一个采集进程，所以一台 macOS 被控端的所有会话共用一路采集；如果共享采集在某台 Mac 上工作不正常，可在被控端设置 `REMOHOP_MAC_DIRECT_CAPTURE=1` 关闭它（每个会话各自采集）。

## 实时模式

在会话的可靠流上，一个丢失的包会把后面所有视频帧都挡住，直到 QUIC 把它重发过来，这要一个往返甚至更久。在 Wi-Fi、手机网络或很长的路径上，即使带宽还有富余，画面也会因此卡顿。实时模式改为把视频帧作为 QUIC 数据报（RFC 9221）在同一个会话里发送：和其他内容一样加密、认证，但从不重发，帧与帧之间也不会互相阻塞。其余内容仍走流：视频参数、输入、鼠标指针、统计信息、关键帧请求，以及音频（它有自己的流）。

- **何时使用。** 实时模式默认开启（`auto`），适用于所有 UDP 路径：局域网、直连、打洞、路由器端口映射和中继（中继原样转发会话的 UDP 包，数据报也在其中）。经 websocket 桥接时数据报实际跑在 TCP 上，没有任何好处，`auto` 会继续用流。`--transport realtime` 只要会话支持数据报就使用，`--transport stream` 则从不使用。画质菜单里的**实时视频**（自动、开、关）在页面、桌面应用的“桌面”标签页和 `remohop web` 中起同样作用，会立即切换正在进行的会话，并记在本设备上；会话开始时 `--transport` 优先于它。在被控机上设置 `REMOHOP_DESKTOP_TRANSPORT=stream` 可让它的所有会话都用流。**统计**会显示传输方式、查看端测得的丢包率、附加的冗余，以及恢复和丢失的帧数。
- **原理。** 被控机把每一帧切成正好装进一个数据报的分片（大小由 QUIC 给出，随它探测到的路径 MTU 增大），并加上 Reed-Solomon 冗余：每组最多 32 个分片，组内任意 32 个分片即可恢复该组。查看端每秒报告两次收到了多少分片，被控机据此设定冗余：让一组分片的丢失概率约为千分之一（关键帧为万分之一），从干净链路上数据量的 10% 到丢包链路上的 50%（只有一个分片的帧总是附带一个冗余分片）。不同组的分片交错发送，连续丢包会分散到各组。无法恢复的帧被丢弃：查看端继续显示它之前的画面，丢弃它之后直到下一个关键帧的帧，并立即请求关键帧，由正在运行的编码器直接给出（见“关键帧”）；途中丢失的帧随下一帧一起确认，被控机的流量控制不会一直等它们；如果因为什么都收不到（链路中断）而确认停止，被控机在一秒后把这些帧视为丢失，从关键帧重新开始。
- **发送节奏。** 数据报发得多快由 QUIC 的拥塞控制决定，和流一样。被控机按不超过 QUIC 拥塞窗口每个往返的速率发送分片，让发不出去的帧留在自己还能丢弃的地方：帧在那里排队达半秒时降低码率，就像确认迟迟不来时一样；排队达到流量控制窗口（300 ms 或更长）时丢帧。在此范围内，普通大小的帧立即发出，关键帧则分散到大半个帧周期内发送。
- **自动回退。** 使用 `auto` 时，如果被控机在发送而 3 秒内一个数据报都没收到，或者 5 秒内超过四分之一的帧丢失，查看端会自动改回流；路径上的数据报装不下 256 字节或发送失败时，被控机也会改回流。大于 4 MB 的帧走流。
- **兼容性。** 查看端在打开会话时提出使用实时模式，被控机回复是否采用；不支持它的旧版被控机或查看端照旧用流，与新版之间也是如此。手机应用的屏幕共享（被控模式）同样支持。
- **限制。** 双方都限制对方能让自己占用多少内存：一帧最多 4 MB，一个分片最多 1500 字节，一组最多 32 个数据分片和 32 个冗余分片；查看端最多同时重组 48 帧（24 MB），最多保留 64 个等待前一帧的完整帧（24 MB）。被控机不读取查看端发来的数据报。
- **性能数据。** 在一台 Linux 机器（4 vCPU）上通过回环 QUIC 实测，双向模拟往返时延和随机丢包（命令 `REMOHOP_REALTIME_REPORT=1 go test ./internal/svc/desktop -run TestRealtimeReport -v`），使用合成的 60 fps H.264 视频源，帧大小随被控机设定的码率变化（和编码器一样；不丢包时为 3 Mbit/s），查看端立即处理每一帧；每行测 10 秒。帧间隔和卡顿时间（帧间隔超过 50 ms 的总和，按每 10 秒计）在帧到达查看端处测量；延迟为从采集到到达。

  | 往返，丢包 | 传输方式 | fps | 视频 | 帧间隔 p50 / p95 | 每 10 秒卡顿 | 延迟 p50 / p95 |
  |---|---|---|---|---|---|---|
  | 20 ms，0% | 流 | 60.0 | 3.0 Mbit/s | 16.6 / 17.7 ms | 0 ms | 11.6 / 12.5 ms |
  | | 实时 | 59.9 | 3.0 Mbit/s | 16.6 / 17.7 ms | 0 ms | 11.5 / 12.7 ms |
  | 20 ms，1% | 流 | 60.0 | 3.0 Mbit/s | 16.5 / 36.2 ms | 159 ms | 12.0 / 33.4 ms |
  | | 实时 | 60.0 | 3.0 Mbit/s | 16.7 / 22.0 ms | 0 ms | 11.9 / 42.6 ms |
  | 20 ms，3% | 流 | 60.8 | 3.0 Mbit/s | 16.6 / 42.2 ms | 811 ms | 20.8 / 120 ms |
  | | 实时 | 58.1 | 2.1 Mbit/s | 16.8 / 22.2 ms | 390 ms | 12.5 / 192 ms |
  | 20 ms，5% | 流 | 59.5 | 2.2 Mbit/s | 16.4 / 45.0 ms | 1617 ms | 23.4 / 154 ms |
  | | 实时 | 51.0 | 1.0 Mbit/s | 17.0 / 39.6 ms | 1158 ms | 11.8 / 345 ms |
  | 40 ms，0% | 流 | 60.0 | 3.0 Mbit/s | 16.6 / 19.1 ms | 0 ms | 21.7 / 24.1 ms |
  | | 实时 | 59.8 | 3.0 Mbit/s | 16.6 / 20.1 ms | 62 ms | 21.8 / 26.3 ms |
  | 40 ms，1% | 流 | 58.9 | 2.4 Mbit/s | 16.4 / 42.1 ms | 1766 ms | 28.5 / 241 ms |
  | | 实时 | 56.8 | 2.1 Mbit/s | 16.6 / 41.5 ms | 180 ms | 53.1 / 240 ms |
  | 40 ms，3% | 流 | 49.0 | 0.8 Mbit/s | 16.4 / 74.2 ms | 3828 ms | 22.3 / 463 ms |
  | | 实时 | 42.5 | 0.7 Mbit/s | 16.7 / 42.4 ms | 2653 ms | 21.9 / 445 ms |
  | 40 ms，5% | 流 | 48.0 | 1.1 Mbit/s | 16.1 / 75.8 ms | 4547 ms | 27.5 / 653 ms |
  | | 实时 | 36.7 | 0.6 Mbit/s | 16.9 / 70.6 ms | 3397 ms | 22.1 / 546 ms |

  丢包 1% 时，实时模式在相同帧率、几乎相同码率下消除了卡顿（20 ms 时为零，40 ms 时为十分之一）。丢包更多时它仍然卡得更少、帧间隔更稳定，但 QUIC 的拥塞控制（Cubic）把每个丢包都当作拥塞，无论视频走哪种传输方式都会压低会话的速率；而在实时模式下，冗余（最多为数据量的一半，单分片的帧则为全部）也要从这个速率里出：码率降得更多，被控机更早降低帧率，最慢的那些帧（大的关键帧，挤在很窄的窗口里慢慢发）比走流时到得更晚。在这样的链路上，`--transport stream` 可能更合适。尚未测量：真实的 Wi-Fi 和移动网络（丢包成串出现，无线电本身也会重传）、在丢包链路上运行的真实编码器（每丢一帧就要一个关键帧，只有能强制关键帧时才由正在运行的编码器直接给出），以及带宽受限的链路。编码器没有使用帧内刷新（intra refresh），否则丢包后不需要整个关键帧就能恢复。

## 屏幕共享与 ffmpeg

被控机（共享屏幕的那台电脑）用 ffmpeg 编码屏幕画面，ffmpeg 作为独立程序运行。被控机按下面的顺序查找：

1. `REMOHOP_FFMPEG` 指向的程序；
2. `PATH` 上的 `ffmpeg`，即系统里装的（`winget install Gyan.FFmpeg`、`brew install ffmpeg`、`apt install ffmpeg`）；
3. RemoHop 自己的副本，仅 Windows 和 macOS。

只有在有人要求时才会下载 RemoHop 的副本：运行 `remohop ffmpeg install`，或在桌面应用（首页，“允许别人连接”打开时）和快速协助窗口中点 **安装屏幕共享组件**，窗口会显示进度。下载的是 RemoHop 源代码中固定的版本：一个固定、带版本号的文件及其 SHA-256。下载走 HTTPS（如果设置了 `HTTPS_PROXY`，就经过它指定的代理），解压前先用这个哈希校验，并且只从中取出 `ffmpeg` 程序。不匹配的文件会被删除，绝不会运行。

| 被控机 | 版本 | 下载大小 |
|---|---|---|
| Windows x64 | 来自 [gyan.dev](https://www.gyan.dev/ffmpeg/builds/) 的 ffmpeg 9.1 “essentials”（先用它在 GitHub 上的镜像） | 119 MB |
| Windows arm64 | 来自 [BtbN/FFmpeg-Builds](https://github.com/BtbN/FFmpeg-Builds) 的 ffmpeg 9.0.2（2026 年 10 月 31 日的构建） | 137 MB |
| macOS，Apple 芯片 / Intel | 来自 [Martin Riedl 的构建服务器](https://ffmpeg.martin-riedl.de/) 的 ffmpeg 9.1（已签名；需要 macOS 12 或更新版本） | 29 MB / 34 MB |

这三个都是 GPL 版本。它们包含 libx264：在没有可用硬件编码器的电脑上（虚拟机、没有 GPU 的电脑），被控机就退回到这个快速的 H.264 软件编码器；LGPL 版本没有它。RemoHop 把 ffmpeg 作为独立程序运行，安装包里不附带它：是这台电脑自己从发布者那里下载。

程序存放在 Windows 的 `%LocalAppData%\remohop\ffmpeg\ffmpeg.exe`，macOS 的 `~/Library/Application Support/remohop/ffmpeg/ffmpeg`（设置了 `REMOHOP_CONFIG_DIR` 时放在它下面），旁边的 `ffmpeg.json` 记录它是什么版本。在 macOS 上，RemoHop 只清除这一个文件的下载隔离属性。`remohop ffmpeg`（以及 `remohop doctor`）显示当前用的是哪个 ffmpeg 及其版本；`remohop ffmpeg remove` 删除 RemoHop 的副本。新版 RemoHop 可能固定了更新的版本：这时 `remohop ffmpeg` 会提示，`remohop ffmpeg install` 会替换副本。

在统一管理的电脑上，可以在环境变量中设置 `REMOHOP_FFMPEG_DOWNLOAD=off`（或运行 `remohop config set ffmpeg-download off`）关闭下载：窗口会说明这一点，不再显示按钮。已经存在的副本仍会被使用。

Windows 服务（无人值守访问）以 LocalSystem 身份运行，使用自己的目录 `%ProgramData%\RemoHop`，不会使用某个用户配置文件里的副本：那个用户可以把它换成别的程序，服务就会以 LocalSystem 身份运行它。服务按同样的顺序、用自己的环境查找 ffmpeg：服务环境中的 `REMOHOP_FFMPEG`，系统的 `PATH`（不是某个用户的），然后是它自己在 `%ProgramData%\RemoHop\ffmpeg` 里的副本。桌面应用会为它装好这份副本：开启**无人值守访问**时，如果服务没有 ffmpeg，安装服务的那一步管理员操作会再次下载固定的版本、以同样方式校验，并安装到那里（完成前开关下显示“处理中…”）。如果无人值守访问已经开着，点**安装屏幕共享组件**时会再请求一次管理员授权，同时为服务安装一份。在管理员命令提示符中，`remohop ffmpeg install --service` 做的是同一件事，`remohop ffmpeg` 会显示服务使用哪个 ffmpeg。

服务的副本不是从用户的副本复制来的，而是以管理员身份重新下载并校验。它的目录属于 Administrators，只有 SYSTEM 和 Administrators 能打开，和 `%ProgramData%\RemoHop` 的其余部分一样；那里如果已有别人创建的目录，或其中有链接，会先被移到一旁。服务本身也只在这一点仍然成立时才运行这份副本。如果下载被关闭（用户或系统环境中的 `REMOHOP_FFMPEG_DOWNLOAD=off`、用户的设置，或服务自己的设置：以管理员身份运行 `set REMOHOP_CONFIG_DIR=%ProgramData%\RemoHop & remohop config set ffmpeg-download off`），就不会为它安装。在 macOS 和 Linux 上，无人值守访问的服务以用户身份运行、使用用户的目录，因此用的就是用户的副本。

## 图形界面自动化

下面的命令操作远程的鼠标和键盘。坐标是所选显示器在原尺寸截图中的像素，左上角为 0,0：

```bash
remohop dev click 412 230
remohop dev move 800 12
remohop dev type "hello world"
remohop dev press ctrl+a Delete
remohop dev scroll 0 5
```

如果坐标是在缩小后的截图上量出来的，把那张图的尺寸传给 `--scale-from`：

```bash
remohop dev screenshot --max-width 1280 -o s.png
remohop dev click 640 360 --scale-from 1280x720
```

用 `-d` 指定显示器，取值是 `screenshot --list` 给出的序号或名称。不要用 `type` 输入密码等机密：这些文字会留在你的终端或代理的对话记录里。
