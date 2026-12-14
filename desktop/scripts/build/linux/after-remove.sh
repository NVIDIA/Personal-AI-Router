#!/bin/bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Personal AI Router custom Debian post-remove. This script REPLACES electron-builder's default
# after-remove.tpl, so it must undo what after-install created (PATH symlink,
# AppArmor profile) in addition to the Personal AI Router-specific cache refresh and the
# purge-time per-user data cleanup. ${executable}/${sanitizedProductName} are
# expanded at build time; other $VARs are shell vars (left unbraced -- the macro
# expander only rewrites ${[A-Za-z]+}). No `set -e`, and a trailing `exit 0`, so a
# best-effort step never fails the removal.

# 1. Remove the PATH launcher (the dispatch wrapper after-install writes).
# Also best-effort clear any update-alternatives entry left by an older package
# layout that registered the launcher as an alternative rather than a wrapper --
# 'path' must be the registered alternative binary, not the generic symlink, see
# https://man7.org/linux/man-pages/man1/update-alternatives.1.html
if type update-alternatives >/dev/null 2>&1; then
    update-alternatives --remove '${executable}' '/opt/${sanitizedProductName}/${executable}' >/dev/null 2>&1 || true
fi
rm -f '/usr/bin/${executable}'

# 2. Unload + remove the AppArmor profile so the policy is not left enforced until
#    the next reboot. Mirror the chroot guard used in after-install -- live
#    AppArmor operations are not meaningful inside a chroot.
#    https://wiki.debian.org/AppArmor/HowToUse
APPARMOR_PROFILE_DEST='/etc/apparmor.d/${executable}'
if [ -f "$APPARMOR_PROFILE_DEST" ]; then
    if apparmor_status --enabled >/dev/null 2>&1; then
        if ! { [ -x '/usr/bin/ischroot' ] && /usr/bin/ischroot; } && hash apparmor_parser 2>/dev/null; then
            apparmor_parser --remove "$APPARMOR_PROFILE_DEST" || true
        fi
    fi
    rm -f "$APPARMOR_PROFILE_DEST"
fi

# 3. Refresh desktop/icon caches. Harmless on both remove and upgrade.
if command -v update-desktop-database >/dev/null 2>&1; then
    update-desktop-database /usr/share/applications >/dev/null 2>&1 || true
fi
if command -v gtk-update-icon-cache >/dev/null 2>&1; then
    gtk-update-icon-cache -q -t -f /usr/share/icons/hicolor >/dev/null 2>&1 || true
fi

