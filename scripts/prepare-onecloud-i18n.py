#!/usr/bin/env python3
"""Prepare pinned, offline translations for a fresh OneCloud frontend tree."""

import argparse
import hashlib
import json
from pathlib import Path
import re
import tarfile


ROOT = Path(__file__).resolve().parent.parent
LOCALE = re.compile(r"[a-z]{2,3}(?:-[A-Za-z0-9]{2,8})*\Z")


def require(condition, message):
    if not condition:
        raise ValueError(message)


def sha256(path):
    result = hashlib.sha256()
    with path.open("rb") as source:
        for block in iter(lambda: source.read(1024 * 1024), b""):
            result.update(block)
    return result.hexdigest()


def object_pairs(pairs):
    result = {}
    for key, value in pairs:
        require(key not in result, "Duplicate translation key: " + key)
        result[key] = value
    return result


def dictionary(data, *, strict=False):
    # Existing upstream JSON can repeat keys. Match JSON.parse/Vite's last-key
    # semantics while keeping our own metadata and overlays strict.
    result = json.loads(data, object_pairs_hook=object_pairs if strict else None)
    require(isinstance(result, dict), "Translation dictionary must be an object")
    return result


def merge(original, overlay, location=""):
    result = dict(original)
    for key, value in overlay.items():
        path = location + "." + key if location else key
        if key in result:
            require(type(result[key]) is type(value), "Translation type mismatch: " + path)
        if isinstance(value, dict):
            result[key] = merge(result.get(key, {}), value, path)
        else:
            require(isinstance(value, str), "Override must contain text: " + path)
            result[key] = value
    return result


def prepare(frontend, bundle):
    metadata = dictionary((bundle / "provenance.json").read_bytes(), strict=True)
    require(metadata.get("schema") == 1, "Unknown translation input schema")
    name = metadata["source_archive"]
    require(Path(name).name == name, "Invalid translation archive name")
    archive = bundle / name
    require(archive.is_file() and not archive.is_symlink(), "Missing translation archive")
    require(archive.stat().st_size == metadata["source_archive_bytes"], "Translation archive size changed")
    require(sha256(archive) == metadata["source_archive_sha256"], "Translation archive digest changed")
    lang = frontend / "src/lang"
    require(lang.is_dir() and not lang.is_symlink(), "Missing frontend language seed")
    require({p.name for p in lang.iterdir()} == {"en"}, "Frontend language tree must be a fresh English seed")
    english = lang / "en"
    require(english.is_dir() and not english.is_symlink(), "Invalid English language seed")
    files = {p.name for p in english.glob("*.json")}
    require("index.json" in files and (english / "entry.ts").is_file() and
            not (english / "entry.ts").is_symlink(), "Incomplete English language seed")
    for name in files:
        require(not (english / name).is_symlink(), "Language seed cannot contain symlinks")
        dictionary((english / name).read_bytes())

    translations, locales, total, generated = {}, {"en"}, 0, 0
    with tarfile.open(archive, "r:gz") as source:
        for member in source:
            name = member.name
            while name.startswith("./"):
                name = name[2:]
            if member.isdir() and name.rstrip("/") in ("", "."):
                continue
            parts = name.rstrip("/").split("/")
            require(parts and LOCALE.fullmatch(parts[0]), "Invalid translation locale path")
            if member.isdir():
                require(len(parts) == 1, "Unexpected translation directory")
                continue
            require(member.isfile() and len(parts) == 2,
                    "Unexpected translation archive member: " + name)
            require(parts[0] != "en" and name not in translations, "Duplicate or replacement English dictionary")
            total += member.size
            require(member.size <= 4 * 1024 * 1024 and total <= 64 * 1024 * 1024,
                    "Translation archive exceeds size limits")
            if parts[1] == "entry.ts":
                # Always regenerate entries from the pinned frontend template;
                # the official source archive's older generated code is unused.
                generated += 1
                continue
            require(parts[1] in files, "Unexpected translation dictionary: " + name)
            raw = source.extractfile(member).read()
            dictionary(raw)
            translations[name] = raw
            locales.add(parts[0])
    require(len(translations) == metadata["source_dictionary_files"], "Incomplete translation archive")
    require(generated == metadata.get("source_generated_entries", 0), "Unexpected generated entries")
    require("zh-CN" in locales, "Simplified Chinese translation is required")
    require(all(locale + "/index.json" in translations for locale in locales - {"en"}),
            "A locale has no language menu entry")
    for name, raw in translations.items():
        target = lang / name
        target.parent.mkdir(mode=0o755, exist_ok=True)
        target.parent.chmod(0o755)
        target.write_bytes(raw)
        target.chmod(0o644)

    overrides = {}
    directory = bundle / "overrides"
    if directory.exists():
        for path in sorted(directory.rglob("*.json")):
            require(path.is_file() and not path.is_symlink(), "Invalid translation override")
            relative = path.relative_to(directory)
            require(len(relative.parts) == 2 and relative.parts[0] in locales and relative.name in files,
                    "Override does not match a known dictionary: " + str(relative))
            target = lang / relative
            base = dictionary(target.read_bytes()) if target.exists() else dictionary((english / relative.name).read_bytes())
            result = merge(base, dictionary(path.read_bytes(), strict=True))
            target.write_text(json.dumps(result, ensure_ascii=False, indent=2) + "\n")
            target.chmod(0o644)
            overrides[relative.as_posix()] = sha256(path)
    record = {**metadata, "locales": sorted(locales), "dictionary_files": sorted(files), "overrides": overrides}
    provenance = frontend / "I18N_PROVENANCE.json"
    provenance.write_text(json.dumps(record, ensure_ascii=False, indent=2) + "\n")
    provenance.chmod(0o644)
    return record


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("frontend", type=Path)
    args = parser.parse_args()
    record = prepare(args.frontend, ROOT / "config/onecloud-i18n")
    print(json.dumps({"locales": record["locales"], "source_archive_sha256": record["source_archive_sha256"]}))


if __name__ == "__main__":
    main()
