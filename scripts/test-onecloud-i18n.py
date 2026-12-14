#!/usr/bin/env python3
"""Check prepared translations, built language registries and packaged switching.

Run --frontend DIR after building, or add --source-only before building.
Run --image IMAGE --chromium EXECUTABLE to test a disposable packaged server.
"""

import argparse
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
from tempfile import TemporaryDirectory
import time
from urllib.error import HTTPError, URLError
from urllib.parse import urlsplit
from urllib.request import Request, urlopen


CJK = re.compile(r"[\u3400-\u9fff]")
REGISTRY = re.compile(r"/lang/([^/\"'\\\s]+)/(?P<kind>index\.json|entry\.ts)")
REQUIRED_LABELS = ("transcode_output_resolution", "transcode_hwaccel", "transcode_rate_policy")


def require(condition, message):
    if not condition:
        raise ValueError(message)


def read_json(path):
    require(path.is_file() and not path.is_symlink(), "Missing regular JSON file: " + str(path))
    value = json.loads(path.read_text())
    require(isinstance(value, dict), "Expected a JSON object: " + str(path))
    return value


def check_source(frontend):
    root = frontend / "src/lang"
    require(root.is_dir() and not root.is_symlink(), "Missing prepared language directory")
    locales = sorted(p.name for p in root.iterdir() if p.is_dir() and not p.is_symlink())
    require({"en", "zh-CN"}.issubset(locales), "Prepared source must include en and zh-CN")
    provenance = read_json(frontend / "I18N_PROVENANCE.json")
    recorded = provenance.get("locales")
    require(provenance.get("schema") == 1 and isinstance(recorded, list)
            and all(isinstance(locale, str) for locale in recorded) and sorted(recorded) == locales,
            "Prepared source languages differ from the complete pinned input")
    for locale in locales:
        directory = root / locale
        index = read_json(directory / "index.json")
        require(isinstance(index.get("lang"), str) and index["lang"].strip(),
                "Missing language menu label: " + locale)
        entry = directory / "entry.ts"
        require(entry.is_file() and not entry.is_symlink() and entry.stat().st_size > 0,
                "Missing generated dictionary entry: " + locale)
    english = read_json(root / "en/settings.json")
    chinese = read_json(root / "zh-CN/settings.json")
    for key in REQUIRED_LABELS:
        require(isinstance(english.get(key), str) and english[key].strip() and not CJK.search(english[key]),
                "Missing English setting label: " + key)
        require(isinstance(chinese.get(key), str) and CJK.search(chinese[key]),
                "Missing Chinese setting label: " + key)
    options = chinese.get("transcode_hwaccels", {})
    require(isinstance(options, dict), "Chinese hardware-acceleration options are not an object")
    cpu = options.get("none", "")
    require(isinstance(cpu, str) and CJK.search(cpu) and "CPU" in cpu,
            "Chinese software-encoder option is missing")
    return locales


def check_dist(dist, locales):
    require((dist / "index.html").is_file(), "Missing built frontend index.html")
    registries = {"index.json": set(), "entry.ts": set()}
    matched = []
    variants = {}
    for path in sorted((dist / "assets").glob("*.js")):
        require(not path.is_symlink(), "Unexpected symlink in built assets")
        content = path.read_text().replace("\\/", "/")
        found = list(REGISTRY.finditer(content))
        if found:
            matched.append(path.name)
            variant = "legacy" if "legacy" in path.name else "modern"
            variants.setdefault(variant, {"index.json": set(), "entry.ts": set()})
        for match in found:
            registries[match.group("kind")].add(match.group(1))
            variants[variant][match.group("kind")].add(match.group(1))
    for kind, present in registries.items():
        require(set(locales).issubset(present),
                "Built " + kind + " registry misses languages: " + ", ".join(sorted(set(locales) - present)))
    for variant, entries in variants.items():
        for kind, present in entries.items():
            require(set(locales).issubset(present),
                    variant + " " + kind + " registry misses languages: " +
                    ", ".join(sorted(set(locales) - present)))
    return {"built_locales": locales, "language_registry_assets": matched}


def command_output(*args):
    return subprocess.check_output(args, text=True).strip()


def api(base, route, data=None, token=""):
    request = Request(base + route,
                      data=None if data is None else json.dumps(data).encode(),
                      headers={"Content-Type": "application/json", "Authorization": token})
    try:
        with urlopen(request, timeout=20) as response:
            value = json.load(response)
    except HTTPError as error:
        raise ValueError("Acceptance API HTTP status " + str(error.code) + " for " + route) from None
    require(value.get("code") == 200, "Acceptance API rejected " + route)
    return value.get("data")


def setup_server(base):
    deadline = time.monotonic() + 45
    while True:
        try:
            state = api(base, "/api/public/init_status")
            break
        except (URLError, ConnectionResetError):
            if time.monotonic() >= deadline:
                raise
            time.sleep(.25)
    require(state == {"initialized": False}, "Acceptance server must have fresh private data")
    credentials = {"username": "admin", "password": secrets.token_urlsafe(24)}
    api(base, "/api/public/init/setup", credentials)
    return api(base, "/api/auth/login", credentials)["token"]


