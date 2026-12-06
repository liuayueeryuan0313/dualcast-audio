# 声桥 DualCast

声桥把运行飞牛 fnOS 的 NAS 变成局域网音频接收器，通过 USB 声卡或其他 ALSA 音频设备播放。支持 AirPlay 2、小米妙播、DLNA 和 Windows LanSync，几个接收端共用一块声卡。

## 安装

1. 从 [GitHub Releases](https://github.com/liuayueeryuan0313/dualcast-audio/releases) 下载 `dualcast-audio-0.2.1-arm64.fpk`，在飞牛应用中心手动安装。当前 FPK 内置的 AirPlay 容器为 **ARM64**，且安装包未经开发者签名。
2. 确认 fnOS 已启用 Docker，声卡在 `/dev/snd` 可见，系统的 Avahi 和 D-Bus 正常运行。安装前停止占用相同投放端口的其他音频接收应用。首次启动需要拉取妙播容器基础镜像。
3. 在安装向导中设置投放名称和 ALSA 声卡。可用 `aplay -l` 查找声卡和播放设备编号，用 `amixer -c 0 scontrols` 查找 0 号声卡的混音控件。没有硬件音量控件时可填 `software`。
4. 在手机的隔空播放、妙播或 DLNA 设备列表里选择声桥。使用 LanSync 时，先在 Windows 启动发送端，再从飞牛桌面的声桥面板输入 Windows 主机 IP 并连接。

飞牛面板显示投放状态、音源和播放信息，并提供共享音量控制。LanSync 发送 Windows 系统音频，其协议没有曲目元数据或远程播放控制。

## 源码与构建

- `dualcast-audio/` 包含 fnOS 应用清单、控制面板、安装脚本和容器编排。
- `dualcast-miplay/` 包含 Go 开发的妙播、DLNA、LanSync 接收端及 AirPlay 管理程序。

在 Linux 上使用 Go 1.24 或更高版本运行测试：

```sh
cd dualcast-miplay
go test ./...
```

在 Linux 上使用 Go、Zig 和 `fnpack` 打包。把 `dualcast-shairport:5.6.3-volsync1` 的 ARM64 Docker 导出文件放在 `dualcast-audio/app/docker/shairport-5.6.3-volsync1.tar`。也可从同版本 FPK 内的 `app.tgz` 提取 `docker/shairport-5.6.3-volsync1.tar`。随后在仓库根目录构建：

```sh
VERSION=0.2.1 ./build-fpk-v2.sh
```

## 上游与许可

妙播接收端基于 [Para-Ecoli/MiPlay Bridge](https://github.com/Para-Ecoli/miplay-bridge/tree/82e280b0190b8da54b4c79de09896da427749636)，后者源自 WHWgogogo 的 LyraNest-Local-Output。相关派生代码沿用 [CC BY-NC-SA 4.0 及上游声明](LICENSE)，详见 [改动和署名说明](dualcast-miplay/DUALCAST-NOTICE.md)。AirPlay 接收使用 [Shairport Sync](https://github.com/mikebrady/shairport-sync/tree/5.6.3) 和 [NQPTP](https://github.com/mikebrady/nqptp/tree/1.2.9)，各依赖保留各自许可。
