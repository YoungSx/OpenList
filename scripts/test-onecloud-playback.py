#!/usr/bin/env python3
"""Exercise the packaged server with a private, disposable media library."""

import argparse
import json
import os
from pathlib import Path
import secrets
import subprocess
from tempfile import TemporaryDirectory
import time
from urllib.error import HTTPError, URLError
from urllib.parse import urljoin, urlsplit
from urllib.request import Request, urlopen


def output(*args):
    return subprocess.check_output(args, text=True).strip()


def fetch(url, data=None, token=""):
    request = Request(url, data=None if data is None else json.dumps(data).encode(),
                      headers={"Content-Type": "application/json", "Authorization": token})
    with urlopen(request, timeout=30) as response:
        return response.read()


def playlist_urls(manifest):
    return [line for line in manifest.decode().splitlines() if line and not line.startswith("#")]


def check_media(directory, manifest, payloads):
    names = [f"segment-{index}.ts" for index in range(len(payloads))]
    for name, payload in zip(names, payloads, strict=True):
        assert payload[:1] == b"\x47" and len(payload) % 188 == 0
        (directory / name).write_bytes(payload)
    segments = iter(names)
    local = directory / "index.m3u8"
    local.write_text("\n".join(line if not line or line.startswith("#") else next(segments)
                               for line in manifest.decode().splitlines()) + "\n")
    subprocess.run(["ffmpeg", "-nostdin", "-v", "error", "-xerror", "-i", local,
                    "-map", "0:v:0", "-map", "0:a:0", "-f", "null", "-"],
                   check=True, timeout=30)
    frames = json.loads(output("ffprobe", "-v", "error", "-show_frames", "-show_entries",
                              "frame=media_type,best_effort_timestamp_time,nb_samples",
                              "-of", "json", local))["frames"]
    video = [float(f["best_effort_timestamp_time"]) for f in frames if f["media_type"] == "video"]
    audio_samples = sum(f["nb_samples"] for f in frames if f["media_type"] == "audio")
    assert len(video) == 282
    assert all(abs(current - previous - .04) < .0005
               for previous, current in zip(video, video[1:]))
    assert abs(audio_samples / 48000 - 11.28) < .15
    # Probe each TS directly so the playlist demuxer cannot adjust a seam.
    audio_dts = []
    for name in names:
        packets = json.loads(output("ffprobe", "-v", "error", "-select_streams", "a:0",
                                    "-show_packets", "-show_entries", "packet=dts",
                                    "-of", "json", directory / name))["packets"]
        assert packets, name
        audio_dts.extend(int(packet["dts"]) for packet in packets)
    # Audio uses a 90 kHz TS clock and 1024 samples per 48 kHz AAC packet.
    assert all(0 < current - previous <= 1920
               for previous, current in zip(audio_dts, audio_dts[1:]))