# 4. Remove per-user data only on `purge`, never on a plain `remove`. Per-user
# data here means settings, logs, cluster identity and certificates, and the
# engines NVIDIA PAIR installed under those roots (Ollama and llama.cpp) or in
# its managed space-free vLLM directory;
# downloaded model weights live outside them (~/.ollama, ~/.llamacpp,
# ~/.lmstudio/models) and are never touched.
#
# dpkg has already removed engine-manager by the time postrm receives purge,
# including when a previous apt remove kept the data. Check LM Studio's install
# marker before removing the app data that contains it.
#
# This is the standard Debian choice:
# `apt remove` uninstalls the app but keeps data; `apt purge` (or
# `apt remove --purge` / `dpkg -P`) also wipes it. dpkg/apt --
# and electron-updater's DebUpdater installing a new .deb -- call postrm with
# "upgrade" during an update, so user data is preserved in that case too.
case "${1:-}" in
  purge)
    # postrm runs as root, so resolve the user who actually ran the app to find
    # their per-user data. Best-effort: a multi-user box or a custom
    # XDG_CONFIG_HOME may leave another user's data behind.
    real_user="${SUDO_USER:-}"
    if [ -z "$real_user" ] && command -v logname >/dev/null 2>&1; then
      real_user="$(logname 2>/dev/null || true)"
    fi

    if [ -n "$real_user" ]; then
      user_home="$(getent passwd "$real_user" | cut -d: -f6)"
      [[ "$user_home" == /* && "$user_home" != / ]] || exit 0
      as_user=()
      if (( EUID == 0 )); then
        as_user=(runuser -u "$real_user" --)
      fi
      app_data="$user_home/.config/Nvidia Corporation/Personal AI Router"
      marker="$app_data/engine-bin/lmstudio/installed-by-pair.json"
      keep_marker=0
      if [[ -e "$marker" || -L "$marker" ]]; then
        # Never execute the user's lms binary from the package removal hook.
        # Match running processes by their installed executable, before unlinking it.
        "${as_user[@]}" /usr/bin/python3 -IS - "$user_home" "$marker" <<'PY' || keep_marker=1
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import sys


def read_small_file(path, limit):
    if path.is_symlink() or not path.is_file():
        raise ValueError(f"unexpected runtime file: {path}")
    with path.open("rb") as stream:
        data = stream.read(limit + 1)
    if len(data) > limit:
        raise ValueError(f"oversized runtime file: {path}")
    return data


def purge_lmstudio(home, marker):
    marker = home.resolve() / marker.relative_to(home)
    home = home.resolve()
    if not stat.S_ISREG(marker.lstat().st_mode):
        return
    if marker.resolve() != marker:
        raise ValueError("the PAIR ownership record is under a linked directory")
    with marker.open("rb") as stream:
        data = stream.read(4097)
    if len(data) > 4096:
        return
    try:
        record = json.loads(data)
    except (ValueError, UnicodeError):
        return
    if not isinstance(record, dict) or record.get("engine") != "lmstudio":
        return

    root = home / ".lmstudio"
    home_pointer = home / ".lmstudio-home-pointer"
    if (home_pointer.exists() or home_pointer.is_symlink()) and (
            read_small_file(home_pointer, 4096).decode().strip() != str(root)):
        raise ValueError("LM Studio uses a different home")
    versions = root / "llmster"
    for directory in (root, root / "bin", root / ".internal", versions):
        if directory.is_symlink():
            raise ValueError(f"unexpected linked runtime directory: {directory}")

    location = root / ".internal" / "llmster-install-location.json"
    version_pattern = r"[0-9]{1,9}\.[0-9]{1,9}\.[0-9]{1,9}(?:-[0-9]{1,9})?"
    if location.exists() or location.is_symlink():
        record = json.loads(read_small_file(location, 8192))
        path = record.get("path") if isinstance(record, dict) else None
        if not isinstance(path, str) or not re.fullmatch(
                re.escape(str(versions)) + "/" + version_pattern + "/llmster", path):
            raise ValueError("unrecognized llmster installation location")

    binaries = []
    bundles = []
    if versions.exists():
        for version in versions.iterdir():
            daemon = version / "llmster"
            if not re.fullmatch(version_pattern, version.name):
                if daemon.exists() or daemon.is_symlink():
                    raise ValueError(f"unrecognized daemon version: {version}")
                continue
            if version.is_symlink() or not version.is_dir():
                raise ValueError(f"unexpected runtime layout: {version}")
            if daemon.is_file() and not daemon.is_symlink():
                binaries.append(daemon)
                bundles.append(version / ".bundle")
            elif daemon.exists() or daemon.is_symlink():
                raise ValueError(f"unexpected daemon executable: {daemon}")

    # A desktop installation can share this CLI with the headless daemon.
    desktop = root / ".internal" / "app-install-location.json"
    cli = root / "bin" / "lms"
    if not (desktop.exists() or desktop.is_symlink()):
        if cli.exists() and not binaries and not location.exists():
            raise ValueError("cannot identify the daemon installed with lms")
        binaries.append(cli)
    for binary in binaries:
        if binary.is_symlink() or (binary.exists() and (
                not binary.is_file() or binary.stat().st_nlink != 1)):
            raise ValueError(f"unexpected runtime executable: {binary}")
    for binary in binaries:
        if binary.is_file():
            subprocess.run(["/usr/sbin/start-stop-daemon", "--stop", "--oknodo", "--retry", "TERM/5",
                            "--user", str(os.getuid()), "--exec", str(binary)], check=True)
    for bundle in bundles:
        if bundle.is_symlink():
            bundle.unlink()
        elif bundle.exists():
            shutil.rmtree(bundle)
    for binary in binaries:
        binary.unlink(missing_ok=True)
    location.unlink(missing_ok=True)


try:
    purge_lmstudio(Path(sys.argv[1]), Path(sys.argv[2]))
except (OSError, ValueError, subprocess.CalledProcessError) as error:
    sys.exit(f"nvpair: LM Studio cleanup failed: {error}")
PY
      fi

      # Per-user data roots. Keep these names in sync with APP_ORG/APP_DATA_DIR_NAME in
      # src/shared/constants/app.ts and the Go appdir "Nvidia Corporation/Personal
      # AI Router" (backend base = $XDG_CONFIG_HOME or ~/.config). The living,
      # append-only inventory is scripts/wipe-app-data.sh — do not silently diverge.
      # Every delete is best-effort so a locked or missing path never aborts removal.
      if (( keep_marker )); then
        echo "nvpair: retaining the LM Studio ownership record for a future cleanup." >&2
        if [[ ! -L "$user_home/.config" && ! -L "$user_home/.config/Nvidia Corporation" && ! -L "$app_data" ]]; then
          "${as_user[@]}" /bin/sh -c 'cd "$1" && find . -depth \
            ! -path . ! -path ./engine-bin ! -path ./engine-bin/lmstudio \
            ! -path ./engine-bin/lmstudio/installed-by-pair.json -delete' sh "$app_data"
        fi
      else
        "${as_user[@]}" rm -rf "$app_data"
      fi
      "${as_user[@]}" rm -rf "$user_home/.config/NVIDIA Corporation/PAIR" "$user_home/.nvpair/engine-bin/vllm"
      # Remove the current and previous parents only when empty so other NVIDIA
      # applications survive.
      "${as_user[@]}" rmdir "$user_home/.config/Nvidia Corporation" "$user_home/.config/NVIDIA Corporation" \
        "$user_home/.nvpair/engine-bin" "$user_home/.nvpair" 2>/dev/null || true
    fi
    ;;
esac

exit 0
