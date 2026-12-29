#!/usr/bin/env python3
"""Generate Kick-Flight's badge documents from the adapter's badge catalog.

Badges are tenant data built only from otomo's generic mechanisms:

  * economy facts   (economy.tasks `facts`: typed, closed field schemas)
  * lifetime tracks (economy.tasks `tracks`: on / when / measure, or a gauge counter, and steps)
  * items           (economy.rules `items`: honor:<id> with display_slot)
  * reward classes  (economy.rules `classes`: badge.<id> grants honor:<id>)

The adapter reports the facts; it evaluates no badge rule. This script reads the adapter's
config/badge_rule_catalog.json (what each badge asks for) and config/masters_honor.json (the ids the
client draws) and rewrites the generated members of the two documents. Everything it writes is
recognisable by prefix (tracks and classes `badge.`, items `honor:`, the facts named in FACTS), and
everything else in the documents is left exactly as it was, so running it twice is a no-op.

    python3 kf/tools/gen_badges.py \
        --catalog ../Kick-Flight-Private-Server/config/badge_rule_catalog.json \
        --honors  ../Kick-Flight-Private-Server/config/masters_honor.json \
        --docs kf/tenant/namespaces [--report /tmp/badges.md] [--check]

`--check` writes nothing and exits 1 if the documents on disk differ from what would be generated.

The catalog rule kinds this understands mirror the adapter's BadgeAwardRules.Parse, which is the
list of kinds that were ever executable. A catalog entry of any other kind is reported as not a
rule (it never awarded anything); an executable kind that cannot be expressed is reported as a gap
with the missing capability. There are none today: see docs/OTOMO_BADGES.md in the adapter.
"""
import argparse
import collections
import json
import os
import sys

DISPLAY_SLOT = "honor"
TRACK_PREFIX = "badge."
CLASS_PREFIX = "badge."
ITEM_PREFIX = "honor:"
TRUST_BOUNDED = "client_reported_bounded"
# Every badge track pays its own steps in the report that reaches them: the adapter claims nothing.
AUTO_CLAIM = True

# --- facts the adapter reports -------------------------------------------------------------------

BATTLE = "battle.result"
LOGIN = "login.day"
UPGRADE = "item.upgraded"
LIKE = "like.received"
REGISTERED = "registration.completed"

STAT_FIELDS = [
    "kills", "deaths", "crystals_collected", "guardian_released_crystals", "crystals_released",
    "flag_goals", "flag_drops", "ball_goals", "ball_drops", "moving_distance",
]

FACTS = {
    BATTLE: {"fields": {
        # What the match was.
        "rule_type": "integer",      # 1 Scramble, 2 Flag Flight, 3 Rapid Ball
        "kicker_id": "integer",
        "queue": "text",             # solo | team
        # Whether the adapter accepted the client's numbers (BadgeBattleStatEvaluator). A void
        # battle is still reported, with credited false, zero stats and the reason it was voided.
        "credited": "boolean",
        "credit_reason": "text",
        # The caller's team outcome from the server-held roster and the validated scores.
        "outcome": "text",           # win | loss | tie | undetermined
        "won": "boolean",            # true only for a credited win by an unflagged caller
        "flagged": "boolean",        # breakaway or bad connection: the win is not credited
        "mvp": "boolean",
        # Rank after this battle, for a ranked battle of a counted rule type; 0 and -1 otherwise.
        "rank_rule": "integer",
        "rank_after": "integer",
        # Bounded per-battle stats (BadgeBattleStats), zero when not credited.
        **{name: "integer" for name in STAT_FIELDS},
    }},
    LOGIN: {"fields": {"day": "text"}},
    UPGRADE: {"fields": {"item": "text", "level": "integer"}},
    LIKE: {"fields": {"battle": "text"}},  # the battle the like was given in
    REGISTERED: {"fields": {}},
}

# --- the catalog's rule kinds, mirrored from BadgeAwardRules.Parse --------------------------------

