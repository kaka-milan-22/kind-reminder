#!/usr/bin/env bash
set -euo pipefail
umask 077

# Restore companion to backup_state.sh.
# Downloads a backup (or takes a local .enc), decrypts it via alice/encipherr
# (key from the AnB vault), and extracts the bundle to /tmp for you to review.
# It does NOT overwrite the live service — it prints the put-back commands so you
# stay in control (restoring over a running DB needs care).
#
# Usage:
#   ./restore.sh            # newest backup in gdrive
#   ./restore.sh <NAME.enc> # a specific remote backup name
#   ./restore.sh /path/to/local.enc

export PATH="$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REMOTE_NAME="gdrive"
REMOTE_DIR="kind-reminder-backup"
REMOTE_PATH="${REMOTE_NAME}:${REMOTE_DIR}"
ALICE="${ALICE_BIN:-$HOME/go/bin/alice}"
ENCIPHERR_BIN="${ENCIPHERR_BIN:-$HOME/.local/bin/encipherr}"
ARG="${1:-latest}"

[[ -x "$ALICE" ]]         || { echo "[ERROR] alice not found ($ALICE)"; exit 1; }
[[ -x "$ENCIPHERR_BIN" ]] || { echo "[ERROR] encipherr not found ($ENCIPHERR_BIN)"; exit 1; }
command -v python3 >/dev/null || { echo "[ERROR] python3 not found"; exit 1; }

WORK="$(mktemp -d "${TMPDIR:-/tmp}"/kr-restore-work.XXXXXX)"
OUT=""
keep_output=false
cleanup() {
  [[ -z "$OUT" || "$keep_output" == true ]] || rm -rf -- "$OUT"
  rm -rf -- "$WORK"
}
trap cleanup EXIT

# ===== Resolve the source .enc =====
[[ ! -L "$ARG" ]] || { echo "[ERROR] refusing symlink source"; exit 1; }
if [[ -f "$ARG" ]]; then
  ENC="$WORK/source.enc"; cp -- "$ARG" "$ENC"
  echo "[INFO] Using local file: $ARG"
else
  if [[ "$ARG" == "latest" ]]; then
    NAME=$(rclone lsf "$REMOTE_PATH" --files-only --include "kind-reminder_????????_??????.tar.gz.enc" | sort -r | sed -n '1p')
    [[ -n "$NAME" ]] || { echo "[ERROR] no backups found in $REMOTE_PATH"; exit 1; }
  else
    NAME="$ARG"
  fi
  [[ "$NAME" =~ ^[A-Za-z0-9_-][A-Za-z0-9._-]*\.enc$ ]] || { echo "[ERROR] invalid backup name"; exit 1; }
  echo "[INFO] Downloading $NAME from $REMOTE_PATH"
  rclone copyto "${REMOTE_PATH}/${NAME}" "${WORK}/${NAME}"
  ENC="${WORK}/${NAME}"
fi

# ===== Decrypt =====
echo "[INFO] Decrypt (key from alice/AnB vault)"
TAR="${WORK}/restore.tar.gz"
"$ALICE" exec --env ENCIPHERR_KEY='<agent-vault:encipherr-key>' \
  -- "$ENCIPHERR_BIN" decrypt file "$ENC" -o "$TAR"
[[ -f "$TAR" ]] || { echo "[ERROR] decryption failed"; exit 1; }

# ===== Extract to a persistent /tmp dir for review =====
OUT="$(mktemp -d "${TMPDIR:-/tmp}"/kr-restored.XXXXXX)"
python3 - "$TAR" "$OUT" <<'EXTRACT'
import pathlib
import re
import shutil
import sys
import tarfile

root = pathlib.Path(sys.argv[2])
directories = {"kind-reminder", "kind-reminder/scripts"}
files = {"kind-reminder/reminder.db", "kind-reminder/config.yaml",
         "kind-reminder/com.bbwave.kind-reminder.plist"}
with tarfile.open(sys.argv[1], "r:gz") as archive:
    for member in archive:
        name = member.name
        path = root / name
        if member.isdir() and name in directories:
            path.mkdir(mode=0o700, parents=True, exist_ok=True)
            continue
        # macOS tar may include AppleDouble metadata in older archives.
        if member.isfile() and (name == "._kind-reminder" or
                                re.fullmatch(r"kind-reminder/(scripts/)?\._[^/]+", name)):
            continue
        script = re.fullmatch(r"kind-reminder/scripts/[^/]+\.sh", name)
        if not member.isfile() or not (name in files or script):
            sys.exit("Unexpected backup member or file type")
        path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        with archive.extractfile(member) as src, path.open("xb") as dst:
            shutil.copyfileobj(src, dst)
        path.chmod(0o700 if script and member.mode & 0o111 else 0o600)
EXTRACT
keep_output=true
echo "[INFO] Restored bundle -> $OUT"
( cd "$OUT" && find . -type f | sed 's|^\./||' )

cat <<EOF

[NEXT] Review the files above. To put them back (stop the service first):

  launchctl bootout gui/\$(id -u)/com.bbwave.kind-reminder
  cp "$OUT/kind-reminder/reminder.db"                    "$SCRIPT_DIR/data/reminder.db"
  cp "$OUT/kind-reminder/config.yaml"                    "$SCRIPT_DIR/config.yaml"
  cp "$OUT/kind-reminder/com.bbwave.kind-reminder.plist" ~/Library/LaunchAgents/
  cp "$OUT/kind-reminder/scripts/"*.sh                   "$SCRIPT_DIR/"
  launchctl bootstrap gui/\$(id -u) ~/Library/LaunchAgents/com.bbwave.kind-reminder.plist

Secrets still come from the vault via alice exec — make sure 'bob' is running.
EOF
