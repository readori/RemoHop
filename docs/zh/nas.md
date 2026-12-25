# 在 NAS 上自建服务器（飞牛 fnOS、群晖、威联通、Unraid）

[English](../en/nas.md) · [完整的自建说明](self-hosting.md)

这一页一步一步地讲：怎样把 RemoHop 的汇合服务器放在家里的 NAS 上，再让所有电脑和手机改用它。用不着懂 Linux，大部分操作都在 NAS 的网页界面里完成。

## 先了解：自建了能得到什么

汇合服务器只做两件事：

1. **牵线**：给每台电脑一个 ID，让双方找到对方，再尝试直接连接（打洞）。
2. **中继**：两边实在直连不上时，画面经过服务器转发。

你的屏幕和文件始终是端到端加密的，服务器只能看到密文。自建的好处：

- 服务器就在国内、就在你家，牵线更快；需要中继时也不用绕道海外。
- ID 由你自己的服务器分配，只要不删服务器的数据，ID 就一直不变。
- 不依赖任何第三方服务器。

要注意的是：走中继时，画面要经过你家宽带的**上行**带宽（国内家庭宽带上行常见 30–100 Mbit/s）。大多数连接能直连，用不到中继。

## 第 0 步：确认你家有公网 IP（最重要）

外面的电脑要能连到你家的 NAS，家里必须有公网 IPv4 地址（或者双方都能用 IPv6）。

1. 登录路由器，找到 **WAN 口 IP**（有时叫“外网 IP”或“宽带 IP”）。
2. 用手机流量以外的家里网络，打开任意一个“查询我的 IP”网站，看它显示的 IP。
3. 对比两个地址：
   - **两个地址一样**：有公网 IP，继续往下做。
   - **不一样**，或者 WAN 口 IP 以 `100.64`–`100.127`、`10.`、`172.16`–`172.31`、`192.168.` 开头：说明你在运营商的大内网里，外面连不进来。可以打电话给运营商，说“家里装了监控，需要公网 IP”，很多地区能免费改。改不了的话，可以把服务器放到一台便宜的云服务器上，见[自建汇合服务器](self-hosting.md)。

家里的公网 IP 一般每隔几天会变。所以还需要一个**动态域名（DDNS）**，让一个固定的名字（例如 `myhome.example.com`）始终指向你家当前的 IP。大多数路由器和 NAS 系统都自带 DDNS 设置，飞牛 fnOS 也可以在应用中心安装 DDNS 工具。下文用 `myhome.example.com` 代表你的域名。

## 第 1 步：在 NAS 上运行服务器（Docker）

### 飞牛 fnOS

1. 在**应用中心**安装 **Docker**。
2. 打开 Docker，进入 **Compose**，点**新增项目**。项目名称填 `remohop`，选一个存放目录（例如 `/vol1/docker/remohop`），选择“创建 docker-compose.yml”。不同版本的菜单名称可能略有不同。
3. 把下面的内容粘贴进去，勾选“创建后立即启动”，确定。

```yaml
services:
  signal:
    image: ghcr.io/readori/remohop-signal:v1.0.20   # 版本号见发布页，建议固定
    container_name: remohop-signal
    restart: unless-stopped
    network_mode: host          # 直接用 NAS 的网络，UDP 最可靠
    command:
      - --relay                 # 开启中继
      - --relay-ports=40000-40099
    volumes:
      - remohop-data:/data      # 服务器密钥和 ID 表：千万别删，否则所有 ID 都会变
    read_only: true
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]

volumes:
  remohop-data:
```

4. 等容器状态变成“运行中”，健康状态变成“healthy”。

### 群晖（Container Manager）、威联通（Container Station）、Unraid

做法一样：新建一个“项目”或“应用”（compose），粘贴上面的内容并启动。只有图形界面、不能用 compose 的，就按上面的内容手动填：镜像、`host` 网络模式、两个启动参数、一个挂载到 `/data` 的卷。

### 拉取镜像太慢或失败

镜像放在 ghcr.io，国内有时很慢。按顺序试：

- 在 NAS 的 Docker 设置里配置镜像加速或代理，然后重试。
- 在一台能顺畅下载的电脑上运行下面两条命令，把生成的 `remohop-signal.tar` 拷到 NAS，在 Docker 的**镜像 → 导入**里导入。NAS 是 ARM 的（`uname -m` 显示 `aarch64`），把 `amd64` 换成 `arm64`。

  ```bash
  docker pull --platform linux/amd64 ghcr.io/readori/remohop-signal:v1.0.20
  docker save -o remohop-signal.tar ghcr.io/readori/remohop-signal:v1.0.20
  ```