SERVER_KINDS = {"battle_count", "disc_upgrades", "login_days", "registration_complete", "rank"}
STAT_KINDS = {"wins_total", "kicker_wins", "mode_wins", "queue_wins", "win_streak", "mvp_count", "stat_total"}
STATS_ALL = set(STAT_FIELDS) | {"mvp", "likes_received"}


class Rule:
    def __init__(self, honor_id, kind, target, track, **extra):
        self.honor_id, self.kind, self.target, self.track = honor_id, kind, target, track
        self.extra = extra


def classify(entry):
    """Returns (Rule, None) for an executable entry, (None, reason) for a stat rule the adapter's
    parser refused, or (None, None) for an entry that is not a rule at all."""
    honor_id = entry["id"]
    req = entry.get("requirements") or {}
    kind = req.get("kind")
    target = req.get("target")
    if not isinstance(honor_id, int) or honor_id <= 0:
        return None, None
    if kind in (None, "default", "unsupported"):
        return None, None
    if not isinstance(target, int) or isinstance(target, bool) or target <= 0:
        return None, None  # BadgeAwardRules.Parse skips it silently
    if kind not in SERVER_KINDS and kind not in STAT_KINDS:
        return None, None
    if kind in STAT_KINDS and entry.get("trust") != TRUST_BOUNDED:
        return None, None  # the stat parser fails closed on a missing or other trust label

    def num(name):
        v = req.get(name)
        return v if isinstance(v, int) and not isinstance(v, bool) else 0

    if kind == "battle_count":
        return Rule(honor_id, kind, target, "badge.battle_count"), None
    if kind == "disc_upgrades":
        return Rule(honor_id, kind, target, "badge.disc_upgrades"), None
    if kind == "login_days":
        return Rule(honor_id, kind, target, "badge.login_days"), None
    if kind == "registration_complete":
        return Rule(honor_id, kind, target, "badge.registration"), None
    if kind == "rank":
        rt = num("rule")
        if rt not in (1, 2, 3):
            return None, None
        return Rule(honor_id, kind, target, f"badge.rank.{rt}", rule_type=rt), None
    if kind == "wins_total":
        return Rule(honor_id, kind, target, "badge.wins_total"), None
    if kind == "kicker_wins":
        if num("kickerId") <= 0:
            return None, None
        return Rule(honor_id, kind, target, f"badge.kicker_wins.{num('kickerId')}", kicker_id=num("kickerId")), None
    if kind == "mode_wins":
        if num("battleRuleType") not in (1, 2, 3):
            return None, None
        return Rule(honor_id, kind, target, f"badge.mode_wins.{num('battleRuleType')}", rule_type=num("battleRuleType")), None
    if kind == "queue_wins":
        if req.get("queue") not in ("solo", "team"):
            return None, None
        return Rule(honor_id, kind, target, f"badge.queue_wins.{req['queue']}", queue=req["queue"]), None
    if kind == "win_streak":
        if num("battleRuleType") not in (1, 2, 3):
            return None, None
        rt = num("battleRuleType")
        return Rule(honor_id, kind, target, f"badge.win_streak.{rt}", rule_type=rt), None
    if kind == "mvp_count":
        return Rule(honor_id, kind, target, "badge.mvp"), None
    if kind == "stat_total":
        stat = req.get("stat")
        if stat not in STATS_ALL:
            return None, None
        return Rule(honor_id, kind, target, f"badge.stat.{stat}", stat=stat), None
    return None, None


# --- one rule family -> one track ----------------------------------------------------------------

def credited_win():
    return [{"field": "credited", "eq": True}, {"field": "won", "eq": True}]


