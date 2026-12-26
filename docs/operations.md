# Operations

Single-host deployment: one Linux VM running `compose.yaml` (PostgreSQL 17.12 plus the API image). It runs on one EC2 t4g.small in us-west-2 since 2026-11-17 (see Cloud deployment below). Local drill results are in `docs/evidence/operations/`, cloud results in `docs/evidence/cloud/`, and the 30-day records in [`docs/evidence/beta/`](evidence/beta/window-1.md).

## Images

Build one immutable image per commit and tag it with the short SHA:

```
docker build -t classmap-transit:$(git rev-parse --short HEAD) .
```

`compose.yaml` runs `classmap-transit:${TAG}`, so a deploy is always a tag switch, never a rebuild on the host.

## Deploy and rollback

```
ops/deploy.sh <tag>     # starts the tag, waits up to 60 s for /readyz, records it in .deploy/current
ops/rollback.sh         # redeploys the tag in .deploy/previous
```

If readiness fails, `deploy.sh` puts the previous tag back and exits non-zero. The schema is additive (`CREATE ... IF NOT EXISTS`, `schema_versions`), so an older image runs against a newer database as long as no migration drops or renames anything. A destructive migration needs a backup first and a manual plan; rollback alone won't cover it.

## Configuration

Set these in a `.env` next to `compose.yaml` (gitignored): `POSTGRES_PASSWORD`, `ADMIN_TOKEN`, `ALLOWED_ORIGIN`, `POLL_URL`. Leave `SCHEDULE_VERSION` unset on the host: it only tags captures with a fixed schedule id, and the daily refresh changes the schedule. The poller refuses intervals under 30 s. The API listens only on `127.0.0.1:${API_PORT:-8080}`. Put a TLS reverse proxy in front of it before exposing it.

## Retention

```
docker compose run --rm -e RETAIN=168h api prune
```

This deletes captures, plus their fetches, jobs, outcomes and observations, when nothing has fetched them within `RETAIN` (default 7 days, minimum 1 h). It keeps every published generation (`feed_state`) and every capture whose job is pending or running. It works in batches of 1,000 captures per transaction.