def check_browser(base, token, chromium):
    from playwright.sync_api import sync_playwright

    ready = """() => {
        const video = document.querySelector("video");
        return video?.readyState >= 2 && video.videoWidth === 320 && Math.abs(video.duration - 11.28) < .15;
    }"""
    play = """async () => {
        const video = document.querySelector("video");
        video.muted = true;
        await video.play();
    }"""
    responses = []
    with sync_playwright() as playwright:
        browser = playwright.chromium.launch(executable_path=chromium,
            args=["--disable-dev-shm-usage", "--autoplay-policy=no-user-gesture-required"])
        try:
            context = browser.new_context()
            context.add_init_script("localStorage.setItem('token', " + json.dumps(token) + ")")
            page = context.new_page()
            page.on("response", lambda response: responses.append(
                (Path(urlsplit(response.url).path).name, response.status))
                if "/tc/" in urlsplit(response.url).path else None)
            page.goto(base + "/acceptance", wait_until="domcontentloaded")
            page.get_by_text("browser01.mp4", exact=True).click()
            page.wait_for_function(ready)
            page.evaluate(play)
            page.wait_for_function("document.querySelector('video').currentTime > .3")
            for at in (9.4, 1.2):
                page.evaluate("""at => {
                    const video = document.querySelector("video");
                    video.pause();
                    video.currentTime = at;
                }""", at)
                page.wait_for_function("""at => {
                    const video = document.querySelector("video");
                    return video && !video.seeking && video.readyState >= 2 &&
                        Math.abs(video.currentTime - at) < .15;
                }""", arg=at)
                page.evaluate(play)
                page.wait_for_function("at => document.querySelector('video').currentTime > at + .25", arg=at)
            assert page.evaluate("""() => {
                const video = document.querySelector("video");
                return !video.error && Math.abs(video.duration - 11.28) < .15 &&
                    video.getVideoPlaybackQuality().totalVideoFrames > 10;
            }""")
            assert ("master.m3u8", 200) in responses and ("seg-4.ts", 200) in responses
            page.evaluate("window.previousVideo = document.querySelector('video')")
            page.locator(".art-control-next-button").click(force=True)
            page.wait_for_url("**/browser02.mp4**")
            page.wait_for_function("window.previousVideo && !window.previousVideo.isConnected")
            page.wait_for_function(ready)
            page.evaluate(play)
            page.wait_for_function("document.querySelector('video').currentTime > .3")
            assert responses.count(("master.m3u8", 200)) >= 2
            print("Chromium HLS passed: playback, seeks and adjacent video replacement")
        finally:
            browser.close()


def check_playback(container, directory, chromium):
    base = "http://" + output("docker", "port", container, "5244/tcp")
    token = ""

    def api(route, data=None):
        response = json.loads(fetch(base + route, data, token))
        assert response["code"] == 200, (route, response["code"])
        return response.get("data")

    deadline = time.monotonic() + 30
    while True:
        try:
            ready = api("/api/public/init_status")
            break
        except (URLError, ConnectionResetError):
            if time.monotonic() >= deadline:
                raise
            time.sleep(.25)
    assert ready == {"initialized": False}
    credentials = {"username": "admin", "password": secrets.token_urlsafe(24)}
    api("/api/public/init/setup", credentials)
    token = api("/api/auth/login", credentials)["token"]
    assert b"<html" in fetch(base + "/").lower()
    values = {
        "media_enabled": "true", "transcode_enabled": "true", "transcode_min_size_gb": "0",
        "transcode_min_bitrate_mbps": "0", "transcode_source_codecs": "h264",
        "transcode_source_extensions": "mp4", "transcode_output_resolution": "1920x1080",
        "transcode_ffprobe_path": "/state/reject-ffprobe",
        "transcode_output_bitrate": "600k", "transcode_segment_duration": "2",
        "transcode_chunk_duration_sec": "4", "transcode_chunk_prefetch": "false",
        "transcode_hwaccel": "none", "transcode_cache_path": "/state/transcode",
    }
    settings = api("/api/admin/setting/get?keys=" + ",".join(values))
    assert {item["key"] for item in settings} == set(values)
    for item in settings:
        item["value"] = values[item["key"]]
    api("/api/admin/setting/save", settings)
    api("/api/admin/storage/create", {"mount_path": "/acceptance", "driver": "Local",
                                    "addition": json.dumps({"root_folder_path": "/fixtures"})})
    job = api("/api/fs/transcode/play", {"path": "/acceptance/sample.mp4"})
    assert job["transcode"] and job["profile"] == "1080p"
    master = job["master_url"]
    assert urlsplit(master).netloc == urlsplit(base).netloc
    child, = playlist_urls(fetch(master))
    playlist = urljoin(master, child)
    manifest = fetch(playlist)
    # With no source probe, the EVENT playlist grows until FFmpeg completes.
    deadline = time.monotonic() + 60
    while b"#EXT-X-ENDLIST" not in manifest:
        assert time.monotonic() < deadline, "whole-file HLS did not complete"
        time.sleep(.5)
        manifest = fetch(playlist)
    assert not (directory / "state" / "ffprobe-called").exists(), "playback ran ffprobe"
    urls = [urljoin(playlist, segment) for segment in playlist_urls(manifest)]
    durations = [float(line.split(":", 1)[1].split(",")[0])
                 for line in manifest.decode().splitlines() if line.startswith("#EXTINF:")]
    assert len(urls) == 6 and b"#EXT-X-ENDLIST" in manifest
    assert durations[:5] == [2] * 5 and abs(durations[5] - 1.28) < .001
    first, second, tail = (fetch(urls[i]) for i in (0, 1, 5))
    assert fetch(urls[0]) == first
    payloads = [first, second, *(fetch(urls[i]) for i in (2, 3, 4)), tail]
    check_media(directory, manifest, payloads)
    request = {"path": "/acceptance/cancel.mp4"}
    cancelled = api("/api/fs/transcode/play", request)
    cancel_master = cancelled["master_url"]
    api("/api/admin/transcode/cancel", {"job_id": cancelled["job_id"]})
    status = json.loads(fetch(urljoin(cancel_master, "status")))
    assert status["status"] == "cancelled"
    reopened = api("/api/fs/transcode/play", request)
    assert reopened["transcode"] and reopened["job_id"] != cancelled["job_id"]
    api("/api/admin/transcode/cancel", {"job_id": reopened["job_id"]})
    print("HLS passed: 282 frames, six segments, seek, cache hit, cancel and reopen")
    if chromium:
        check_browser(base, token, chromium)


