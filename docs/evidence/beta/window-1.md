# First 30 days: 2026-11-17 10:08 to 2026-12-17 10:08 UTC

The API had fresh predictions 66.8% of the time. For the first 20 days it was 99.6%. Then the disk filled, and two hours later PostgreSQL went down for 17 days and 10 hours ([incident](../../operations.md#incident-disk-full-2026-12-07-to-2026-12-24)). That took the last 10 days of the window.

| | 30 days | Before the disk filled (12-07 11:04) |
|---|---|---|
| Polls that brought predictions, one a minute expected | 28,864 of 43,200 (66.8%) | 28,750 of 28,856 (99.6%) |
| Newest prediction at most 90 s old (`fresh`) | 66.81% of the time | 99.62% |
| Newest prediction at most 15 min old | 67.09% | 99.98% |
| Fetch to published, p50 / p95 / p99 / max | | 0.41 / 0.66 / 0.72 / 0.82 s |
| Age of METRO's file when fetched, p50 / p95 / max | | 15.6 / 29.6 / 35.8 s |

[`window-1-days.csv`](window-1-days.csv) has the polls and the freshness per day, and [`window-1-gaps.csv`](window-1-gaps.csv) lists every gap, with its cause where that is known.

## Causes of the gaps

Before the disk filled, 109 polls brought nothing:

- 99 failed at METRO's server or on the network path to it: 39 hit the 10 s limit (22 without an answer, 17 partway through the file), 23 connections were reset, 22 got HTTP 521, and 15 got an error page with HTTP 200 ("no connectivity to BusTime server!").
- 10 are single polls before 2026-11-19 07:42. The log of that container is gone, so their cause is unknown. One of them came just before a restart of the poller, so a deploy may have caused it.

The longest gap was 21 minutes, from 08:01 UTC on 2026-11-19. The next was 12 minutes, from 17:42 UTC on 2026-12-01.

After that, 14,230 polls inside the window brought nothing. Three were reset connections to METRO, at 11:43, 11:59 and 12:00 UTC on 2026-12-07. This service lost the others: first there was no room on the disk, then PostgreSQL was down. A METRO failure in that time would not show, because the log has holes after 13:16. The last 114 polls with predictions are from 11:08 to 13:04, when PostgreSQL had room again for two hours.

## Cost

About $17.47 for the 30 days at the list prices in [operations.md](../../operations.md#cost-estimate-before-any-spend): t4g.small $12.10, public IPv4 $3.60, 20 GB gp3 $1.60, and one 3.4 GB snapshot $0.17. The instance sent 653 MB, inside the free 100 GB a month. The second instance that ran the load test for about an hour on 2026-11-21 is not included. This is an estimate, because the deploy user can't read the bill.

## Method and limits

- Polls and publications come from the `fetches`, `captures` and `outcomes` tables. Retention deletes rows after 7 days, so the dump of 2026-11-20 covers the first three days and the full dump of 2026-12-24 the rest.
- Freshness uses METRO's own timestamp, like `GET /v1/feed-status`. The API compares whole seconds, so its `fresh` lasts up to a second longer. By that rule the two shares are 66.84% and 99.66%.
- Deploys on 2026-11-18 and 19 restarted the poller, which polls at once when it starts. That added three polls, so the polls missed and the polls that brought predictions add up to three more than expected.
- CPU and network figures are CloudWatch daily values for whole UTC days.
- Nobody checked the public address from outside. These figures say when fresh predictions were published, not whether every request was answered. Requests were not counted.
