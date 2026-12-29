#!/bin/sh
# Generate the keypair that encrypts backups. Run it on a trusted workstation,
# NOT on the server whose backups it protects: the point of a public-key scheme
# is that the host holds only the public half.
#
# Usage:
#   deploy/scripts/backup-keygen.sh [--tool age|gpg] [--out DIR] [--name NAME]
#
#   --tool   age (default when installed) or gpg.
#   --out    directory the two files are written to. Default ./otomo-backup-key.
#   --name   label embedded in the key. Default otomo-backup-<profile or host>.
#
# Writes into --out:
#   backup.age.pub / backup.gpg.pub   the PUBLIC key. Copy it to the host as
#                                     deploy/secrets/backup.age.pub (or .gpg.pub).
#                                     Not secret; it can be emailed or committed
#                                     to a private notes repo.
#   backup.age.key / backup.gpg.key   the PRIVATE key (0600). Whoever holds it can
#                                     read every backup, including every secret
#                                     inside. It is NOT printed.
#
# The script prints the public key and what to do with the private one. It
# refuses to overwrite an existing key: a regenerated key silently strands every
# archive encrypted to the old one.
#
# STORE THE PRIVATE KEY OFFLINE: a password manager vault the whole team can
# reach AND a printed or USB copy in a different physical place. Not on the NAS,
# not on the VM, not in the repository, not in a chat. A backup whose only
# decryption key lives on the host that burnt down is not a backup. Test that
# you can use the stored copy (restore.sh --dry-run --key <file>) before you
# rely on it.

set -eu
umask 077

tool=
out=./otomo-backup-key
name=

while [ $# -gt 0 ]; do
    case $1 in
        --tool) tool=${2:-}; shift 2 ;;
        --out) out=${2:-}; shift 2 ;;
        --name) name=${2:-}; shift 2 ;;
        -h | --help) sed -n '2,/^set -eu/p' "$0" | sed '$d; s/^# \{0,1\}//'; exit 0 ;;
        *) echo "backup-keygen.sh: unknown argument '$1'" >&2; exit 2 ;;
    esac
done

if [ -z "$tool" ]; then
    if command -v age-keygen >/dev/null 2>&1; then tool=age; elif command -v gpg >/dev/null 2>&1; then tool=gpg; fi
fi
[ -n "$tool" ] || { echo "backup-keygen.sh: neither age-keygen nor gpg is installed (apt install age)" >&2; exit 1; }
name=${name:-otomo-backup-${OTOMO_PROFILE:-$(hostname 2>/dev/null || echo host)}}

mkdir -p "$out"
chmod 700 "$out"

case $tool in
    age)
        command -v age-keygen >/dev/null 2>&1 || { echo "backup-keygen.sh: age-keygen not found (apt install age)" >&2; exit 1; }
        [ ! -e "$out/backup.age.key" ] || { echo "backup-keygen.sh: $out/backup.age.key exists; refusing to overwrite" >&2; exit 1; }
        age-keygen -o "$out/backup.age.key" 2>/dev/null
        chmod 600 "$out/backup.age.key"
        pub=$(age-keygen -y "$out/backup.age.key")
        printf '%s\n' "$pub" > "$out/backup.age.pub"
        pubfile=backup.age.pub
        ;;
    gpg)
        command -v gpg >/dev/null 2>&1 || { echo "backup-keygen.sh: gpg not found" >&2; exit 1; }
        [ ! -e "$out/backup.gpg.key" ] || { echo "backup-keygen.sh: $out/backup.gpg.key exists; refusing to overwrite" >&2; exit 1; }
        home=$(mktemp -d "${TMPDIR:-/tmp}/otomo-keygen.XXXXXX")
        trap 'rm -rf "$home"' EXIT
        GNUPGHOME=$home
        export GNUPGHOME
        chmod 700 "$home"
        # No passphrase: the key is for unattended encryption only on the host
        # side (public half); the private half is stored offline and may be
        # wrapped by the password manager. Add a passphrase with
        # `gpg --edit-key` if the storage is not itself protected.
        gpg --batch --quiet --passphrase '' --quick-generate-key "$name" rsa4096 encr never 2>/dev/null
        gpg --batch --armor --export-secret-keys "$name" > "$out/backup.gpg.key" 2>/dev/null
        gpg --batch --armor --export "$name" > "$out/backup.gpg.pub" 2>/dev/null
        chmod 600 "$out/backup.gpg.key"
        pub="$(gpg --batch --with-colons --fingerprint "$name" | awk -F: '/^fpr:/{print $10; exit}') (gpg, armored key in $out/backup.gpg.pub)"
        pubfile=backup.gpg.pub
        ;;
    *) echo "backup-keygen.sh: --tool must be age or gpg" >&2; exit 2 ;;
esac

cat <<MSG
Public key ($tool):
  $pub

Written to $out:
  $pubfile   public, goes to the host
  backup.$tool.key   PRIVATE (0600), not shown

Next:
  1. Copy the PUBLIC file to the host (this is a host step, ask first):
       scp $out/$pubfile <host>:~/otomo/deploy/secrets/$pubfile
  2. Move the PRIVATE key OFFLINE now: password-manager vault plus a second
     copy (USB or paper) kept somewhere else. Then delete it from this machine:
       shred -u $out/backup.$tool.key   (or secure-delete equivalent)
     Do not leave it on the NAS, the VM, in the repository or in chat.
  3. Prove the stored copy works before relying on it: take a backup, then
       deploy/scripts/restore.sh <archive> --target scratch --dry-run --key <stored-copy>
MSG