def main(image, chromium):
    # The shared producer uses only Python's standard library. The SDK stays an
    # optional read-only mount and ordinary software playback needs no devices.
    subprocess.run(["docker", "run", "--rm", "--pull=never", "--platform", "linux/arm/v7",
                    "--entrypoint", "/usr/bin/python3", image, "-c",
                    "import argparse,ctypes,fcntl,fractions,json,math,pathlib,runpy,"
                    "shutil,signal,struct,subprocess,tempfile,time"], check=True, timeout=20)
    with TemporaryDirectory(prefix="openlist-playback-") as temp:
        directory = Path(temp)
        state, media = directory / "state", directory / "media"
        state.mkdir()
        media.mkdir()
        reject_probe = state / "reject-ffprobe"
        reject_probe.write_text("#!/bin/sh\ntouch /state/ffprobe-called\nkill -KILL $$\n")
        reject_probe.chmod(0o755)
        subprocess.run(["ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i",
                        "testsrc2=size=320x180:rate=25", "-f", "lavfi", "-i",
                        "sine=frequency=997:sample_rate=48000", "-t", "11.28",
                        "-c:v", "libx264", "-preset", "ultrafast", "-g", "25", "-bf", "0",
                        "-c:a", "aac", media / "sample.mp4"], check=True, timeout=20)
        (media / "cancel.mp4").hardlink_to(media / "sample.mp4")
        if chromium:
            for name in ("browser01.mp4", "browser02.mp4"):
                (media / name).hardlink_to(media / "sample.mp4")
        container = output("docker", "run", "--rm", "--pull=never", "--platform", "linux/arm/v7",
                           "--entrypoint", "/opt/openlist/openlist", "--user", f"{os.getuid()}:{os.getgid()}",
                           "--mount", f"type=bind,src={state},dst=/state",
                           "--mount", f"type=bind,src={media},dst=/fixtures,readonly",
                           "-p", "127.0.0.1::5244", "-d", image, "--data", "/state", "server")
        try:
            check_playback(container, directory, chromium)
        except HTTPError as error:
            raise RuntimeError(f"unexpected playback HTTP status {error.code}") from None
        finally:
            subprocess.run(["docker", "stop", "--timeout", "5", container],
                           stdout=subprocess.DEVNULL, check=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("image")
    parser.add_argument("--chromium", help="also test the embedded player with this Chromium executable")
    args = parser.parse_args()
    main(args.image, args.chromium)
