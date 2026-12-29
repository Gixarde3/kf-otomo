#!/usr/bin/env python3
"""Publish a set of config namespaces onto an otomo channel as one release.

Written for the economy's four documents (economy.rules, economy.shop, economy.gacha,
economy.tasks), but it speaks only otomo's ordinary staff API -- create namespace, replace
schema, save draft, cut version, publish release -- so it works for any set: point it at a
directory of <namespace>.json documents (and, optionally, <namespace>.schema.json).

    python3 publish_namespaces.py \
        --docs /root/economy-docs --schemas /root/economy-schemas \
        --channel live --message "Economy: the first release" --admin-base http://...:8080 \
        --config-base http://...:8080 --password-file /root/otomo/deploy/secrets/admin_auth/root_password

A release is `base_release_id` (the channel's head) plus the versions this run names, so
publishing only adds these namespaces to whatever the channel already serves -- the kf.masters
set on the same channel is untouched.
"""

from __future__ import annotations

import argparse
import io
import json
import tarfile
import os
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path

AUDIENCE = "server"
EMAIL = "root@otomo.internal"


def _equal(a, b) -> bool:
    return json.dumps(a, sort_keys=True, ensure_ascii=False) == json.dumps(
        b, sort_keys=True, ensure_ascii=False
    )


class Api:
    def __init__(self, admin_base: str, config_base: str, token: str):
        self.admin_base = admin_base.rstrip("/")
        self.config_base = config_base.rstrip("/")
        self.token = token

    @classmethod
    def login(cls, admin_base: str, config_base: str, email: str, password: str) -> "Api":
        body = json.dumps({"email": email, "password": password}).encode()
        req = urllib.request.Request(
            admin_base.rstrip("/") + "/admin-auth/login",
            data=body,
            headers={"Content-Type": "application/json"},
            method="POST",
        )
        with urllib.request.urlopen(req, timeout=15) as response:
            payload = json.load(response)
        return cls(admin_base, config_base, payload["access_token"])

    def call(self, method: str, path: str, body=None, headers=None):
        data = None if body is None else json.dumps(body).encode()
        all_headers = {"Authorization": "Bearer " + self.token}
        if data is not None:
            all_headers["Content-Type"] = "application/json"
        all_headers.update(headers or {})
        req = urllib.request.Request(self.config_base + path, data=data, headers=all_headers, method=method)
        for attempt in range(120):
            try:
                with urllib.request.urlopen(req, timeout=30) as response:
                    raw = response.read()
                    return response.status, (json.loads(raw) if raw else None)
            except urllib.error.HTTPError as error:
                status, raw = error.code, error.read()
                # The staff plane allows a few requests a second. A refused one was not carried out, so it is sent again.
                if status == 429 and attempt < 119:
                    time.sleep(1)
                    continue
                break
        try:
            payload = json.loads(raw) if raw else None
        except ValueError:
            payload = raw.decode("utf-8", "replace")
        return status, payload

    def namespaces(self):
        status, payload = self.call("GET", "/api/admin/config/namespaces")
        if status != 200:
            raise SystemExit(f"list namespaces: HTTP {status} {payload}")
        return {item["name"]: item for item in payload["namespaces"]}

    def create_namespace(self, name, description):
        return self.call(
            "POST",
            "/api/admin/config/namespaces",
            {"name": name, "audience": AUDIENCE, "description": description},
        )

    def schema(self, name):
        return self.call("GET", f"/api/admin/config/namespaces/{name}/schema")

    def put_schema(self, name, schema, if_match):
        return self.call("PUT", f"/api/admin/config/namespaces/{name}/schema", schema, {"If-Match": str(if_match)})

    def draft(self, name):
        return self.call("GET", f"/api/admin/config/namespaces/{name}/draft")

    def put_draft(self, name, document, revision):
        return self.call(
            "PUT", f"/api/admin/config/namespaces/{name}/draft", {"document": document, "revision": revision}
        )

    def create_version(self, name, message, revision):
        return self.call(
            "POST", f"/api/admin/config/namespaces/{name}/versions", {"message": message, "revision": revision}
        )

    def version(self, name, number):
        return self.call("GET", f"/api/admin/config/namespaces/{name}/versions/{number}")

    def head_release(self, channel):
        status, payload = self.call("GET", f"/api/admin/config/channels/{channel}/releases?limit=1")
        if status == 404:
            return 0, None
        if status != 200:
            raise SystemExit(f"list releases on {channel}: HTTP {status} {payload}")
        head = payload.get("head_release_id") or 0
        item = next((r for r in payload.get("releases") or [] if r.get("release_id") == head), None)
        return head, item

    @staticmethod
    def head_versions(internal_base: str, channel: str, key: str):
        """The namespace versions the channel's head release serves, read from Config's internal
        bundle (the same tar.gz a game server loads). A release is exactly the versions it names,
        so a publish that names only some namespaces must carry the rest forward from here."""
        req = urllib.request.Request(
            internal_base.rstrip("/") + f"/internal/config/channels/{channel}/bundle",
            headers={"Authorization": "Bearer " + key},
        )
        try:
            with urllib.request.urlopen(req, timeout=30) as response:
                release = response.headers.get("X-Otomo-Release")
                raw = response.read()
        except urllib.error.HTTPError as error:
            if error.code == 404:
                return None, {}
            raise SystemExit(f"read the {channel} bundle: HTTP {error.code}")
        with tarfile.open(fileobj=io.BytesIO(raw), mode="r:gz") as tar:
            manifest = json.load(tar.extractfile("manifest.json"))
        # The bundle's manifest lists {namespace, version, ...} entries. It is the SERVER-audience
        # view of the release: a client-audience namespace is not in it and would not be carried.
        # (Kick-Flight's channels publish no client-audience config.)
        return release, {e["namespace"]: int(e["version"]) for e in manifest.get("entries") or []}

    def publish(self, channel, base, versions, message, min_client_version):
        return self.call(
            "POST",
            f"/api/admin/config/channels/{channel}/releases",
            {
                "base_release_id": base,
                "versions": versions,
                "min_client_version": min_client_version,
                "packs": [],
                "message": message,
            },
        )