def build_track(track_id, rules):
    first = rules[0]
    kind = first.kind
    steps = [{"target": r.target, "class": CLASS_PREFIX + str(r.honor_id)} for r in sorted(rules, key=lambda r: (r.target, r.honor_id))]
    targets = [s["target"] for s in steps]
    if len(set(targets)) != len(targets):
        raise SystemExit(f"{track_id}: two badges share a target; a track's steps must strictly increase "
                         f"({targets}). Give the second badge its own track or merge the classes by hand.")
    lifetime = {"kind": "lifetime"}

    def fact_track(on, when, measure):
        t = {"id": track_id, "on": on, "auto_claim": AUTO_CLAIM}
        if when is not None:
            t["when"] = when
        t["measure"] = measure
        t["term"] = lifetime
        t["steps"] = steps
        return t

    count = {"count": 1}
    if kind == "battle_count":
        return fact_track(BATTLE, None, count)  # every verified battle, credited or not
    if kind == "disc_upgrades":
        return fact_track(UPGRADE, None, count)
    if kind == "login_days":
        return fact_track(LOGIN, None, count)
    if kind == "registration_complete":
        return fact_track(REGISTERED, None, count)
    if kind == "rank":
        return fact_track(BATTLE, {"field": "rank_rule", "eq": first.extra["rule_type"]},
                          {"max": "rank_after"})
    if kind == "wins_total":
        return fact_track(BATTLE, {"all": credited_win()}, count)
    if kind == "kicker_wins":
        return fact_track(BATTLE, {"all": credited_win() + [{"field": "kicker_id", "eq": first.extra["kicker_id"]}]}, count)
    if kind == "mode_wins":
        return fact_track(BATTLE, {"all": credited_win() + [{"field": "rule_type", "eq": first.extra["rule_type"]}]}, count)
    if kind == "queue_wins":
        return fact_track(BATTLE, {"all": credited_win() + [{"field": "queue", "eq": first.extra["queue"]}]}, count)
    if kind == "mvp_count":
        return fact_track(BATTLE, {"all": [{"field": "credited", "eq": True}, {"field": "mvp", "eq": True}]}, count)
    if kind == "stat_total":
        stat = first.extra["stat"]
        if stat == "likes_received":
            return fact_track(LIKE, None, count)
        if stat == "mvp":
            return fact_track(BATTLE, {"all": [{"field": "credited", "eq": True}, {"field": "mvp", "eq": True}]}, count)
        return fact_track(BATTLE, {"field": "credited", "eq": True}, {"sum": stat})
    if kind == "win_streak":
        # A streak measure on battle.result: a credited win in this rule type continues the run, a credited loss or
        # tie resets it, and a flagged caller or an undecidable result is neither (the run is unchanged). Economy
        # keeps value and best atomically; a step is held to best.
        rt = first.extra["rule_type"]
        return fact_track(BATTLE, None, {"streak": {
            "continue": {"all": credited_win() + [{"field": "rule_type", "eq": rt}]},
            "reset": {"all": [{"field": "credited", "eq": True}, {"field": "rule_type", "eq": rt},
                              {"field": "flagged", "eq": False}, {"field": "outcome", "in": ["loss", "tie"]}]}}})
    raise SystemExit(f"no track shape for kind {kind}")


# --- documents ------------------------------------------------------------------------------------

def read_json(path):
    with open(path, encoding="utf-8") as f:
        return json.load(f)


def dump(doc):
    return json.dumps(doc, indent=2, ensure_ascii=False) + "\n"