On the host, `ops/maintain.sh` runs daily from `ops/systemd/transit-maintain.timer` (11:00 UTC). It deletes dumps older than 7 days but keeps the newest dump with a checksum file. If no such pair exists, it deletes nothing. It then adds the finished days to the [daily record](#daily-record), takes a backup, prunes with `RETAIN=168h`, refreshes the schedule, and writes `status/maintenance.json`. The prune runs even when the daily record or the backup fails, but the job then exits non-zero and leaves the old status file. `ops/backup.sh` refuses to start unless the free space is at least the database size plus 1 GB.

Sizing, measured on the host from 2026-11-19 to 2026-12-07 at one poll per 60 s: about 1,440 captures a day and 1,800 observations per capture, and 46.7 million observations took 7.5 GB with their indexes. Seven days is therefore about 18 million observations (3 GB), and a daily dump of that is about 400 MB. With nine dumps, PostgreSQL's log, the images and the system, that is a little over half of the 20 GB volume.

## Schedule refresh

One METRO file holds one season: the autumn 2026 file covers 2026-09-10 to 2026-12-16 and the winter file 2026-12-17 to 2027-02-24. METRO also replaces the file within a season: the autumn one changed until 2026-10-01. `ops/schedule.sh` downloads `https://developer.scmetro.org/gtfs.zip` and compares its SHA-256 with the newest schedule id in PostgreSQL. It imports the file if they differ or the database has no schedule. This also restores a missing schedule after a database restore. For each service date the scheduled fallback uses the newest import that covers it, by calendar range or by an added date, so a file published early does not hide the current schedule. If METRO goes back to an earlier file, importing it again makes it the newest. A schedule imported before schema version 7 has no destination signs, so `headsign` is null in its departures. Importing the same file again adds them. A failed refresh is logged and does not stop the rest of the job. The outside check reports it after three days without a good one.

Each import adds about 60 MB, and old versions are kept. A handful a season is fine. If METRO starts changing the file every day, delete old versions. The daily backup starts to refuse for lack of space long before the volume is full, and the outside check then reports that maintenance has not finished.

## Outage alarm

`ops/aws.yaml` is a CloudFormation stack for us-west-2. It holds this alarm and the [daily volume snapshots](#daily-volume-snapshots). An account admin creates it once, in CloudShell or after `aws login`, because the deploy user has no IAM, Lambda or Data Lifecycle Manager permissions:

```
curl -fsSO https://raw.githubusercontent.com/JMBugarin/classmap-transit/main/ops/aws.yaml
aws cloudformation deploy --region us-west-2 --stack-name classmap-transit --template-file aws.yaml \
  --capabilities CAPABILITY_IAM --parameter-overrides Email=<address>
```

AWS then sends a confirmation email. Do not open its link. If you confirm that way, anything that opens the unsubscribe link of a later email ends the alarm emails, and a mail scanner can do that. Copy `TopicArn` and `Token` from the link and run:

```
aws sns confirm-subscription --region us-west-2 --topic-arn <TopicArn> --token <Token> --authenticate-on-unsubscribe true
```

AWS deletes an unconfirmed subscription after 48 hours. The deploy command does not bring it back, so subscribe again:

```
aws sns subscribe --region us-west-2 --protocol email --notification-endpoint <address> --topic-arn "$(aws cloudformation describe-stack-resource \
  --region us-west-2 --stack-name classmap-transit --logical-resource-id Topic --query StackResourceDetail.PhysicalResourceId --output text)"
```

A new stack sets the alarm off once, before the first result arrives. Wait until this prints `OK`:

```
aws cloudwatch describe-alarms --region us-west-2 --alarm-names classmap-transit-predictions --query 'MetricAlarms[].StateValue' --output text
```

Then test the email. Two must arrive, one for `ALARM` and one for `OK` at the next good evaluation:

```
aws cloudwatch set-alarm-state --region us-west-2 --alarm-name classmap-transit-predictions --state-value ALARM --state-reason test
```

The stack was created on 2026-12-26 at 22:03 UTC. The email for the first `ALARM` arrived at 22:04, and the email for `OK` at 22:05.

A Lambda function gets `/v1/feed-status` from the public address every five minutes. It fails unless the service answers and METRO's newest usable trips file is at most 15 minutes old by METRO's own timestamp. A file that this service cannot read does not count. From 15:00 to 05:00 UTC, at least one trip with a prediction due now or later must be that fresh too. `newest_event_time` gives the latest update among those trips, using the file time when a trip has no update time. If no prediction remains, the field is null and the daytime check fails. In those hours METRO's file always has a trip that starts within 90 minutes, and such a trip carries the time of the file. At night there may be no trip, or only a last one, which METRO keeps for up to 30 minutes after its bus goes silent. If no run passes in three five-minute periods in a row, the alarm `classmap-transit-predictions` sends an email, and it sends another when a run passes again. By simulation, that takes:

- 10 to 17 minutes after the service stops answering;
- 25 to 32 minutes after the last usable file, or by day the last update of any trip, if only the predictions stop;
- about 26 minutes after the function's last run, if the function itself stops. CloudWatch then looks back over five periods.

METRO's longest gap so far, 21 minutes, is too short to set it off. One good run in three periods keeps the alarm quiet, so it does not report a service that goes up and down. It runs in the same region as the host and cannot report the loss of the whole region. It also stays quiet when METRO loses only the positions of its buses: trips that have not started keep the time of the file.

When the alarm goes off, run `ops/probe.sh https://32-188-109-110.sslip.io` to see what fails. If only the predictions are old, see [Outside check](#outside-check). If feed status does not answer, check `df -h` and the logs of the `db` and `api` containers on the host, and compare with the [full disk of December 2026](#incident-disk-full-2026-12-07-to-2026-12-24).

The emails are the outage record. For 30 days AWS also keeps every change of state:

```
aws cloudwatch describe-alarm-history --region us-west-2 --alarm-name classmap-transit-predictions --history-item-type StateUpdate \
  --query 'AlarmHistoryItems[].[Timestamp,HistorySummary]' --output text
```

## Outside check

`.github/workflows/uptime.yml` runs `ops/probe.sh` against the public address. It covers more than the alarm but runs far less often. It asks for a run every 15 minutes, but GitHub starts only a few of them. On 2026-12-25, 85 of 100 public repositories with an uptime check like this one had got four or five runs in 24 hours. The check reports a problem when:

- feed status, vehicles or departures do not answer after three tries;
- predictions or vehicles are more than 15 minutes old by METRO's own timestamp, or between 15:00 and 05:00 UTC no prediction due now or later comes from a trip updated in the last 15 minutes;
- `maintain.sh` has not finished for 26 hours, or the disk is 80% full;
- METRO's schedule file was last checked three or more days ago, or no imported schedule covers today.

A METRO failure can open an issue too. From 2026-11-17 to 2026-12-07 its longest gaps in usable predictions were 21 minutes (2026-11-19 08:01 to 08:22 UTC) and 12 minutes. Old predictions with current vehicles mean that METRO's trips feed has stalled or that this service has stopped storing it, so check METRO's trips URL and the API log first. A growing `quarantined` count on the operator page means that METRO's files arrive but this service cannot read them. If both are old, METRO's feeds or the host's outbound network are down.

The last two items come from `GET /v1/maintenance`, a small file that `maintain.sh` writes only when it reaches its end. Caddy serves it straight from `status/`, so it answers even when the API is down. Its `schedule_ends` is the last day covered without a gap (`ops/schedule-ends.sql`).

A failure opens one issue labelled `outage` and assigned to the owner, which GitHub sends by email. A different problem while it is open adds a comment, and the next good check closes it. Those times can be hours late, so the [outage alarm](#outage-alarm) has the record.

GitHub disables scheduled workflows in public repositories after 60 days of inactivity. When the latest commit on `main` is at least 50 days old, `ops/remind.sh` opens one `uptime-reminder` issue for the owner. It gives the stop date in UTC. Any commit to `main` before then prevents the check from stopping. The next scheduled run closes the reminder after a new commit. The reminder runs after outage reporting. If it fails, the run fails.

## Daily record

Retention deletes the polls after 7 days, so `ops/feed-days.sql` keeps one row per finished UTC day in the table `feed_days`: the new predictions published, and the seconds in which the newest ones were at most 90 s (`fresh`) and at most 15 minutes old by METRO's own timestamp. It fills in up to six days that an earlier run missed, and never changes a row. A day without predictions gets zeros. A day without a row was not measured. That happens after a restore, because the polls between the dump and the restore are lost.

```
docker compose exec db psql -U postgres -d transit -c 'SELECT * FROM feed_days ORDER BY day'
```

The API log has the reason for every failed poll. `ops/deploy.sh` appends it to `.deploy/api.log` before it replaces the container.

## Backup and restore

```
ops/backup.sh                          # pg_dump -Fc inside the db container, writes backups/<db>-<utc>.dump and .sha256
ops/restore.sh <dump> transit_restore  # verifies the checksum (relative to the dump's directory), restores into a new database in one transaction
ops/reconcile.sh <db>                  # row counts and content digests per table
```

To replace a broken live database: stop the API (`docker compose stop api`), restore into a new database, compare `reconcile.sh` against the last good report, rename databases (`ALTER DATABASE transit RENAME TO transit_broken; ALTER DATABASE transit_restore RENAME TO transit`), then start the API and confirm `/readyz` and `/v1/feed-status`.

Data loss window: with a daily backup, up to 24 h of realtime captures can be lost, or about 26 h if the volume is lost too, because the daily snapshot starts one to two hours after the dump. Schedules can be re-imported from the published GTFS zip, and live predictions are regenerated by the next poll after restart. So a restore loses history, not current service. A backup on the same disk doesn't protect against losing the volume.

### Daily volume snapshots

The root volume has the tag `backup=daily`. The [stack](#outage-alarm) has a Data Lifecycle Manager policy that takes a snapshot of every volume with that tag once a day and keeps seven. It starts between 12:00 and 13:00 UTC, after the 11:00 dump. The first one is due on 2026-12-27. Two manual snapshots also exist, `snap-0276bf58ff4ba696c` (2026-11-17) and `snap-0ee6c078554c72cb2` (2026-12-24).

The deploy user can list the snapshots:

```
aws ec2 describe-snapshots --region us-west-2 --filters Name=volume-id,Values=vol-053069a3e1b3253dd --query 'Snapshots[].[StartTime,State,SnapshotId]' --output text
```

A snapshot is crash-consistent, but it contains that day's finished dump and checksum. To restore from one:

1. Create a volume from it in the host's Availability Zone and attach it as `/dev/sdf`.
2. Run `sudo mkdir -p /mnt/restore && sudo mount -o ro,nouuid /dev/nvme1n1p1 /mnt/restore`. Without `nouuid` the mount fails, because the copy has the same filesystem UUID as the root volume.
3. From `/mnt/restore/opt/classmap-transit/backups`, copy the newest dump that has a `.sha256` file, and that file, to `backups/`. Then use `ops/restore.sh`.
4. Unmount and detach the volume before the next reboot. With two root filesystems of the same UUID, the host could start from the wrong one.

If a new root volume replaces the old one, give it the tag `backup=daily` and use its id in the list command.

Steps 1, 2 and 4 were run on the host on 2026-12-25 with the snapshot of the day before. The volume was attached 8 s after the request. The checksum of its newest complete dump (877 MB, from 2026-12-06) matched. Reading that dump took 2 min 21 s, because a new volume fetches each block from S3 on first use.

## Local drill

```
docker build -t classmap-transit:<old> <old checkout>
docker build -t classmap-transit:<new> .
ops/drill.sh <old> <new>
```

The scripts use `docker compose` and fall back to a standalone `docker-compose`.

This runs in a separate compose project (`transit-drill`, API on port 18181). It deploys the old tag, imports the real METRO schedule fixture, ingests the recorded capture, deploys the new tag, rolls back, takes a backup, restores it into `transit_restore`, checks that the reconcile reports are identical, and serves the restored database from the new image.

Drill on 2026-11-15, images `10e37d2` (old) and `837e1b6` (new), Docker on a Colima VM on one laptop (`docs/evidence/operations/drill.txt`):

| Step | Result |
|---|---|
| Deploy old, import METRO schedule, ingest capture | generation 1 published, 235,038 stop_times |
| Deploy new tag (container recreate to `/readyz`) | 338 ms |
| Roll back to old tag | 587 ms, same generation served |
| Backup (`pg_dump -Fc`) | 885 ms, 6.5 MB |
| Restore into `transit_restore` | 1,131 ms, checksum OK |
| Reconcile source vs restored | identical on all 9 tables |
| New image on the restored database | serves generation 1 |

`837e1b6` is the pre-rebase commit of the deploy scripts. After rebasing onto the benchmark merge it is `27a10c9`, which only adds the `bench-seed` subcommand from main. These are local timings on a tiny dataset. They aren't cloud recovery times and don't include provisioning, DNS or copying the dump between hosts. The `prune` command was also run against the drill database (`prune-cli.txt`).

## Cost estimate (before any spend)

Prices checked November 14, 2026, US West (Oregon), on-demand Linux. The EC2 rates come from AWS's published price map dated 2026-11-14. The public IPv4 rate is from the VPC pricing page. The gp3 and snapshot rates are the example rates on the EBS pricing page and must be confirmed in the AWS Pricing Calculator before D02.

| Item | Rate | 30 days (720 h) |
|---|---|---|
| t4g.small (2 vCPU, 2 GiB) | $0.0168/h | $12.10 |
| Public IPv4 address | $0.005/h | $3.60 |
| gp3 root volume, 20 GB | $0.08/GB-month | $1.60 |
| EBS snapshots, ~10 GB changed data | $0.05/GB-month | $0.50 |
| Data transfer out | under 1 GB/month expected | $0 if within the free 100 GB/month |
| **Total** | | **≈ $17.80/month** |

A t4g.micro (1 GiB, $0.0084/h) brings this to about $11.75/month, but 1 GiB is tight for PostgreSQL plus the API. Recommended budget: a $25/month AWS Budgets alert at 50%, 80% and 100%, with no reserved capacity and no free-tier assumption.

## Cloud deployment (D02)

One t4g.small (2 vCPU Graviton, 2 GiB, standard CPU credits) in us-west-2 running Amazon Linux 2023, Docker and this `compose.yaml` from `/opt/classmap-transit`. Root volume 20 GB gp3, encrypted. At launch the security group allowed only SSH from the operator's address. Since 2026-11-18 it also allows 80/443 for the Caddy ingress (see [Public ingress](#public-ingress)). The API itself stays on `127.0.0.1:8080`: the ingress forwards only the public routes, and admin and ops endpoints are reachable only through `ssh -L 8080:127.0.0.1:8080`. The poller fetches the live METRO TripUpdates feed every 60 s (`POLL_INTERVAL=60s`). Secrets live only in the host's `.env` (mode 600).

Images are built arm64 on the operator machine and shipped with `docker save classmap-transit:<tag> | gzip | ssh <host> docker load`, then `ops/deploy.sh <tag>` on the host. There's no registry.

The first cloud schedule import failed. The default 5 s `statement_timeout` cancelled the 235,038-row `stop_times` COPY on this instance, though the same import finishes in about 2.5 s on the laptop. The import transaction now sets `statement_timeout = 0` locally, and the import takes 8.9 s on the host.

### Recovery drill

`ops/cloud-drill.sh <user@host> <old> <new>` runs from the operator machine. It deploys, rolls back, takes a backup and copies it off the host. After `LOSS_WAIT` seconds of live polling it destroys the database volume with `docker compose down -v`, copies the dump back, restores it, reconciles it against the backup-time report, redeploys, and waits for a new generation. Run on 2026-11-17 with `10e37d2` as old and `dffd820` as new, `LOSS_WAIT=300` (`docs/evidence/cloud/drill.txt`):

| Step | Result |
|---|---|
| Deploy `dffd820` (already current, readiness only) | 1,818 ms |
| Deploy `10e37d2` | 2,541 ms |
| Roll back to `dffd820` | 3,160 ms, generation unchanged |
| Backup (`pg_dump -Fc`) | 2,351 ms, 6.49 MB |
| Copy dump to the operator machine | 2,753 ms, checksum OK |
| Live polling after backup | 305 s, generations 6 → 12 |
| **Failure**: database volume destroyed | 10:07:51Z |
| Copy dump back to the host | 2,613 ms |
| Start an empty database | 4,218 ms |
| Restore | 3,226 ms |
| Reconcile restored vs backup-time report | identical on all 9 tables |
| Failure → `/readyz` on `dffd820` | **18.0 s** |
| Failure → first new published generation | **19.6 s**, fresh |

Every step is timed with the host clock but includes one or two SSH connections from the laptop (553–798 ms each). The step times are upper bounds.

Data loss: the 5 captures and 5 fetches made between the backup and the failure were lost, which is 305 s of realtime history. Current service was not lost, because the poller published fresh data within 1.6 s of readiness. The data-loss window equals the time since the last backup that left the host. The daily timer writes dumps on the same volume, so after a volume loss the real window is the time since the dump in the last [volume snapshot](#daily-volume-snapshots) or since the last manual copy (`scp`).

Generation ids are capture ids. After the restore the sequence continued from the backup, so ids 7–12 were reissued for different captures (the restored service published generation 8). A client that cached a generation id from before the failure can see the same id for different data.

Fixed in schema version 2. New capture ids come from `next_capture_id()`, which takes the larger of the next sequence value and the database clock in microseconds since the Unix epoch, then moves the sequence to it. A restore can rewind the sequence but not the clock, so every id issued after a restore is larger than any id issued before the failure. This holds as long as the database host's clock doesn't step back past the time of the lost captures. Ids are about 1.8 × 10¹⁵, inside the 2⁵³ range that JSON clients read exactly. Existing ids keep their values, and the first new id after the upgrade jumps to the clock value. `TestGenerationIDsSurviveRestore` rewinds the sequence and deletes a published capture, the way restoring an older dump does, and checks that the next generation is larger than the lost one.

An EBS snapshot of the root volume (`snap-0276bf58ff4ba696c`, 3.43 GB) took 3 min 24 s. It is crash-consistent, not a database backup, and the dumps stay the primary restore path.

### Incident: disk full, 2026-12-07 to 2026-12-24

PostgreSQL was down for 17 days and 10 hours. Departures, feed status, activity counting and room feedback answered 503. Vehicles and alerts kept working because the API holds them in memory.

| Time (UTC) | Event |
|---|---|
| 11-27 11:01 | `transit prune` fails. One batch of deletes takes longer than the 5 s `statement_timeout` meant for API queries. It fails every day from here on. |
| 11-27 to 12-06 | `maintain.sh` stops at that failure and never reaches the step that deletes old dumps. The database and the dumps both grow. |
| 12-07 11:03 | The daily dump fills the 20 GB volume. The job stops and leaves the partial 856 MB file. The next four polls can't be stored. |
| 12-07 11:07 | PostgreSQL cannot write a checkpoint and panics. It is back within a second and has room for two more hours. |
| 12-07 13:07 | The volume is full again. PostgreSQL panics, and from here on it restarts in a loop. The loop uses up the CPU credits by 12-08. |
| 12-24 23:34 | Two dumps, already copied off the host, are removed. That frees 184 MB, and PostgreSQL recovers by itself within 10 s. |
| 12-24 23:54 | With a full dump and a volume snapshot safe elsewhere, the expired dumps and 46.7 million expired observations are removed. The volume goes from 100% to 27% used. |
| 12-25 00:05 | The crash loop had left the PostgreSQL parent process holding 1.2 GB, and the host had 67 MB of memory available. Restarting the container (3 s) frees it. |

Fixes:

- Prune and migrations set `statement_timeout = 0` for their own transaction, as the schedule import already did. `TestPruneOutlastsStatementTimeout` reproduces the failure.
- `maintain.sh` deletes old dumps before the backup, and prunes even when the backup fails.
- `backup.sh` refuses to start without room for the dump, and removes its file when `pg_dump` fails. `TestMaintainOnANearlyFullDisk` covers both scripts.
- Nothing had reported the failing job or the outage. The [outside check](#outside-check) now does, within hours. Since 2026-12-26 the [outage alarm](#outage-alarm) also reports an outage, within minutes.

No stored data was lost. The polls during the outage were, except for 13 that PostgreSQL stored when it came up for a few seconds after midnight UTC.

### Cost and budget

The running cost is about $18.30/month: t4g.small $12.10, public IPv4 $3.60, gp3 20 GB $1.60, and about $1.00 for the snapshot of 2026-12-24, which holds the full 20 GB. Seven daily snapshots add at most $3.40, at the 10 GB a day or less that the host wrote before the outage. The outage alarm adds less than $0.20. A $25/month budget sends an alert at 85% and 100% of the actual cost, and when the forecast reaches 100%. An account admin checked it on 2026-12-26, because the deploy user can't read AWS Budgets.

The account is on AWS's Free plan, which ends on 2027-05-17, or earlier if its credits run out. AWS then [closes the account](https://docs.aws.amazon.com/awsaccountbilling/latest/aboutv2/free-tier-plans.html). That stops this service, and AWS deletes the data after 90 days. Upgrade to the Paid plan before that date to keep the service.

## Opt-in weekly activity (O02)

The Classmap web map (and the iOS app, in builds that set `ACTIVITY_URL`) can send one ping per install per week when the student has turned on usage counting in Settings. The rules are in the collection protocol: count a participant at most once per Monday–Sunday America/Los_Angeles week, use random ids rather than IP addresses, and send no schedules, queries, locations or names.

- `POST /v1/activity` with `{"install": "<uuid v4>", "week": "YYYY-MM-DD"}`. `week` is the Monday that starts the Pacific week, either the current one or up to 5 weeks back so pings queued offline still count. A repeat for the same week is ignored. The table holds only `install` and `week`.
- `DELETE /v1/activity?install=<uuid>` is withdrawal. Turning counting off in the app calls it, and every week for that install is deleted.
- `transit activity-exclude <uuid or participant code>...` marks developer and test installs, which are then left out of every report. A participant code works before that install has sent anything, and it excludes any install whose id starts with it.
- `transit activity-report [cohort.txt]` prints the finished weeks only (the current week is left out). For each week it gives `active_installs`, the opted-in installs that aren't excluded. With a cohort file it also gives `cohort_participants`. The cohort file is the private consent record: one participant code per line (the first 8 hex digits of the install id, which the app shows under the toggle), with `#` comments. Keep it off the host and out of git.

Limits: the endpoint has no authentication, so anyone could post made-up ids. `active_installs` is therefore an upper bound on installs, not a count of students. Only `cohort_participants` counts consented students. Reinstalling the app or turning counting off and on creates a new id. Students who never opt in are invisible. Publish weekly totals only.

## Live vehicles and alerts

Besides the trip updates it stores, the service polls METRO's vehicle positions and service alerts every 30 s (`LIVE_INTERVAL`, at least 15 s) and keeps only the latest of each in memory. The URLs default to `POLL_URL` with `trips` replaced by `vehicles` and `alerts`; `LIVE_VEHICLES_URL` and `LIVE_ALERTS_URL` override them. A fetch or decode that fails leaves the last good snapshot in place, and its freshness (fresh within 90 s of the feed's own timestamp, then stale) says how old it is.

- `GET /v1/vehicles`: every bus with a position: id, trip and route when it is on one, position, bearing, its own timestamp, the stop it is at or heading to, and METRO's occupancy report (`empty`, `many_seats`, `few_seats`, `standing`, `crushed`, `full`, `not_accepting`). A snapshot taken at 23:35 on 2026-11-18 had 29 vehicles, 10 on trips, all reporting occupancy (26 empty, 3 few seats); check a weekday daytime sample before relying on it.
- `GET /v1/alerts`: alerts in effect now, with English text when METRO sends translations, and the routes, stops and trips they name.

Nothing about riders is involved; the web map polls these only while a stop page or a trip is open.

## Room feedback

Room pages on the web map let a student say a room was easy to find, flag a pin or route that was off, add a short finding tip, or ask for a missing room. None of it is shown to anyone automatically: tips become part of a room guide only after someone checks them on foot and adds them to `data/rooms.json` in the Classmap repo with `"source": "student-tip"`.

- `POST /v1/room-feedback` with `{"place": "<web map place id>", "kind": "easy|unclear|tip|missing", "message": "..."}`. `message` is required for `tip` and `missing`, optional otherwise, at most 280 characters after whitespace is collapsed and control characters are dropped. The table holds the place, kind, message and time received, nothing about the sender.
- The API accepts at most 20 a minute and 500 a Pacific day, then answers 429. It can't limit by sender because the ingress drops client addresses before the API, which is the point.
- `transit feedback-report [--all]` prints unreviewed feedback oldest first (everything with `--all`), up to 200 rows, as JSON.
- `transit feedback-reviewed <id>...` marks rows reviewed. `transit prune`, run daily by the maintenance timer, deletes rows reviewed more than 90 days earlier. Unreviewed rows are kept.

Free text from the public can contain anything. Read it before acting on it, never paste it into the app unchecked, and delete anything personal with `DELETE FROM room_feedback WHERE id=...`.

### Public ingress

The API stays on 127.0.0.1. The hosted web map (GitHub Pages) reaches it through the `public` compose profile: Caddy on 80/443 with automatic Let's Encrypt TLS for `PUBLIC_HOST`. Only these requests are forwarded:

- `GET /v1/departures`, `GET /v1/feed-status`, `GET /v1/vehicles` and `GET /v1/alerts`, for live departures, buses and alerts on the web map.
- `GET /v1/maintenance`, a static file for the [outside check](#outside-check).
- `POST`, `DELETE` and `OPTIONS /v1/activity`, for opt-in counting and its browser preflight. A preflight succeeds only from `ALLOWED_ORIGIN`.
- `POST` and `OPTIONS /v1/room-feedback`, for room feedback (bodies up to 2 KB).
- `GET /v1/sea`, for the wave and tide readings on the owner's portfolio. A separate container, `bay-readings`, answers it. Its code and `compose.yaml` are in [`sea/` of the portfolio repository](https://github.com/JMBugarin/portfolio/tree/32bb88e/sea), and it runs from `/opt/bay-readings` on the host. Only the ingress is with it on the `edge` network, so it cannot reach the API or PostgreSQL. Caddy waits up to 1 second to connect and 2 seconds for response headers. It stops reading if the body stalls for 2 seconds. Only this route fails if the container is down. The [outside check](#outside-check) does not cover it.

Other request bodies are capped at 1 KB, and everything else returns 404, so ops, admin and observations stay private. Caddy writes no access log, and the client address headers are dropped before the API. When a backend does not answer, Caddy logs the failed request without the client's address or headers.

Setup:

1. Allocate an Elastic IP and associate it with the instance, so the hostname survives stop/start. While associated it costs the same as the public IPv4 address billed before. Update SSH targets to the new address.
2. Open tcp/80 and tcp/443 from 0.0.0.0/0 in `sg-09c5a7adc88d61166`. Port 80 is only for the ACME challenge and the redirect.
3. On the host, set `PUBLIC_HOST=<ip-with-dashes>.sslip.io` and `ALLOWED_ORIGIN=https://jmbugarin.github.io` in `.env`, redeploy the api, run `mkdir -p status`, then run `TAG=$(cat .deploy/current) docker compose --profile public up -d --no-deps --no-build ingress`. Without `TAG` and `--no-deps`, compose tries to build the `dev` api image on the host, which has no source.

To close it: `docker compose --profile public stop ingress`, then revoke the 80/443 rules.

Live since 2026-11-18: Elastic IP 32.188.109.110 (`eipalloc-0b8677733e2d3b44a`), `PUBLIC_HOST=32-188-109-110.sslip.io`, `ALLOWED_ORIGIN=https://jmbugarin.github.io`, security group rules `sgr-095cfb0f7b52d8c17` (80) and `sgr-0d745a49f70caacaf` (443). SSH now uses the Elastic IP.