- 也可以完全不用 Docker，见文末的[不用 Docker](#不用-docker飞牛-fnos-等基于-debian-的系统)。

### 已经在跑 RustDesk 服务器？

RustDesk 的服务器也用 21116 端口，两者会冲突。给 RemoHop 换一个端口：在 `command:` 里加一行 `- --listen=:21216`，同时在 `read_only: true` 上面加：

```yaml
    environment:
      REMOHOP_HEALTH_ADDR: 127.0.0.1:21216
```

之后把下文所有的 `21116` 换成 `21216`，`21117` 换成 `21217`（检测端口总是主端口加 1）。

## 第 2 步：在路由器上做端口转发

在路由器的“端口转发”或“虚拟服务器”里，把下面的 **UDP** 端口转发到 NAS 的局域网 IP（例如 `192.168.1.10`）：

| 外部端口 | 内部端口 | 协议 | 用途 |
|---|---|---|---|
| 21116 | 21116 | UDP | 牵线（必需） |
| 21117 | 21117 | UDP | 检测网络类型（建议） |
| 40000–40099 | 40000–40099 | UDP | 中继（建议） |

- 协议一定要选 **UDP**（或“UDP+TCP”）。只选 TCP 是最常见的错误。
- NAS 自己开了防火墙的话，也要放行这几个 UDP 端口。
- 光猫如果也在做路由（“光猫拨号”），要么把光猫改成桥接、由路由器拨号，要么在光猫上也做一遍同样的转发。

## 第 3 步：拿到服务器公钥（可选，但推荐）

在 Docker 里打开 `remohop-signal` 容器的**日志**，找到这一行：

```
server key: XXXXXXXX...
```

这串字符就是服务器的公钥。在电脑上固定它以后，就算有人冒充你的服务器，客户端也会拒绝连接。

## 第 4 步：让电脑和手机改用你的服务器

**桌面应用（Windows、macOS、Linux）：** 打开**设置**，在服务器那一项选**我自己的服务器**，填 `myhome.example.com`（端口是默认的 21116 时不用写；换过端口就写 `myhome.example.com:21216`）。

**开了无人值守的电脑：** 无人值守服务用的是它开启或上次更新时的服务器。改完服务器以后，在 macOS 和 Linux 上服务会自动改用新服务器。在 Windows 上，“无人值守访问”会提示“仍在使用之前的汇合服务器”，点**更新服务**，同意一次管理员确认即可。用 `remohop config set signal-pin` 固定的服务器公钥（见下面的命令行）也会一起交给服务；只改了公钥时，同样会提示更新服务。旧版本的应用没有这个提示，就把**无人值守**关掉再打开一次。

**手机应用：** 设置 → 服务器，填同样的地址。

**命令行（含固定公钥）：**

```bash
remohop config set signal myhome.example.com
remohop config set signal-pin 第3步拿到的公钥
```

**注意：换服务器后，每台电脑的 ID 会变一次**，因为 ID 是由服务器分配的。之后只要服务器的数据卷还在，ID 就不会再变。

## 第 5 步：检查是否成功

在任意一台电脑上运行：

```bash
remohop doctor
```

它会检查服务器能不能连上、公钥是否匹配，以及这台电脑的网络类型。然后从**外面的网络**（例如手机开热点给笔记本）连一次家里的电脑：能连上，就大功告成了。

## 常见问题

**连不上服务器。**
按顺序检查：
1. 容器是否在运行。
2. 端口转发选的是不是 UDP。
3. 域名解析出的 IP 是不是你家当前的公网 IP。
4. 是否在运营商大内网里（见第 0 步）。

在家里的局域网内测试时，有些路由器不支持“从内网访问自己的公网地址”（NAT 回环），这不代表外面连不上。一定要从外部网络测试。

**ID 又变了。**
看看是不是删除并重建了数据卷（`remohop-data`），或者改了 compose 里卷的名字。只要卷还在，升级镜像、重启容器都不会改变 ID。

**怎么升级。**
把 compose 里的版本号改成新版本，在 Docker 里重新部署（或执行“拉取并重建”）。数据卷保留，ID 不变。

**画面卡、经常走中继。**
运行 `remohop <ID> ping` 查看连接路径。显示 relayed 说明走了中继，速度受你家上行带宽限制。两边的网络类型都比较严格时只能中继，可以考虑在路由器上开启 UPnP，或者给被控电脑做一个端口转发。

## 不用 Docker（飞牛 fnOS 等基于 Debian 的系统）

飞牛 fnOS 基于 Debian，自带 systemd，可以直接运行 RemoHop 的程序：

1. 在发布页下载 `remohop_linux_amd64.tar.gz`（ARM 的 NAS 用 `remohop_linux_arm64.tar.gz`），用 NAS 的文件管理上传。
2. 在 NAS 的设置里开启 SSH，用电脑登录 NAS，进入上传的目录，运行：

```bash
tar xzf remohop_linux_amd64.tar.gz
sudo install -m 755 remohop /usr/local/bin/remohop
sudo /usr/local/bin/remohop service install --role signal --relay --relay-ports 40000-40099
sudo remohop signal --show-key --data /var/lib/remohop-signal
```

最后一条命令打印服务器公钥。之后从[第 2 步](#第-2-步在路由器上做端口转发)接着做。服务开机自动启动；升级时换掉 `/usr/local/bin/remohop`，再运行 `sudo systemctl restart remohop-signal`。
