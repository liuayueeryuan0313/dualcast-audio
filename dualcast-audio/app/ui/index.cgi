#!/usr/bin/python3
"""Serve the admin panel through the authenticated fnOS CGI entry."""
import ipaddress
import json
import math
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import time
from urllib.error import HTTPError, URLError
from urllib.request import ProxyHandler, Request, build_opener

UI = Path(__file__).resolve().parent
STATE = Path(os.environ.get("TRIM_PKGVAR") or "/var/apps/dualcast-audio/var") / "runtime"
DOCKER = "/usr/bin/docker"
AIRPLAY = "dualcast-airplay"
BRIDGE = "dualcast-miplay"
OPENER = build_opener(ProxyHandler({}))
AIR_PLAYER = "org.mpris.MediaPlayer2.Player"
PLAYBACK_METHODS = {"previous": "Previous", "pause": "Pause", "play": "Play", "next": "Next"}
APP_PATH = "/cgi/ThirdParty/dualcast-audio/index.cgi"
API_PATH = "/api/v1"


def reply(status, mime, body):
    headers = (
        f"Status: {status}\r\nContent-Type: {mime}\r\nContent-Length: {len(body)}\r\n"
        "Cache-Control: no-store\r\nX-Content-Type-Options: nosniff\r\n"
        "Referrer-Policy: no-referrer\r\n"
        "Content-Security-Policy: default-src 'none'; script-src 'self'; style-src 'self'; "
        "connect-src 'self'; img-src 'self' http: https: data:; frame-ancestors 'self'\r\n\r\n"
    )
    sys.stdout.buffer.write(headers.encode("ascii") + body)


def send(status, data):
    reply(status, "application/json; charset=utf-8", json.dumps(data, ensure_ascii=False).encode())


def docker(*args, timeout=2.5, stderr=subprocess.DEVNULL):
    return subprocess.check_output([DOCKER, *args], encoding="utf-8", errors="replace",
                                   stderr=stderr, timeout=timeout)


def inspect():
    try:
        out = docker("inspect", "--format",
                     "{{.Name}} {{json .State}} {{json .Config.Env}}", AIRPLAY, BRIDGE)
    except subprocess.CalledProcessError as error:
        out = error.output or ""
    except (OSError, subprocess.SubprocessError):
        return {}
    result = {}
    decoder = json.JSONDecoder()
    for row in out.splitlines():
        name, _, content = row.partition(" ")
        status, end = decoder.raw_decode(content)
        env = dict(value.split("=", 1) for value in json.loads(content[end:]) if "=" in value)
        result[name.lstrip("/")] = (status.get("Running") is True and not status.get("Restarting"), env)
    return result


def persisted(file, limit):
    try:
        with (STATE / file).open("rb") as stream:
            data = json.loads(stream.read(limit + 1))
    except (OSError, ValueError):
        return {}
    return data if isinstance(data, dict) else {}


def bridge_status():
    try:
        with OPENER.open("http://127.0.0.1:18492/api/status", timeout=1.4) as response:
            data = json.loads(response.read(192 * 1024))
        return data if isinstance(data, dict) else {}
    except (OSError, URLError, ValueError):
        return {}


def control_lansync(data):
    request = Request("http://127.0.0.1:18492/api/lansync", json.dumps(data).encode("utf-8"),
                      {"Content-Type": "application/json"}, method="POST")
    try:
        with OPENER.open(request, timeout=3) as response:
            send("200 OK", json.loads(response.read(8192)))
    except HTTPError as error:
        if error.code != 400:
            raise
        body = json.loads(error.read(8192))
        send("400 Bad Request", {"error": body.get("error")})


# Match Shairport Sync's "dasl_tapered" profile across the card's 50 dB range
# (0..100 raw steps = 0.5 dB/step): halving the slider lowers level by 10 dB
# while keeping fine resolution in the 80-100% range instead of collapsing
# 88-99% into 100%, and switching smoothly to linear below ~3.3%.
def slider_to_mixer(percent):
    if percent <= 0:
        return 0
    if percent >= 100:
        return 100
    taper = 100.0 + 20.0 * math.log2(percent / 100.0)
    return int(round(max(float(percent), taper)))


