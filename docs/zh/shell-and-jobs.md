# shell 与后台任务

[English](../en/shell-and-jobs.md)

远程命令的格式都是 `remohop <ID> <command>`。本页的例子用 `dev` 作为别名，它来自 `remohop <ID> pair --name dev`（见[快速开始](quick-start.md)）。每个命令的完整语法用 `remohop help <command>` 查看。

交互式 shell 是持久的：你断开后会话仍在被控机上运行，重新连接时会回放你错过的输出。

```bash
remohop dev shell
```

先按回车，再输入 `~.` 即可分离。分离后的会话默认在被控机上保留 30 分钟（由被控端的 `term-keep` 设置决定）。用 `remohop dev shell` 重新连接；用 `remohop dev shell -s build --new` 另开一个会话。

执行单条命令，或者启动一个在你断开后仍继续运行的后台任务：

```bash
remohop dev shell -c 'make test' --cwd src/app --env CI=1 --timeout 10m
remohop dev spawn --name build --cwd src/app make -j8
remohop dev logs -f build
remohop dev jobs
remohop dev kill build
```

被控机是 Windows 时，shell 是 PowerShell，命令要按 PowerShell 的语法写。直接写 PowerShell 语句即可，管道和引号也一样：`remohop dev shell -c 'Get-Process | Sort-Object CPU | Select-Object -Last 5'`。不需要在外面再套 `powershell -Command` 或 `-EncodedCommand`：那样会再启动一个 PowerShell，并把进度信息以 XML（`#< CLIXML`）的形式写进输出。

## 多条命令共用一条连接

对一台主机执行第一条命令时，RemoHop 会连接、登录，命令结束就断开。10 分钟内再执行第二条命令时，RemoHop 会在后台建立一条连接，这条和之后的命令都用它。命令启动更快，距离越远越明显；对方电脑上看到的也是一台一直连着的设备，而不是每条命令都连上又断开。

这条连接会一直保持，直到有一端主动断开：在这边执行 `remohop dev disconnect`，或者在对方电脑上点**断开**。网络中断、电脑睡眠或被控端重启之后，它会自动重新连接，最多尝试 10 分钟。`remohop ps` 会列出它。

- 需要已保存的登录（`remohop <ID> pair`）。带 `--password`、`--totp` 或 `-v` 的命令自己单独连接。
- 共用连接的命令有 `shell`、`spawn`、`jobs`、`logs`、`kill`、`cp`、`sync`、`ls`、`send`、`screenshot`、鼠标和键盘命令、`info`、`limits` 和 `ping`。端口转发、挂载、VPN 和远程桌面各有自己的连接。
- 网络快于 1 Gbit/s 时，单独连接复制大文件更快：`REMOHOP_KEEP_CONNECTION=0 remohop dev cp ...`。
- Windows 不能替换正在运行的程序：手动覆盖 `remohop.exe` 或执行 `scoop update` 之前，请先执行 `remohop <ID> disconnect`。
- 不想使用时，执行 `remohop config set keep-connection off` 关闭。
