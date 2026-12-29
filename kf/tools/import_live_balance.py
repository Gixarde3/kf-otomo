#!/usr/bin/env python3
"""Turn the balance a Kick-Flight server uses right now into otomo documents.

The server serves config/masters_<table>.json, or .local/masters-overrides/masters_<table>.json where the balance team has
saved one. This applies the new version's own table changes to a COPY of those overrides, with Kick-Flight's
scripts/merge-master-overrides.py and its rules (a field the new version changed wins, every other balance edit stays), and
writes one document per table. The server's files are only read.

    import_live_balance.py --app-dir /opt/kickflight --checkout ~/kickflight-new --out kf/live
"""
import argparse, json, shutil, subprocess, sys, tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
TENANT = HERE.parent / "tenant"


def load(path):
    return json.loads(Path(path).read_text(encoding="utf-8-sig"))


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--app-dir", required=True, type=Path, help="the running server's directory (with .local and .ci)")
    p.add_argument("--checkout", required=True, type=Path, help="a checkout of the Kick-Flight version to be deployed")
    p.add_argument("--out", required=True, type=Path)
    a = p.parse_args()
    overrides = a.app_dir / ".local" / "masters-overrides"
    merge = a.checkout / "scripts" / "merge-master-overrides.py"
    for need in (a.app_dir / "config", merge, a.checkout / "masters" / "otomo" / "namespaces.json"):
        if not need.exists():
            sys.exit(f"ERROR: {need} does not exist")

    with tempfile.TemporaryDirectory() as tmp:
        work = Path(tmp) / "overrides"
        work.mkdir()
        for f in sorted(overrides.glob("*.json")) if overrides.is_dir() else []:
            shutil.copyfile(f, work / f.name)
        marker = Path(tmp) / "marker"
        if (a.app_dir / ".local" / "deployed-masters-commit").is_file():
            shutil.copyfile(a.app_dir / ".local" / "deployed-masters-commit", marker)
        run = subprocess.run([sys.executable, str(merge), "--repo-dir", str(a.checkout / "config"), "--override-dir", str(work),
                              "--backup-dir", str(Path(tmp) / "backups"), "--marker", str(marker),
                              "--releases-dir", str(a.app_dir / ".ci" / "releases"),
                              "--current-sha-file", str(a.app_dir / ".ci" / "current-sha"),
                              "--fallback-base-dir", str(a.app_dir / "config")], text=True, capture_output=True)
        if run.returncode:
            sys.exit("ERROR: the merge failed; nothing was written\n" + run.stdout + run.stderr)
        report = run.stdout.replace("[masters-merge] ", "")
        a.out.mkdir(parents=True, exist_ok=True)
        (a.out / "merge-report.txt").write_text(report, encoding="utf-8")

        tables, tuned = {}, []
        for entry in load(a.checkout / "masters" / "otomo" / "namespaces.json")["namespaces"]:
            name = f"masters_{entry['table']}.json"
            source = work / name
            if source.exists():
                tuned.append(entry["table"])
            else:
                source = a.checkout / "config" / name
            rows = load(source)
            if not isinstance(rows, list):
                sys.exit(f"ERROR: {source} is not a list of rows")
            tables[entry["namespace"]] = {"rows": rows}
        # The bots are not a master table: the override, else the running server's file, else what was imported before.
        bots_out = a.out / "documents" / "kf.bot_ai_profiles.json"
        bots = next(f for f in (work / "bot_ai_profiles.json", a.app_dir / "config" / "bot_ai_profiles.json", bots_out,
                                TENANT / "documents" / "kf.bot_ai_profiles.json") if f.exists())
        bot_document = load(bots)

    expected = {f.stem for f in (TENANT / "masters").glob("*.json")}
    if expected - set(tables):
        sys.exit("ERROR: the checkout does not have the tables " + ", ".join(sorted(expected - set(tables))))
    problems = check_economy(tables)
    if problems:
        sys.exit("ERROR: the economy does not know everything in these tables:\n  " + "\n  ".join(problems))

    for folder in ("masters", "documents"):
        (a.out / folder).mkdir(parents=True, exist_ok=True)
    for old in (a.out / "masters").glob("*.json"):
        old.unlink()
    for namespace, document in tables.items():
        (a.out / "masters" / f"{namespace}.json").write_text(json.dumps(document, ensure_ascii=False, indent=1) + "\n", encoding="utf-8")
    bots_out.write_text(json.dumps(bot_document, ensure_ascii=False, indent=1) + "\n", encoding="utf-8")
    print(f"{len(tables)} tables written to {a.out}; with balance edits from the server: {', '.join(tuned) or 'none'}")
    replaced = [line.strip() for line in report.splitlines() if "CONFLICT" in line]
    print(f"balance edits the new version replaces: {len(replaced)} (every change is in {a.out / 'merge-report.txt'})")
    for line in replaced:
        print("  " + line)
    print(f"bots: {len(bot_document['profiles'])} profiles from {'the overrides' if bots.parent.name == 'overrides' else bots}")


def check_economy(tables):
    """Every disc and costume the game shows must be an item the economy can give."""
    items = {i["id"] for i in load(TENANT / "namespaces" / "economy.rules.json")["items"]}
    problems = []
    for row in tables["kf.masters.disc"]["rows"]:
        problems += [f"disc {row['id']} ({row.get('name')}): no item {k}:{row['id']}" for k in ("disc", "disc_copy") if f"{k}:{row['id']}" not in items]
    for row in tables["kf.masters.kicker_costume"]["rows"]:
        if f"skin:{row['id']}" not in items:
            problems.append(f"costume {row['id']} ({row.get('costumeName')}): no item skin:{row['id']}")
    return problems


if __name__ == "__main__":
    main()
