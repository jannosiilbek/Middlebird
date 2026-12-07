"""Package an existing Middlebird CLI as a signed background macOS app."""
import ctypes
import os
from pathlib import Path
import plistlib
import shutil
import subprocess
import sys
import tempfile


def package(binary, keychain, identity):
    resources = Path(__file__).resolve().parent
    destination = binary.parent / "Middlebird.app"
    with tempfile.TemporaryDirectory(dir=binary.parent) as tmp:
        bundle = Path(tmp) / destination.name
        contents = bundle / "Contents"
        (contents / "Resources").mkdir(parents=True)
        (contents / "MacOS").mkdir()
        executable = contents / "MacOS" / "middlebird"
        shutil.copyfile(binary, executable)
        executable.chmod(0o755)
        shutil.copyfile(resources / "Middlebird.icns", contents / "Resources" / "Middlebird.icns")
        info = plistlib.loads((resources / "Info.plist").read_bytes())
        info.update(CFBundleName="Middlebird", CFBundleDisplayName="Middlebird",
                    CFBundlePackageType="APPL", CFBundleExecutable="middlebird",
                    CFBundleIconFile="Middlebird.icns", LSBackgroundOnly=True)
        (contents / "Info.plist").write_bytes(plistlib.dumps(info))
        signing = ["--keychain", str(keychain), "-s", identity] if keychain.is_file() else ["-s", "-"]
        subprocess.run(["codesign", "--force", *signing, str(bundle)], check=True)
        subprocess.run(["codesign", "--verify", "--strict", str(bundle)], check=True)
        if destination.exists():
            # A running LaunchAgent can resolve its executable throughout the update.
            rename = ctypes.CDLL(None, use_errno=True).renamex_np
            if rename(os.fsencode(bundle), os.fsencode(destination), 2):  # RENAME_SWAP
                error = ctypes.get_errno()
                raise OSError(error, os.strerror(error), str(destination))
        else:
            bundle.rename(destination)


if __name__ == "__main__":
    package(Path(sys.argv[1]).resolve(), Path(sys.argv[2]), sys.argv[3])