def main(argv):
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--docs", required=True, help="directory of <namespace>.json documents")
    p.add_argument("--schemas", default="", help="optional directory of <namespace>.json schemas")
    p.add_argument("--channel", required=True)
    p.add_argument("--message", required=True)
    p.add_argument("--admin-base", default=os.environ.get("OTOMO_ADMIN_BASE", "http://admin-auth:8080"))
    p.add_argument("--config-base", default=os.environ.get("OTOMO_CONFIG_BASE", "http://config:8080"))
    p.add_argument("--email", default=os.environ.get("OTOMO_ADMIN_EMAIL", EMAIL))
    p.add_argument("--password", default=os.environ.get("OTOMO_ADMIN_PASSWORD", ""))
    p.add_argument("--password-file", default="")
    p.add_argument("--min-client-version", default="0.0.0")
    p.add_argument("--dry-run", action="store_true")
    p.add_argument("--config-internal", default=os.environ.get("OTOMO_CONFIG_INTERNAL", "http://config:8081"),
                   help="Config's internal listener, to read the channel head's bundle")
    p.add_argument("--bundle-key-file", default="",
                   help="a key Config's bundle route admits (config_gameserver.key); needed to carry the "
                        "head's other namespaces forward")
    p.add_argument("--replace-channel", action="store_true",
                   help="publish a release holding ONLY these documents, dropping every other namespace "
                        "the channel serves. Never what you want for kf.masters.")
    args = p.parse_args(argv)

    password = args.password
    if args.password_file:
        password = Path(args.password_file).read_text(encoding="utf-8").strip()
    if not password:
        raise SystemExit("give --password-file or OTOMO_ADMIN_PASSWORD")

    docs_dir = Path(args.docs)
    docs = {}
    for path in sorted(docs_dir.glob("*.json")):
        docs[path.stem] = json.loads(path.read_text(encoding="utf-8"))
    if not docs:
        raise SystemExit(f"no documents under {docs_dir}")

    schemas = {}
    if args.schemas:
        for path in sorted(Path(args.schemas).glob("*.json")):
            schemas[path.stem] = json.loads(path.read_text(encoding="utf-8"))

    api = Api.login(args.admin_base, args.config_base, args.email, password)
    existing = api.namespaces()
    print(f"{len(docs)} documents, {len(existing)} namespaces already on otomo")

    apply = not args.dry_run
    versions, changed = [], False

    for name in sorted(docs):
        document = docs[name]
        print(f"{name}")
        if name not in existing:
            if not apply:
                print("  would create")
            else:
                status, payload = api.create_namespace(name, f"Kick-Flight: {name}")
                if status not in (200, 201):
                    raise SystemExit(f"create namespace {name}: HTTP {status} {payload}")
                print("  created")

        if name in schemas:
            status, payload = api.schema(name)
            current = payload.get("schema_version", 0) if status == 200 else 0
            if status not in (200, 404):
                raise SystemExit(f"read schema {name}: HTTP {status} {payload}")
            if not (status == 200 and _equal(payload.get("schema"), schemas[name])):
                if not apply:
                    print(f"  would set schema (from v{current})")
                else:
                    status, payload = api.put_schema(name, schemas[name], current)
                    if status != 200:
                        raise SystemExit(f"put schema {name} (If-Match v{current}): HTTP {status} {payload}")
                    print(f"  schema -> v{payload.get('schema_version')}")
                    changed = True

        latest = (existing.get(name) or {}).get("latest_version")
        number = None
        if latest:
            status, payload = api.version(name, latest)
            if status == 200 and _equal(payload.get("document"), document):
                number = latest
                print(f"  v{latest} already holds this document")
        if number is None:
            if not apply:
                print("  would save draft and cut a version")
                continue
            status, payload = api.draft(name)
            if status != 200:
                raise SystemExit(f"read draft {name}: HTTP {status} {payload}")
            revision = payload["revision"]
            if not _equal(payload.get("document"), document):
                status, payload = api.put_draft(name, document, revision)
                if status != 200:
                    raise SystemExit(f"save draft {name} at r{revision}: HTTP {status} {payload}")
                revision = payload["revision"]
            status, payload = api.create_version(name, args.message, revision)
            if status == 409 and isinstance(payload, dict) and (payload.get("error") or {}).get("code") == "no_changes":
                number = latest
            elif status not in (200, 201):
                raise SystemExit(f"create version {name} at r{revision}: HTTP {status} {payload}")
            else:
                number = payload["version"]
                changed = True
                print(f"  version -> v{number}")
        if number:
            versions.append({"namespace": name, "version": number})

    if not apply:
        print("dry run: nothing written")
        return 0

    head, head_item = api.head_release(args.channel)
    served = None
    if args.bundle_key_file:
        key = Path(args.bundle_key_file).read_text(encoding="utf-8").strip()
        _, served = Api.head_versions(args.config_internal, args.channel, key)
    # A namespace version can already exist (cut for another channel) without this channel serving
    # it, so "nothing changed" is a question about the channel's head, not about the versions.
    behind = served is not None and any(served.get(v["namespace"]) != v["version"] for v in versions)
    needs = changed or behind or head_item is None or not head_item.get("server_manifest_sha256")
    if not needs:
        print(f"channel {args.channel} already serves this content (release {head}); nothing published")
        return 0
    # A release is exactly the versions it names: base_release_id is only a concurrency check. Carry
    # every namespace the head serves and this run does not name, or the publish drops them.
    named = {v["namespace"] for v in versions}
    if args.bundle_key_file:
        key = Path(args.bundle_key_file).read_text(encoding="utf-8").strip()
        bundle_release, carried = Api.head_versions(args.config_internal, args.channel, key)
        if bundle_release is not None and str(bundle_release) != str(head):
            raise SystemExit(f"the {args.channel} bundle is release {bundle_release} but the head is {head}; "
                             "someone published meanwhile, run again")
        kept = {ns: v for ns, v in carried.items() if ns not in named}
        versions = versions + [{"namespace": ns, "version": v} for ns, v in sorted(kept.items())]
        print(f"carrying {len(kept)} namespaces forward from release {head}")
    elif not args.replace_channel and head:
        raise SystemExit("refusing to publish: without --bundle-key-file this release would hold only "
                         f"{len(named)} namespaces and drop everything else release {head} serves. "
                         "Pass --bundle-key-file, or --replace-channel if that is really what you want.")
    status, payload = api.publish(args.channel, head, versions, args.message, args.min_client_version)
    if status not in (200, 201):
        raise SystemExit(f"publish {args.channel} on base {head}: HTTP {status} {payload}")
    print(
        f"published {args.channel} release {payload['release_id']} "
        f"({len(versions)} namespaces, server manifest {payload.get('server_manifest_sha256')})"
    )
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
