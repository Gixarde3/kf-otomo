# Moving the live Kick-Flight server onto otomo

This takes a VPS that runs Kick-Flight as `deploy/VPS.md` describes and puts otomo beside it: accounts, economy, ranks,
friends, chat, replays and the game tables. The live server's own balance is kept.

Steps 1 to 5 do not touch the running game. Players notice nothing until step 6. Every step says what you should see; if you
see something else, stop there and look at [Problems](#problems).

| | |
|---|---|
| App directory | `/opt/kickflight` |
| otomo | `/opt/kf-otomo` (this repository) |
| Kick-Flight version to deploy | branch `feat/otomo-economy-2.11.900`, pull request #110 |

## Before you start: what players keep

**Agree on this with the team before step 6.** Players keep their player number and name. Everything else starts fresh: discs,
coins, ranks, friends, badges, decks, replays and chat history. On the old server everybody owned every disc and about
208,000 Jet Coins, so carrying those over would leave the new economy with nothing to earn.

An existing player skips the tutorial and gets what a new player gets from it: 13 discs, 300 Jet Coins, 2,000 Disc Force, the
78 chat stamps and the tutorial kicker. If somebody else has taken their name, they choose a new one.

There is no switch to carry more over. If you want that, stop here: it needs new code first.

## 1. Check the machine

```sh
sudo git clone https://github.com/tanukifurhire/kf-otomo.git /opt/kf-otomo
sudo /opt/kf-otomo/kf/deploy/preflight.sh
```

Expect `OK: ready for kf/deploy/up.sh`. Both Intel/AMD and ARM machines work. If it reports a problem:

- **Memory:** otomo uses about 450 MB when running. Building needs more, so add swap:
  `sudo fallocate -l 4G /swapfile && sudo chmod 600 /swapfile && sudo mkswap /swapfile && sudo swapon /swapfile`
- **Disk:** `docker builder prune -f` removes old build leftovers. It is safe; the next Kick-Flight build is slower once.

## 2. Start otomo

```sh
sudo /opt/kf-otomo/kf/deploy/up.sh
```

Builds 12 small services, one at a time, creates the passwords and keys on this machine, and publishes the economy documents.
The first run is slow because it builds everything. Expect the last line `otomo kf-... is running`.

Nothing is opened to the internet: otomo listens on `127.0.0.1` ports 5000, 8090, 18091 and 18093 only, and Kick-Flight reaches
it over a private Docker network. No firewall change is needed. If it stops half-way, run it again.

## 3. Publish the live balance

Get the new Kick-Flight version, only to read its files:

```sh
sudo git clone --depth 1 --branch feat/otomo-economy-2.11.900 \
  https://github.com/gixakickflight/Kick-Flight-Private-Server.git /opt/kickflight-new
sudo /opt/kf-otomo/kf/deploy/publish.sh /opt/kickflight /opt/kickflight-new --dry-run
sudo /opt/kf-otomo/kf/deploy/publish.sh /opt/kickflight /opt/kickflight-new
```

This reads the balance team's edits in `/opt/kickflight/.local/masters-overrides` and the bot profiles, and publishes them with
the economy. It never writes to `/opt/kickflight`. It uses the rules your deploys already use: where the new version changed the
same value, the new version wins, and every other edit stays.

Expect `66 tables written`, the names of the tables with live edits, and `published live release ...`.
**Read the lines that start with `CONFLICT`:** each is a live edit that the new version replaces. The likely ones are in
`disc_buildup`, whose level-up prices were redone for the economy. To keep a live value, see
[Changing things later](#changing-things-later).

If it says the economy does not know a disc or costume, that one was added on the server only. Add its items to
`kf/tenant/namespaces/economy.rules.json` (`disc:<id>` and `disc_copy:<id>`, or `skin:<id>`) by copying a neighbour, and run it again.

## 4. Connect Kick-Flight

```sh
sudo /opt/kf-otomo/kf/deploy/link-kickflight.sh /opt/kickflight
```

Copies five keys to `/opt/kickflight/.local/otomo-keys` and adds two lines to `/opt/kickflight/.env` (a copy of the old `.env`
is kept beside it). The running server ignores both.

For the Christmas festival, also set `KF_FESTIVAL_ENABLED=true` in that `.env`. Its dates are in
`config/festival_settings.json`; as shipped it ends on 10 January 2027, 00:00 Japan time.

The festival missions are the tracks `mission.festival.xmas2026.play` and `mission.festival.xmas2026.win` in
`economy.tasks.json`; their window closes on 21 January 2027, 00:00 Japan time (the results stay up until 24 January). Publish these files **before**
setting `missions_enabled` to `true` in `festival_settings.json`: economy refuses a counter that no track names
(422 `unknown_counter`), Kick-Flight does not send it again, and that progress is lost. Other counters are not affected.

Before opening the festival, check that its capsules match the server's settings, with the checker from the Kick-Flight
checkout you deploy:

```sh
python3 /opt/kickflight/scripts/otomo/check_festival_capsules.py /opt/kf-otomo
```

Expect `OK`. It exits with 1 and prints `ERROR` lines when `economy.gacha.json` or `economy.rules.json` disagrees.

## 5. Check

```sh
sudo /opt/kf-otomo/kf/deploy/check.sh /opt/kickflight
```

Expect `OK: everything Kick-Flight needs is there`. Do not go on without it.

## 6. The switch

Players are offline from here until step 7.

```sh
cd /opt/kickflight
# 1. close the game
docker exec deploy-api-1 curl -s -X POST http://127.0.0.1:8080/admin/maintenance -d '{"mode":"hard","message":"Moving to a new server. Back soon!"}'
# 2. back up. The new version deletes the old rank, friend and badge tables: this file is the only way back.
bash scripts/backup-kickflight-db.sh
sudo cp -a .local/masters-overrides /opt/masters-overrides-before-otomo
# 3. the balance once more, in case somebody changed it since step 3
sudo /opt/kf-otomo/kf/deploy/publish.sh /opt/kickflight /opt/kickflight-new
```

Check that the backup printed `PostgreSQL backup created: ...` and note the file name. Then **merge pull request #110 into
`main`**. The usual workflow deploys it. If otomo were missing, the deploy would stop before changing anything.

## 7. Check the game, then open it

```sh
docker logs deploy-api-1 2>&1 | grep -o 'otomo release [0-9]* applied, [0-9]* table(s)' | tail -n1    # expect 64 tables
docker exec deploy-api-1 curl -s -X POST http://127.0.0.1:8080/admin/maintenance -d '{"mode":"off"}'
```

With an account that existed before: same name and number, 13 discs, no tutorial. Play one match to the result screen, open a
capsule, draw a disc, send a chat message. Then try a new account through the tutorial.

## 8. The same day

- **Back up otomo.** It now holds what players own, and the existing Kick-Flight backup does not include it:

  ```sh
  sudo /opt/kf-otomo/kf/deploy/backup.sh
  echo '30 2 * * * root /opt/kf-otomo/kf/deploy/backup.sh' | sudo tee /etc/cron.d/kf-otomo-backup
  ```

  Files go to `/var/backups/kf-otomo`, 14 days are kept, and they contain secrets. Keep a copy on another machine.
  To restore: `restore.sh <file> --yes`, then `up.sh`, then `check.sh`.
- **Publish a notice** that explains the fresh start.
- **Free disk space:** `docker builder prune -f`

## Going back

Whatever players did since the switch is lost. Agree beforehand who decides this.

```sh
cd /opt/kickflight; B=<the backup file from step 6>
C="docker compose --env-file .env --project-name deploy -f deploy/docker-compose.vps.yml"
docker stop deploy-api-1
$C exec -T postgres psql -U postgres -d postgres -c 'drop database kickflight with (force)' -c 'create database kickflight owner kickflight'
$C exec -T postgres pg_restore -U kickflight -d kickflight --no-owner --no-acl --exit-on-error < "$B"
```

Then revert pull request #110 on `main` and let the workflow deploy. Restore the database first: the old version does not start
on the new one. When the workflow is done, put the balance edits back:

```sh
sudo rsync -a --delete /opt/masters-overrides-before-otomo/ /opt/kickflight/.local/masters-overrides/
docker restart deploy-api-1
```

otomo can stay running or be stopped with `docker ps -q --filter label=com.docker.compose.project=otomo | xargs docker stop`.

## Changing things later

**Balance.** Keep using the balance page. Its "Restart API to apply" button no longer applies table edits; this does, without a
restart, about 30 seconds later:

```sh
sudo /opt/kf-otomo/kf/deploy/publish.sh /opt/kickflight /opt/kickflight
```

Run it after every Kick-Flight deploy that changes `config/masters_*.json` too.

**Prices, draws, capsules, missions, ranks.** Edit the file in `kf/tenant/namespaces/`, then run the same command. Applied within
a minute.

| File | What it decides |
|---|---|
| `economy.rules.json` | currencies, items, what a match, level or badge pays, capsules |
| `economy.gacha.json` | what each draw and capsule contains, chances, prices |
| `economy.shop.json` | shop offers |
| `economy.tasks.json` | missions and badge progress |
| `session.rank.json` | rank points and tiers |
| `chat.rules.json` | chat limits, blocked words, translation |

**Do not edit these in otomo's admin site.** `publish.sh` writes the files over whatever is there.

**Admin site**, for looking things up: `ssh -L 8090:127.0.0.1:8090 <vps>`, then http://localhost:8090/admin/. The account is
`root@otomo.internal`; the password is in `/opt/kf-otomo/deploy/secrets/admin_auth/root_password`.

**Updating otomo:** `backup.sh`, then `git pull`, then `up.sh`, then `check.sh`.

## Problems

| You see | Do this |
|---|---|
| `up.sh` ends with `FAILED ... readiness` | Run it again; a slow machine can miss the time limit. Still failing: `docker logs otomo-<name>-1` |
| A build ends with `signal: killed` | Out of memory. Add swap (step 1) and run `up.sh` again |
| `check.sh`: a service cannot be reached on the `kf-otomo` network | `up.sh` again |
| The deploy says `otomo is not set up on this host` | Steps 2 to 5. Nothing was changed |
| Players get "network error" at sign-in | `check.sh`. For the reason: `docker logs deploy-api-1 2>&1 \| grep -i unavailable \| tail` |
| A publish worked but the game shows old values | `docker logs otomo-economy-1 2>&1 \| grep 'config refresh failed'` names the mistake in the file |

**Never** run `docker compose down -v` or `docker system prune --volumes` on this machine: both delete player data.

## What was tested

On an empty x86-64 machine, with a copy of the live server (`main` at `f4cc08b`) and made-up players and balance edits: steps 1 to
7, going back, going forward again, a balance change after the switch, and backup and restore of otomo. The 12 services were also
built for ARM, but not run on it. The GitHub workflow itself, the real app against this setup, and the live server's real data
were not part of that test.