def generate(catalog, honors, tasks, rules_doc):
    honor_ids = {h["id"] for h in honors}
    ported, unported, not_rules = [], [], []
    for entry in catalog["entries"]:
        rule, reason = classify(entry)
        if rule is not None:
            if rule.honor_id not in honor_ids:
                raise SystemExit(f"badge {rule.honor_id} is in the catalog but not in the honor master")
            ported.append(rule)
        elif entry["requirements"].get("kind") in ("default",):
            not_rules.append((entry["id"], "default", "the default honor every player shows; not an award"))
        else:
            kind = entry["requirements"].get("kind")
            not_rules.append((entry["id"], kind, entry["requirements"].get("blocker") or reason or "not executable"))

    families = collections.OrderedDict()
    for rule in sorted(ported, key=lambda r: (r.track, r.target, r.honor_id)):
        families.setdefault(rule.track, []).append(rule)
    tracks = [build_track(tid, rs) for tid, rs in families.items()]

    # economy.tasks: facts + tracks. Every pre-existing member that is not generated stays as it is.
    tasks = json.loads(json.dumps(tasks))
    facts = {k: v for k, v in (tasks.get("facts") or {}).items() if k not in FACTS}
    facts.update(FACTS)
    tasks["facts"] = dict(sorted(facts.items()))
    kept = [t for t in tasks["tracks"] if not t["id"].startswith(TRACK_PREFIX)]
    tasks["tracks"] = kept + tracks
    # facts first, as the platform's own examples order the document
    tasks = {"facts": tasks.pop("facts"), **tasks}

    # economy.rules: items + classes.
    rules_doc = json.loads(json.dumps(rules_doc))
    items = [i for i in rules_doc["items"] if not i["id"].startswith(ITEM_PREFIX)]
    classes = {k: v for k, v in rules_doc["classes"].items() if not k.startswith(CLASS_PREFIX)}
    for rule in sorted(ported, key=lambda r: r.honor_id):
        items.append({"id": ITEM_PREFIX + str(rule.honor_id), "stackable": False, "display_slot": DISPLAY_SLOT})
        classes[CLASS_PREFIX + str(rule.honor_id)] = [{"item": ITEM_PREFIX + str(rule.honor_id), "amount": 1}]
    rules_doc["items"], rules_doc["classes"] = items, classes
    return tasks, rules_doc, ported, families, not_rules, honor_ids


def report(ported, families, not_rules, honor_ids):
    lines = ["| Track | Rules | Targets |", "|---|---|---|"]
    for tid, rs in families.items():
        lines.append(f"| `{tid}` | {len(rs)} | {', '.join(str(r.target) for r in sorted(rs, key=lambda r: r.target))} |")
    by_kind = collections.Counter(r.kind for r in ported)
    lines += ["", "Ported by catalog kind: " + ", ".join(f"{k} {n}" for k, n in sorted(by_kind.items())),
              f"Ported: {len(ported)}; tracks: {len(families)}"]
    reasons = collections.Counter((k, r) for _, k, r in not_rules)
    lines += ["", "Catalog entries that are not rules:"]
    for (k, r), n in sorted(reasons.items(), key=lambda kv: (-kv[1], kv[0])):
        lines.append(f"- {n} x kind `{k}`: {r}")
    return "\n".join(lines) + "\n"


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--catalog", required=True)
    ap.add_argument("--honors", required=True)
    ap.add_argument("--docs", required=True, help="kf/tenant/namespaces")
    ap.add_argument("--report")
    ap.add_argument("--check", action="store_true")
    args = ap.parse_args()

    tasks_path = os.path.join(args.docs, "economy.tasks.json")
    rules_path = os.path.join(args.docs, "economy.rules.json")
    tasks, rules_doc, ported, families, not_rules, honor_ids = generate(
        read_json(args.catalog), read_json(args.honors), read_json(tasks_path), read_json(rules_path))
    out = {tasks_path: dump(tasks), rules_path: dump(rules_doc)}

    if args.check:
        stale = [p for p, text in out.items() if open(p, encoding="utf-8").read() != text]
        for p in stale:
            print("stale:", p, file=sys.stderr)
        return 1 if stale else 0
    for path, text in out.items():
        with open(path, "w", encoding="utf-8") as f:
            f.write(text)
    text = report(ported, families, not_rules, honor_ids)
    if args.report:
        with open(args.report, "w", encoding="utf-8") as f:
            f.write(text)
    print(text, end="")
    return 0


if __name__ == "__main__":
    sys.exit(main())
