"""Build the skills-only plugin and the static Pages directory using an allowlist."""
import argparse
from shutil import copyfile
from html import escape
from urllib.parse import urlsplit
from pathlib import Path
from tempfile import TemporaryDirectory
from zipfile import ZIP_DEFLATED, ZipFile, ZipInfo

ROOT = Path(__file__).resolve().parents[2]
FILES = ("LICENSE", "plugin.json", "skills/middlebird-setup/SKILL.md",
         "skills/middlebird-setup/references/chatgpt.md")

def build(output, source_url=None):
    source_url = source_url or "https://github.com/jannosiilbek/Middlebird"
    u = urlsplit(source_url)
    if u.scheme != "https" or not u.hostname or u.username or u.password or u.query or u.fragment:
        raise SystemExit("Supply a public HTTPS source or release URL without credentials.")
    output.mkdir(parents=True, exist_ok=True)
    if any(output.iterdir()):
        raise SystemExit("Choose an empty output directory for Pages.")
    with ZipFile(output / "middlebird-setup.zip", "w") as archive:
        for name in FILES:
            source = ROOT / name
            if source.resolve() != source or not source.is_file():
                raise SystemExit(f"Unexpected package input: {name}")
            info = ZipInfo(name, date_time=(2020, 1, 1, 0, 0, 0))
            info.compress_type = ZIP_DEFLATED
            info.external_attr = 0o100644 << 16
            archive.writestr(info, source.read_bytes())
    page = (ROOT / "packaging/onboarding/index.html").read_text(encoding="utf-8")
    page = page.replace("{{source_url}}", escape(source_url, quote=True))
    (output / "index.html").write_text(page, encoding="utf-8")
    for asset in ("carrier-pigeon.webp", "architecture.svg", "favicon.svg", "favicon.ico",
                  "apple-touch-icon.png", "social-card.png"):
        copyfile(ROOT / "packaging/onboarding" / asset, output / asset)
    (output / ".nojekyll").touch()

def check_site(site, source_url=None):
    """Check the public bundle before a staged Pages tree is published."""
    with TemporaryDirectory() as temp:
        expected = Path(temp)
        build(expected, source_url)
        for source in sorted(expected.iterdir()):
            target = site / source.name
            if not target.is_file() or source.read_bytes() != target.read_bytes():
                raise SystemExit(f"Missing or stale Pages file: {source.name}")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path)
    parser.add_argument("--source-url", help="Reviewed, public HTTPS application source URL")
    parser.add_argument("--check", action="store_true", help="Verify the staged Pages files without changing them")
    args = parser.parse_args()
    if args.check:
        check_site(args.output, args.source_url)
    else:
        build(args.output, args.source_url)
