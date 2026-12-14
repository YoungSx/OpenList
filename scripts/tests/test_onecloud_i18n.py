import hashlib
import importlib.util
import io
import json
from pathlib import Path
import tarfile
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[2]
spec = importlib.util.spec_from_file_location("onecloud_i18n", ROOT / "scripts/prepare-onecloud-i18n.py")
i18n = importlib.util.module_from_spec(spec)
spec.loader.exec_module(i18n)


class TranslationPreparationTest(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.frontend = self.root / "frontend"
        self.english = self.frontend / "src/lang/en"
        self.english.mkdir(parents=True)
        (self.english / "index.json").write_text('{"lang":"English"}')
        (self.english / "global.json").write_text('{"hello":"Hello","new_key":"New"}')
        (self.english / "entry.ts").write_text("export const dict = {}\n")
        self.bundle = self.root / "bundle"
        self.bundle.mkdir()

    def archive(self, entries):
        archive = self.bundle / "translations.tar.gz"
        with tarfile.open(archive, "w:gz") as target:
            for name, data, kind in entries:
                member = tarfile.TarInfo(name)
                member.type = kind
                member.size = len(data) if kind == tarfile.REGTYPE else 0
                if kind == tarfile.SYMTYPE:
                    member.linkname = "/outside"
                target.addfile(member, io.BytesIO(data) if member.size else None)
        metadata = {"schema": 1, "source_archive": archive.name,
                    "source_archive_sha256": hashlib.sha256(archive.read_bytes()).hexdigest(),
                    "source_archive_bytes": archive.stat().st_size,
                    "source_dictionary_files": sum(not name.endswith("/entry.ts") for name, _, _ in entries),
                    "source_generated_entries": sum(name.endswith("/entry.ts") for name, _, _ in entries)}
        (self.bundle / "provenance.json").write_text(json.dumps(metadata))
        return archive

    def valid_archive(self):
        return self.archive([("./zh-CN/index.json", '{"lang":"简体中文"}'.encode(), tarfile.REGTYPE),
                             ("./zh-CN/global.json", '{"hello":"你好"}'.encode(), tarfile.REGTYPE)])

    def test_pinned_translations_keep_english_and_apply_typed_overrides(self):
        self.valid_archive()
        overlay = self.bundle / "overrides/zh-CN"
        overlay.mkdir(parents=True)
        (overlay / "global.json").write_text('{"custom":"自有功能"}')
        record = i18n.prepare(self.frontend, self.bundle)
        self.assertEqual(record["locales"], ["en", "zh-CN"])
        self.assertEqual(json.loads((self.english / "global.json").read_text()),
                         {"hello": "Hello", "new_key": "New"})
        self.assertEqual(json.loads((self.frontend / "src/lang/zh-CN/global.json").read_text()),
                         {"hello": "你好", "custom": "自有功能"})
        self.assertIn("zh-CN/global.json", record["overrides"])

    def test_changed_archive_bytes_fail_before_installing_locales(self):
        archive = self.valid_archive()
        archive.write_bytes(archive.read_bytes() + b"changed")
        with self.assertRaisesRegex(ValueError, "size changed"):
            i18n.prepare(self.frontend, self.bundle)
        self.assertEqual({p.name for p in self.english.parent.iterdir()}, {"en"})

    def test_wrong_archive_digest_fails(self):
        self.valid_archive()
        path = self.bundle / "provenance.json"
        metadata = json.loads(path.read_text())
        metadata["source_archive_sha256"] = "0" * 64
        path.write_text(json.dumps(metadata))
        with self.assertRaisesRegex(ValueError, "digest changed"):
            i18n.prepare(self.frontend, self.bundle)

    def test_absent_chinese_cannot_make_an_english_only_image(self):
        self.archive([("fr-FR/index.json", b'{"lang":"Francais"}', tarfile.REGTYPE)])
        with self.assertRaisesRegex(ValueError, "Chinese translation"):
            i18n.prepare(self.frontend, self.bundle)

    def test_locale_without_index_cannot_disappear_from_the_menu(self):
        self.archive([("zh-CN/global.json", b'{"hello":"Hello"}', tarfile.REGTYPE)])
        with self.assertRaisesRegex(ValueError, "language menu entry"):
            i18n.prepare(self.frontend, self.bundle)

    def test_unsafe_archive_members_are_rejected(self):
        for name, kind in (("../global.json", tarfile.REGTYPE),
                           ("zh-CN/global.json", tarfile.SYMTYPE),
                           ("zh-CN/unexpected.ts", tarfile.REGTYPE)):
            with self.subTest(name=name, kind=kind):
                self.archive([(name, b"{}", kind)])
                with self.assertRaises(ValueError):
                    i18n.prepare(self.frontend, self.bundle)

    def test_duplicate_override_keys_are_rejected(self):
        self.valid_archive()
        overlay = self.bundle / "overrides/zh-CN"
        overlay.mkdir(parents=True)
        (overlay / "global.json").write_text('{"hello":"one","hello":"two"}')
        with self.assertRaisesRegex(ValueError, "Duplicate translation key"):
            i18n.prepare(self.frontend, self.bundle)

    def test_upstream_duplicate_keys_keep_standard_json_semantics(self):
        self.valid_archive()
        (self.english / "global.json").write_text('{"hello":"old","hello":"current"}')
        i18n.prepare(self.frontend, self.bundle)
        self.assertEqual(json.loads((self.english / "global.json").read_text()), {"hello": "current"})

    def test_upstream_generated_entries_are_not_installed(self):
        self.archive([("zh-CN/index.json", '{"lang":"简体中文"}'.encode(), tarfile.REGTYPE),
                      ("zh-CN/entry.ts", b"throw new Error('old generated code')", tarfile.REGTYPE)])
        i18n.prepare(self.frontend, self.bundle)
        self.assertFalse((self.frontend / "src/lang/zh-CN/entry.ts").exists())

    def test_override_cannot_replace_a_dictionary_with_text(self):
        self.valid_archive()
        overlay = self.bundle / "overrides/zh-CN"
        overlay.mkdir(parents=True)
        (overlay / "global.json").write_text('{"hello":{"nested":"Wrong"}}')
        with self.assertRaisesRegex(ValueError, "type mismatch"):
            i18n.prepare(self.frontend, self.bundle)


if __name__ == "__main__":
    unittest.main()
