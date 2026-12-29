# kf-otomo

The backend behind Kick-Flight: accounts, economy, ranks, friends, chat, replays and game tables. It is
[otomo](https://github.com/otomo-live/otomo) at the exact version Kick-Flight's festival build runs on, plus everything that is
Kick-Flight's own.

**Setting up the live server? Follow [kf/RUNBOOK.md](kf/RUNBOOK.md).**

| Path | Contents |
|---|---|
| `kf/RUNBOOK.md` | Moving the live server onto otomo, step by step, and back |
| `kf/tenant/namespaces/` | The economy and rules: currencies, items, draws, shop, missions, ranks, chat |
| `kf/tenant/masters/` | A reference copy of the 66 game tables. **Not the live balance:** the runbook reads that from the server |
| `kf/tenant/*-schemas/`, `schemas/` | What each document may contain; checked at every publish |
| `kf/deploy/` | The scripts the runbook uses |
| `kf/VERSION` | The otomo commit this was exported from |
| `services/`, `deploy/` | otomo itself |

otomo's documentation, design documents, SDKs and CI are not part of this repository; see the project linked above.

MIT licensed, see [LICENSE](LICENSE).