def mixer_to_slider(raw):
    if raw <= 0:
        return 0
    if raw >= 100:
        return 100
    taper_inv = 100.0 * (2.0 ** ((raw - 100.0) / 20.0))
    return int(round(min(float(raw), taper_inv)))


def mixer(env, level=None):
    card = env.get("ALSA_CARD", "0")
    control = env.get("ALSA_MIXER", "Headphone")
    if (not re.fullmatch(r"(?:[0-9]|[12][0-9]|3[0-2])", card)
            or control == "software" or control.startswith("-")
            or not control or len(control) > 80 or any(ord(c) < 32 for c in control)):
        return None
    prefix = ("exec", BRIDGE, "amixer", "-c", card, "--")
    try:
        if level is not None:
            docker(*prefix, "sset", control, f"{slider_to_mixer(level)}%")
        data = docker(*prefix, "sget", control)
    except (OSError, subprocess.SubprocessError):
        return None
    levels = [int(value) for value in re.findall(r"Playback\s+[-0-9]+\s+\[(\d+)%\]", data)]
    return mixer_to_slider((sum(levels) + len(levels) // 2) // len(levels)) if levels else None


def audio_name(card):
    try:
        for line in Path("/proc/asound/cards").read_text().splitlines():
            found = re.match(r"\s*(\d+)\s+\[[^\]]+\]:\s+.+?\s+-\s+(.+)", line)
            if found and found[1] == card:
                return found[2].strip()
    except OSError:
        pass
    return "ALSA"


def address(value):
    try:
        result = ipaddress.ip_address(value)
    except (TypeError, ValueError):
        return None
    return str(result) if not (result.is_loopback or result.is_unspecified or result.is_multicast) else None


def command(*args):
    return subprocess.check_output(args, encoding="utf-8", errors="replace",
                                   stderr=subprocess.DEVNULL, timeout=1)


def airplay_audio_addresses():
    """Use the peer of the buffered audio socket only when it is unambiguous."""
    try:
        parent = docker("inspect", "--format", "{{.State.Pid}}", AIRPLAY).strip()
        children = {pid for line in docker("top", AIRPLAY, "-eo", "pid,ppid").splitlines()
                    if len(fields := line.split()) >= 2
                    and (pid := fields[0]).isdigit() and fields[1] == parent}
        if not children:
            return None, None
        rows = command("ss", "-HtinpO", "state", "established")
    except (OSError, subprocess.SubprocessError):
        return None, None
    candidates = set()
    for line in rows.splitlines():
        if not children.intersection(re.findall(r"\bpid=(\d+),", line)):
            continue
        match = re.match(r"\s*(?:ESTAB\s+)?\d+\s+\d+\s+(\S+)\s+(\S+)", line)
        if not match:
            continue
        local_host, _, local_port = match[1].rpartition(":")
        peer_host, _, _ = match[2].rpartition(":")
        local, peer = address(local_host.strip("[]")), address(peer_host.strip("[]"))
        received = re.search(r"\bbytes_received:(\d+)", line)
        sent = re.search(r"\bbytes_sent:(\d+)", line)
        if (peer and local and local_port not in ("5000", "7000") and received
                and int(received[1]) >= max(32768, 8 * (1024 + (int(sent[1]) if sent else 0)))):
            candidates.add((peer, local))
    return next(iter(candidates)) if len(candidates) == 1 else (None, None)


def lan_ip(peer):
    try:
        target = peer if peer and ipaddress.ip_address(peer).version == 4 else "1.1.1.1"
        routes = json.loads(command("ip", "-j", "-4", "route", "get", target))
        return address(routes[0].get("prefsrc"))
    except (OSError, subprocess.SubprocessError, ValueError, IndexError):
        return None


def audio_spec(codec, rate, channels, bits=None):
    channels = int(channels)
    layout = {1: "单声道", 2: "双声道"}.get(channels, f"{channels} 声道")
    parts = [codec, f"{int(rate)/1000:g} kHz"]
    if bits:
        parts.append(f"{bits} bit")
    return " · ".join([*parts, layout])


def pcm_bits(format_name):
    match = re.fullmatch(r"[SU](\d+)(?:(?:_3)?_?(?:LE|BE))?", format_name or "")
    return int(match[1]) if match else None


def airplay_spec(description):
    match = re.fullmatch(r"([^/]+)/(\d+)/([^/]+)/(\d+)", description or "")
    if not match:
        return None
    codec, rate, sample_format, channels = match.groups()
    if codec.upper() == "ALAC":
        return audio_spec("ALAC（无损）", rate, channels, pcm_bits(sample_format))
    return audio_spec(codec, rate, channels)


def alsa_playback_spec(card, device):
    if not (re.fullmatch(r"\d{1,2}", card) and re.fullmatch(r"\d{1,2}", device)):
        return None
    path = Path(f"/proc/asound/card{card}/pcm{device}p")
    for node in sorted(path.glob("sub*/hw_params")):
        try:
            fields = dict(line.split(": ", 1) for line in node.read_text().splitlines() if ": " in line)
            rate = int(fields["rate"].split()[0])
            channels = int(fields["channels"])
        except (OSError, ValueError, KeyError, IndexError):
            continue
        bits = pcm_bits(fields.get("format"))
        description = audio_spec("PCM", rate, channels, bits)
        if bits:
            description += f" · PCM 数据率 {rate * channels * bits / 1000:g} kb/s"
        return description
    return None


def kbps(value, divider=1):
    if type(value) not in (str, int) or not re.fullmatch(r"\d{1,9}", str(value)):
        return None
    rate = int(value)
    return f"{rate / divider:g} kb/s" if rate > 0 and divider == 1 else (
        f"{rate / divider:.1f} kb/s" if rate > 0 else None)


def rate_label(label, value=None, status=None):
    return f"{label} {value or status or '暂无数据'}"


def aac_spec(aac):
    rate, channels = aac.get("sample_rate"), aac.get("channels")
    if type(rate) is not int or rate <= 0:
        return "AAC（已协商）"
    if type(channels) is not int or not 1 <= channels <= 8:
        return f"AAC · {rate / 1000:g} kHz"
    return audio_spec("AAC", rate, channels)


def airplay_remote(method, *args):
    return docker("exec", AIRPLAY, "dbus-send", "--bus=unix:path=/tmp/dualcast-remote/bus",
                  "--print-reply", "--reply-timeout=900", "--dest=org.mpris.MediaPlayer2.ShairportSync",
                  "/org/mpris/MediaPlayer2", method, *args, timeout=1.4)


def airplay_remote_paused():
    try:
        return 'string "Paused"' in airplay_remote("org.freedesktop.DBus.Properties.Get",
                                                   "string:" + AIR_PLAYER, "string:PlaybackStatus")
    except (OSError, subprocess.SubprocessError):
        return False


def playback_controls(air, bridge, air_running):
    active = bridge.get("active_source")
    air_live = air.get("active") is True
    if air_running and (air_live or (active == "idle" and airplay_remote_paused())):
        return {"source": "airplay", "actions": list(PLAYBACK_METHODS)}
    if active == "miplay":
        return {"source": active, "actions": list(PLAYBACK_METHODS)}
    if active == "dlna" and (bridge.get("playback") or {}).get("state") in ("play", "pause"):
        return {"source": active, "actions": ["pause", "play"]}
    return {}


def control_playback(data):
    action = data.get("action")
    if not isinstance(action, str) or action not in PLAYBACK_METHODS:
        raise ValueError
    records = inspect()
    air_running = records.get(AIRPLAY, (False, {}))[0]
    bridge = bridge_status() if records.get(BRIDGE, (False, {}))[0] else {}
    controls = playback_controls(persisted("air.json", 8192), bridge, air_running)
    source = controls.get("source")
    if not source or data.get("source") != source or action not in controls.get("actions", ()):
        send("409 Conflict", {"error": "播放来源已切换，或当前投放不支持此操作。"})
        return
    if source == "airplay":
        airplay_remote(AIR_PLAYER + "." + PLAYBACK_METHODS[action])
    else:
        path = "/api/miplay/playback" if source == "miplay" else "/api/control"
        if source == "dlna" and action == "play":
            action = "resume"
        request = Request("http://127.0.0.1:18492" + path,
                          json.dumps({"action": action}).encode("ascii"),
                          {"Content-Type": "application/json"})
        with OPENER.open(request, timeout=2):
            pass
    send("200 OK", {"ok": True})


def cover_version():
    """Expose the artwork on disk, versioned by its file mtime_ns.

    Using mtime_ns (updated whenever dualcast-air atomically replaces air-cover)
    avoids reading up to 5 MB on every poll and ensures consecutive tracks from
    the same album (which carry identical cover bytes) are still recognized as
    fresh artwork for the new track.
    """
    path = STATE / "air-cover"
    try:
        st = path.stat()
        if st.st_size < 8 or st.st_size > 5 * 1024 * 1024:
            return None
        with path.open("rb") as stream:
            header = stream.read(8)
    except OSError:
        return None
    if not (header.startswith(b"\xff\xd8\xff") or header.startswith(b"\x89PNG\r\n\x1a\n")):
        return None
    return str(st.st_mtime_ns)


COVER_GRACE_SECONDS = 5.0


def track_cover(title, artist, version):
    """Return the artwork version only when it belongs to the current track.

    The receiver never clears runtime/air-cover, so a track without artwork
    would otherwise keep showing the previous track's image. An image counts
    as belonging to the current track when it appeared at, or just before,
    the moment the track changed.
    """
    now = time.time()
    key = "%s\x00%s" % (title or "", artist or "")
    state = persisted("cover-track.json", 2048)
    image_at = state.get("image_at")
    key_at = state.get("key_at")
    if state.get("version") != version or not isinstance(image_at, (int, float)):
        image_at = now
    if state.get("key") != key or not isinstance(key_at, (int, float)):
        key_at = now
    fresh = {"key": key, "key_at": key_at, "version": version, "image_at": image_at}
    if fresh != state:
        try:
            write_state("cover-track.json", json.dumps(fresh).encode("utf-8"))
        except OSError:
            pass
    return version if image_at >= key_at - COVER_GRACE_SECONDS else None


def current_state(api=False):
    records = inspect()
    air_running, air_env = records.get(AIRPLAY, (False, {}))
    bridge_running, env = records.get(BRIDGE, (False, {}))
    air = persisted("air.json", 8192) if air_running else {}
    data = bridge_status() if bridge_running else {}
    mi = data.get("miplay") or {}
    dlna = data.get("dlna") or {}
    lansync = data.get("lansync") or {}
    active = data.get("active_source")
    lansync_live = active == "lansync" or (
        active == "idle" and lansync.get("connected") and lansync.get("state") != "waiting_device")
    settings = persisted("settings.json", 4096)
    speaker = settings.get("name") or air_env.get("SPEAKER_NAME") or "STANMORE IV"
    mode = air.get("mode") or settings.get("air_mode", "airplay2")
    air_protocol = "AirPlay 1" if mode == "classic" or (air.get("active") and air.get("stream") == "Classic") else "AirPlay 2"
    controls = playback_controls(air, data, air_running)
    air_live = controls.get("source") == "airplay"
    air_peer = address(air.get("ip")) if air_live else None
    air_local = None
    if air_live and not air_peer and air.get("stream") == "Buffered":
        air_peer, air_local = airplay_audio_addresses()
    mi_live = bool(mi.get("connected"))
    dlna_live = active == "dlna"
    playing = {}
    if air_live:
        status = "缓冲中" if air.get("buffering") else "已暂停" if air.get("paused") or not air.get("active") else None
        sampled_at = air.get("bitrate_at_ms")
        fresh = type(sampled_at) is int and 0 <= time.time() * 1000 - sampled_at <= 4000
        bitrate = kbps(air.get("bitrate_bps"), 1000) if fresh and not status else None
        art_version = cover_version()
        if art_version:
            art_version = track_cover(air.get("title"), air.get("artist"), art_version)
        playing = {"protocol": air_protocol, "title": air.get("title"), "artist": air.get("artist"),
                   "album": air.get("album"), "format": airplay_spec(air.get("codec")) or "正在识别",
                   "stream": {"Classic": "经典传输", "Realtime": "实时传输", "Buffered": "缓冲传输"}.get(air.get("stream")),
                   "bitrate": rate_label("音频载荷码率", bitrate, status), "status": status,
                   "art": "./cover?v=" + art_version if art_version else None}
    elif active == "miplay":
        info = mi.get("media_info") or {}
        aac = mi.get("aac") or {}
        status = {"paused": "已暂停", "connected": "缓冲中"}.get(mi.get("state"))
        playing = {"protocol": "小米妙播", "title": info.get("title"), "artist": info.get("artist"),
                   "album": info.get("album"), "art": info.get("artwork"),
                   "format": aac_spec(aac), "stream": "MPEG-TS / RTP / TCP", "status": status,
                   "bitrate": rate_label("AAC 帧码率", kbps(aac.get("bitrate_bps"), 1000), status),
                   "transport_rate": rate_label("MPEG-TS 接收速率", kbps(mi.get("transport_bps"), 1000), status)}
    elif dlna_live:
        transport = data.get("playback") or {}
        pcm = re.fullmatch(r"(\d+):(\d+):(\d+)", transport.get("audio") or "")
        format_label = audio_spec("解码 PCM", pcm[1], pcm[3], pcm[2]) if pcm else "暂无解码规格"
        status = "已暂停" if transport.get("state") == "pause" else (
            "缓冲中" if dlna.get("transport_state") == "TRANSITIONING" else None)
        bitrate = kbps(transport.get("bitrate")) if transport.get("state") == "play" and not status else None
        playing = {"protocol": "DLNA", "title": dlna.get("title") or transport.get("title"),
                   "artist": dlna.get("artist") or transport.get("artist"),
                   "album": dlna.get("album") or transport.get("album"), "art": dlna.get("artwork"),
                   "format": format_label, "status": status, "bitrate": rate_label("媒体码率（MPD）", bitrate, status)}
    elif lansync_live:
        status = {"playing": None, "syncing": "对时中", "waiting_audio": "等待电脑播放",
                  "waiting_device": "等待声卡空闲"}.get(lansync.get("state"), "缓冲中")
        playing = {"protocol": "同频", "title": "Windows 系统音频",
                   "sender_ip": address(lansync.get("ip")),
                   "format": audio_spec("PCM", 48000, 2, 16), "stream": "WebSocket / TCP", "status": status,
                   "bitrate": rate_label("PCM 载荷码率", "1536 kb/s" if not status else None, status),
                   "transport_rate": rate_label("WebSocket 消息接收速率",
                                                kbps(lansync.get("transport_bps"), 1000), status)}
    card = env.get("ALSA_CARD", "0")
    device = env.get("ALSA_PCM_DEVICE", "0")
    if playing and (playing["protocol"] != "同频" or active == "lansync"):
        playing["output"] = alsa_playback_spec(card, device)
    if api:
        connection = None
        if air_live:
            stream = air.get("stream")
            kind = {"Buffered": ("buffered", "TCP"), "Realtime": ("real_time", "RTP/UDP"),
                    "Classic": ("real_time", "RTP/UDP")}.get(stream, (None, None))
            connection = {"protocol": "airplay", "version": 1 if air_protocol == "AirPlay 1" else 2,
                          "mode": kind[0], "transport": kind[1], "sender": air.get("sender"),
                          "sender_ip": air_peer}
        elif active == "miplay":
            connection = {"protocol": "miplay", "version": None, "mode": "real_time",
                          "transport": "MPEG-TS/RTP/TCP", "sender": mi.get("source_name"),
                          "sender_ip": address(mi.get("peer"))}
        elif dlna_live:
            uri = (data.get("playback") or {}).get("uri") or ""
            scheme = uri.partition(":")[0].lower()
            connection = {"protocol": "dlna", "version": None, "mode": "http_pull",
                          "transport": scheme.upper() if scheme in ("http", "https") else None,
                          "sender": None, "sender_ip": address(dlna.get("peer"))}
        elif lansync_live:
            connection = {"protocol": "lansync", "version": 1, "mode": "real_time",
                          "transport": "WebSocket/TCP", "sender": None,
                          "sender_ip": address(lansync.get("ip"))}
        art = playing.get("art")
        if art and art.startswith("./cover?"):
            art = APP_PATH + "/" + art[2:]
        bridge_vol = mi.get("volume") if bridge_running and type(mi.get("volume")) is int else None
        volume = bridge_vol if bridge_vol is not None else (mixer(env) if bridge_running else None)
        status = {"已暂停": "paused", "缓冲中": "buffering", "对时中": "buffering",
                  "等待电脑播放": "idle", "等待声卡空闲": "buffering"}.get(playing.get("status"))
        return {"api_version": 1, "sampled_at_ms": time.time_ns() // 1_000_000,
                "device_name": speaker, "state": status or ("playing" if playing else "idle"),
                "track": {"title": playing.get("title"), "artist": playing.get("artist"),
                          "album": playing.get("album"), "artwork_url": art}
                         if playing and (not connection or connection.get("protocol") != "lansync") else None,
                "connection": connection, "actions": controls.get("actions", []),
                "volume": {"percent": volume, "controllable": volume is not None},
                "audio": {"input": playing.get("format"), "output": playing.get("output"),
                          "bitrate": playing.get("bitrate"), "transport_rate": playing.get("transport_rate")}
                         if playing else None}
    bridge_vol = mi.get("volume") if bridge_running and type(mi.get("volume")) is int else None
    panel_volume = bridge_vol if bridge_vol is not None else (mixer(env) if bridge_running else None)
    return {"speaker": speaker, "host_ip": air_local or lan_ip(air_peer), "air_mode": mode, "playing": playing,
            "playback_controls": controls,
            "lansync": data.get("lansync"),
            "receivers": [
                {"name": speaker, "protocol": "AirPlay 1" if mode == "classic" else "AirPlay 2",
                 "running": air_running, "connected": air_live,
                 "sender": air.get("sender") if air_live else None,
                 "ip": air_peer},
                {"name": speaker + " MiPlay", "protocol": "小米妙播",
                 "running": mi.get("advertising") is True, "connected": mi_live,
                 "sender": (mi.get("source_name") or mi.get("peer")) if mi_live else None,
                 "ip": mi.get("peer") if mi_live else None},
                {"name": speaker + " DLNA", "protocol": "DLNA",
                 "running": dlna.get("enabled") is True, "connected": dlna_live,
                 "sender": dlna.get("peer") if dlna_live else None}],
            "audio": {"name": audio_name(card), "card": card, "device": device,
                      "control": env.get("ALSA_MIXER", "Headphone"),
                      "volume": panel_volume}}


def read_body():
    size = int(os.environ.get("CONTENT_LENGTH", "0"))
    if not 1 <= size <= 2048 or os.environ.get("CONTENT_TYPE", "").split(";")[0] != "application/json":
        raise ValueError
    data = json.loads(sys.stdin.buffer.read(size))
    if not isinstance(data, dict):
        raise ValueError
    return data


def rename(data):
    name, mode = data.get("name"), data.get("air_mode")
    if not isinstance(name, str) or mode not in ("classic", "airplay2"):
        raise ValueError
    name = name.strip()
    if not name or len(name.encode()) > 48 or any(ord(c) < 32 or ord(c) == 127 for c in name):
        raise ValueError
    records = inspect()
    if any(not records.get(service, (False, {}))[0] for service in (AIRPLAY, BRIDGE)):
        raise OSError("receiver unavailable")
    STATE.mkdir(parents=True, exist_ok=True)
    lock_path = STATE / "settings.lock"
    import fcntl
    with lock_path.open("a", encoding="utf-8") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        settings_file = STATE / "settings.json"
        previous = settings_file.read_bytes() if settings_file.exists() else None
        write_state("settings.json", json.dumps({"name": name, "air_mode": mode}, ensure_ascii=False).encode())
        try:
            docker("restart", "-t", "4", AIRPLAY, BRIDGE, timeout=18)
        except (OSError, subprocess.SubprocessError):
            if previous is None:
                settings_file.unlink(missing_ok=True)
            else:
                write_state("settings.json", previous)
            try:
                docker("restart", "-t", "4", AIRPLAY, BRIDGE, timeout=18)
            except (OSError, subprocess.SubprocessError):
                pass
            raise


def write_state(name, value):
    temp = None
    try:
        with tempfile.NamedTemporaryFile(dir=STATE, delete=False) as file:
            temp = Path(file.name)
            file.write(value)
        os.replace(temp, STATE / name)
    finally:
        if temp is not None:
            temp.unlink(missing_ok=True)


def cover():
    try:
        with (STATE / "air-cover").open("rb") as stream:
            data = stream.read(5 * 1024 * 1024 + 1)
    except OSError:
        data = b""
    mime = "image/png" if data.startswith(b"\x89PNG\r\n\x1a\n") else "image/jpeg" if data.startswith(b"\xff\xd8\xff") else ""
    if not mime or len(data) > 5 * 1024 * 1024:
        send("404 Not Found", {"error": "暂无封面"})
    else:
        reply("200 OK", mime, data)


def logs():
    output = {}
    for name in (AIRPLAY, BRIDGE):
        try:
            output[name] = docker("logs", "--timestamps", "--tail", "50", name,
                                  stderr=subprocess.STDOUT)[-16000:]
        except (OSError, subprocess.SubprocessError):
            output[name] = ""
    return output


def main():
    method = os.environ.get("REQUEST_METHOD", "GET")
    uri = os.environ.get("REQUEST_URI", "").partition("?")[0]
    path = uri.partition("/index.cgi")[2] if "/index.cgi" in uri else os.environ.get("PATH_INFO", "/")
    static = {"": ("index.html", "text/html"), "/": ("index.html", "text/html"),
              "/panel.js": ("panel.js", "application/javascript"), "/panel.css": ("panel.css", "text/css")}
    if method == "GET" and path in static:
        file, mime = static[path]
        reply("200 OK", mime+"; charset=utf-8", (UI / file).read_bytes())
    elif method == "GET" and path == "/state":
        send("200 OK", current_state())
    elif method == "GET" and path == API_PATH + "/playback":
        send("200 OK", current_state(api=True))
    elif method == "GET" and path == "/cover":
        cover()
    elif method == "GET" and path == "/logs":
        send("200 OK", logs())
    elif (method == "POST" and path in ("/volume", "/settings", "/playback", "/lansync", API_PATH + "/playback/commands")
          or method == "PUT" and path == API_PATH + "/volume"):
        action_path = {API_PATH + "/playback/commands": "/playback", API_PATH + "/volume": "/volume"}.get(path, path)
        if os.environ.get("HTTP_X_DUALCAST_ACTION") != action_path[1:] or os.environ.get("HTTP_SEC_FETCH_SITE") == "cross-site":
            send("403 Forbidden", {"error": "请从飞牛应用页面操作。"})
            return
        try:
            data = read_body()
            if action_path == "/playback":
                control_playback(data)
                return
            if action_path == "/lansync":
                control_lansync(data)
                return
            if path == "/settings":
                rename(data)
                send("200 OK", {"ok": True})
                return
            level = data.get("volume")
            if type(level) is not int or not 0 <= level <= 100:
                raise ValueError
            result = mixer(inspect().get(BRIDGE, (False, {}))[1], level)
            if result is None:
                raise OSError("ALSA mixer unavailable")
            air = persisted("air.json", 8192)
            try:
                if air.get("active") and air.get("mode") == "airplay2" and air.get("stream") != "Classic":
                    write_state("air-volume-request", f"{result}\n".encode("ascii"))
                elif not air.get("active"):
                    request = Request("http://127.0.0.1:18492/api/miplay/volume-notify", method="POST")
                    with OPENER.open(request, timeout=0.5):
                        pass
            except OSError as error:
                print(f"Could not notify casting source of volume change: {error}", file=sys.stderr)
            send("200 OK", {"volume": result})
        except ValueError:
            message = "不支持的播放操作。" if action_path == "/playback" else "请检查名称、协议或音量。名称最多 48 字节。"
            send("400 Bad Request", {"error": message})
        except (OSError, subprocess.SubprocessError):
            message = "无法发送播放操作，请确认投放仍在连接。" if action_path == "/playback" else "接收服务暂时不可用，请查看日志。"
            send("503 Service Unavailable", {"error": message})
    else:
        send("404 Not Found", {"error": "无法找到该页面。"})


if __name__ == "__main__":
    main()