def check_browser(base, token, chromium):
    from playwright.sync_api import sync_playwright

    failures, errors = [], []
    with sync_playwright() as playwright:
        browser = playwright.chromium.launch(executable_path=chromium,
                                             args=["--disable-dev-shm-usage"])
        try:
            context = browser.new_context(locale="en-US", viewport={"width": 1280, "height": 900})
            context.add_init_script("localStorage.setItem('token', " + json.dumps(token) + ");"
                                    "if (localStorage.getItem('lang') === null) localStorage.setItem('lang', 'en');")
            page = context.new_page()
            page.set_default_timeout(30000)

            def response_received(response):
                url = urlsplit(response.url)
                if (url.netloc == urlsplit(base).netloc and url.path.endswith((".js", ".json"))
                        and response.status >= 400):
                    failures.append((Path(url.path).name, response.status))

            page.on("response", response_received)
            page.on("pageerror", lambda error: errors.append(str(error)))
            page.on("console", lambda message: errors.append(message.text)
                    if message.type == "error" and "dictionary" in message.text.lower() else None)
            page.goto(base + "/@manage/settings/transcode", wait_until="domcontentloaded")
            resolution = page.locator('label[for="transcode_output_resolution"]')
            hardware = page.locator('label[for="transcode_hwaccel"]')
            resolution.wait_for()
            page.wait_for_function("""() => document.querySelector('label[for="transcode_output_resolution"]')
                ?.textContent.trim() === 'Output resolution limit'""")

            def switch_language(language, code):
                # On the desktop management layout the only visible menu SVG
                # is SwitchLanguageWhite; select controls are button/listbox.
                trigger = page.locator("svg[aria-haspopup]:visible")
                require(trigger.count() == 1, "Expected one visible management language menu")
                trigger.click()
                page.get_by_role("menuitem", name=language, exact=True).click()
                page.wait_for_function("code => localStorage.getItem('lang') === code", arg=code)

            switch_language(re.compile(r"简体中文|中文.*简体|Chinese.*Simplified", re.I), "zh-CN")
            page.wait_for_function("""() => /[\\u3400-\\u9fff]/.test(
                document.querySelector('label[for="transcode_output_resolution"]')?.textContent || '')""")
            require(CJK.search(hardware.inner_text()), "Hardware acceleration label stayed in English")
            control = hardware.locator("xpath=..").locator('[aria-haspopup="listbox"], [role="combobox"]')
            require(control.count() == 1, "Expected one hardware-acceleration select")
            control.click()
            software = page.get_by_role("option", name=re.compile("CPU"))
            software.first.wait_for(state="visible")
            require(software.count() == 1 and CJK.search(software.inner_text()),
                    "Software encoder option stayed in English")
            page.keyboard.press("Escape")
            page.reload(wait_until="domcontentloaded")
            resolution.wait_for()
            page.wait_for_function("""() => localStorage.getItem('lang') === 'zh-CN' &&
                /[\\u3400-\\u9fff]/.test(document.querySelector(
                    'label[for="transcode_output_resolution"]')?.textContent || '')""")
            switch_language("English", "en")
            page.wait_for_function("""() => document.querySelector('label[for="transcode_output_resolution"]')
                ?.textContent.trim() === 'Output resolution limit'""")
            page.reload(wait_until="domcontentloaded")
            resolution.wait_for()
            page.wait_for_function("""() => localStorage.getItem('lang') === 'en' &&
                document.querySelector('label[for="transcode_output_resolution"]')
                    ?.textContent.trim() === 'Output resolution limit'""")
            require(not failures, "Packaged language/assets returned HTTP errors: " + repr(failures))
            require(not errors, "Packaged language switching raised browser errors: " + repr(errors))
            return {"packaged_language_switching": True, "switches": ["en", "zh-CN", "en"],
                    "reload_persistence": True, "translated_transcode_controls": True,
                    "language_asset_http_errors": failures}
        finally:
            browser.close()


def check_image(image, chromium):
    with TemporaryDirectory(prefix="openlist-i18n-") as temporary:
        state = Path(temporary) / "state"
        state.mkdir()
        container = command_output("docker", "run", "--rm", "--pull=never", "--platform", "linux/arm/v7",
                                   "--entrypoint", "/opt/openlist/openlist", "--user", f"{os.getuid()}:{os.getgid()}",
                                   "--mount", f"type=bind,src={state},dst=/state",
                                   "-p", "127.0.0.1::5244", "-d", image, "--data", "/state", "server")
        require(re.fullmatch(r"[0-9a-f]{12,64}", container), "Docker returned an invalid acceptance container ID")
        try:
            base = "http://" + command_output("docker", "port", container, "5244/tcp")
            token = setup_server(base)
            return check_browser(base, token, chromium)
        finally:
            subprocess.run(["docker", "stop", "--timeout", "5", container], check=True,
                           stdout=subprocess.DEVNULL, timeout=20)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    target = parser.add_mutually_exclusive_group(required=True)
    target.add_argument("--frontend", type=Path, help="prepared frontend checkout with dist after building")
    target.add_argument("--image", help="packaged ARMv7 image already available in Docker")
    parser.add_argument("--source-only", action="store_true", help="check language input before building frontend")
    parser.add_argument("--chromium", help="Chromium executable for packaged language-switching checks")
    args = parser.parse_args()
    if args.frontend:
        require(not args.chromium, "--chromium is only used with --image")
        locales = check_source(args.frontend)
        result = {"source_locales": locales, "prepared_source_verified": True}
        if not args.source_only:
            result.update(check_dist(args.frontend / "dist", locales))
    else:
        require(not args.source_only and args.chromium, "--image requires --chromium")
        result = check_image(args.image, args.chromium)
    print(json.dumps(result, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
