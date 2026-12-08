"""Verify what may be published from the application checkout."""
import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from zipfile import ZipFile

from build import build, check_site


class OnboardingTest(unittest.TestCase):
    def test_public_files_are_reproducible_and_contain_only_the_skill(self):
        with TemporaryDirectory() as temp:
            first, second = (Path(temp) / name for name in ("first", "second"))
            build(first)
            build(second)
            self.assertEqual({p.name for p in first.iterdir()}, {
                ".nojekyll", "index.html", "carrier-pigeon.webp", "architecture.svg", "middlebird-setup.zip",
                "favicon.svg", "favicon.ico", "apple-touch-icon.png", "social-card.png"
            })
            archive = first / "middlebird-setup.zip"
            self.assertEqual(archive.read_bytes(), (second / archive.name).read_bytes())
            with ZipFile(archive) as plugin:
                self.assertEqual(sorted(plugin.namelist()), [
                    "LICENSE", "plugin.json", "skills/middlebird-setup/SKILL.md",
                    "skills/middlebird-setup/references/chatgpt.md",
                ])
                manifest = json.loads(plugin.read("plugin.json"))
                skill = manifest["extensions"]["com.openai"]["onboardingSkill"]
                self.assertIn(b"name: middlebird-setup", plugin.read(skill.removeprefix("./")))

    def test_current_page_cannot_verify_with_an_old_setup_download(self):
        with TemporaryDirectory() as temp:
            site = Path(temp)
            build(site)
            check_site(site)
            with ZipFile(site / "middlebird-setup.zip", "w") as old:
                old.writestr("skills/middlebird-setup/SKILL.md", "older instructions")
            with self.assertRaisesRegex(SystemExit, "middlebird-setup.zip"):
                check_site(site)

    def test_refuses_unsafe_source_or_existing_output(self):
        with TemporaryDirectory() as temp:
            directory = Path(temp)
            for url in ("http://example.org", "https://user@example.org", "https://example.org/?token=test"):
                with self.subTest(url=url), self.assertRaises(SystemExit):
                    build(directory, url)
            self.assertEqual(list(directory.iterdir()), [])
            (directory / "existing").touch()
            with self.assertRaises(SystemExit):
                build(directory)
